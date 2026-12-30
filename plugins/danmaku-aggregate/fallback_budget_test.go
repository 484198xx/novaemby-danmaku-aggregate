package main

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFallbackGivesFirstMatchedSourceTimeToRead(t *testing.T) {
	const firstMatch = "/first/api/v2/match"
	const firstComments = "/first/api/v2/comment/10"
	const backupMatch = "/backup/api/v2/match"
	const backupComments = "/backup/api/v2/comment/10"

	for _, test := range []struct {
		name           string
		total          time.Duration
		firstReadFails bool
		wantContent    string
		wantCalls      []string
	}{
		{
			name:        "uses the first source once its comments are ready",
			total:       aggregateTimeout,
			wantContent: "First source",
			wantCalls:   []string{firstMatch, firstComments},
		},
		{
			name:           "a read failure still reaches a backup",
			total:          aggregateTimeout,
			firstReadFails: true,
			wantContent:    "Backup source",
			wantCalls:      []string{firstMatch, firstComments, backupMatch, backupComments},
		},
		{
			name:        "keeps time for backups within a shorter caller deadline",
			total:       4 * time.Second,
			wantContent: "First source",
			wantCalls:   []string{firstMatch, firstComments},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), test.total)
			defer cancel()
			deadline, _ := ctx.Deadline()
			var calls []string
			client := sourceClient{client: &http.Client{Transport: fallbackBudgetTransport(func(request *http.Request) (*http.Response, error) {
				path := request.URL.Path
				calls = append(calls, path)
				requestDeadline, ok := request.Context().Deadline()
				if !ok || requestDeadline.After(deadline) {
					t.Fatalf("%s deadline = %s, want a deadline at or before %s", path, requestDeadline, deadline)
				}
				remaining := time.Until(requestDeadline)
				status := http.StatusOK
				var body string
				switch path {
				case firstMatch, backupMatch:
					if path == firstMatch && remaining > test.total/4 {
						t.Errorf("first match budget = %v, want at most %v", remaining, test.total/4)
					}
					body = `{"isMatched":true,"matches":[{"episodeId":10}]}`
				case firstComments:
					if test.total == aggregateTimeout {
						// The old equal share allowed less than 8 seconds for both phases.
						if remaining < 11*time.Second || remaining > sourceHTTPTimeout {
							t.Errorf("first comment budget = %v, want between 11 and 12 seconds", remaining)
						}
					} else if remaining < test.total/3 || remaining > test.total/2 {
						t.Errorf("first comment budget = %v, want between one-third and one-half of %v", remaining, test.total)
					}
					if test.firstReadFails {
						status = http.StatusBadGateway
					}
					body = `{"comments":[{"p":"12,1,16777215","m":"First source"}]}`
				case backupComments:
					body = `{"comments":[{"p":"12,1,16777215","m":"Backup source"}]}`
				default:
					t.Fatalf("unexpected upstream path %q", path)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			sources := []source{
				{URL: "https://source.example/first"},
				{URL: "https://source.example/backup"},
				{URL: "https://source.example/unused"},
			}

			comments, complete, err := newAggregator("", client).fetch(ctx, sources, "fallback", singleMatch("节目 S01E02"), -1, 0, nil)
			if err != nil || complete == test.firstReadFails || len(comments) != 1 || comments[0].Text != test.wantContent {
				t.Fatalf("fallback = %+v, complete = %v, error = %v", comments, complete, err)
			}
			if !slices.Equal(calls, test.wantCalls) {
				t.Fatalf("upstream calls = %v, want %v", calls, test.wantCalls)
			}
		})
	}
}

func TestFallbackAdjustsBudgetsUsingObservedSourcePerformance(t *testing.T) {
	for _, test := range []struct {
		name          string
		backupLatency time.Duration
		wantRead      time.Duration
	}{
		{"fast backups leave room for a full first read", 500 * time.Millisecond, 12 * time.Second},
		{"slow backups keep a larger share", 5 * time.Second, 11 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			var matchBudget, readBudget time.Duration
			client := sourceClient{client: &http.Client{Timeout: sourceHTTPTimeout, Transport: fallbackBudgetTransport(func(request *http.Request) (*http.Response, error) {
				deadline, ok := request.Context().Deadline()
				if !ok {
					t.Fatal("upstream request has no deadline")
				}
				var body string
				switch request.URL.Path {
				case "/first/api/v2/match":
					matchBudget = time.Until(deadline)
					body = `{"isMatched":true,"matches":[{"episodeId":10}]}`
				case "/first/api/v2/comment/10":
					readBudget = time.Until(deadline)
					body = `{"comments":[{"p":"12,1,16777215","m":"First source"}]}`
				default:
					t.Fatalf("unexpected upstream path %q", request.URL.Path)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			sources := []source{
				{URL: "https://source.example/first"},
				{URL: "https://source.example/backup"},
				{URL: "https://source.example/another-backup"},
			}
			agg := newAggregator("", client)
			agg.timings.observe(sources[0].URL, false, 8*time.Second, nil)
			agg.timings.observe(sources[0].URL, true, 8*time.Second, nil)
			for _, backup := range sources[1:] {
				agg.timings.observe(backup.URL, false, test.backupLatency, nil)
				agg.timings.observe(backup.URL, true, test.backupLatency, nil)
			}

			ctx, cancel := context.WithTimeout(t.Context(), aggregateTimeout)
			defer cancel()
			comments, complete, err := agg.fetch(ctx, sources, "fallback", singleMatch("节目 S01E02"), -1, 0, nil)
			if err != nil || !complete || len(comments) != 1 {
				t.Fatalf("fallback = %+v, complete = %v, error = %v", comments, complete, err)
			}
			if matchBudget < 8*time.Second || matchBudget > sourceHTTPTimeout {
				t.Errorf("first match budget = %v, want at least the observed 8 seconds", matchBudget)
			}
			if readBudget < test.wantRead-500*time.Millisecond || readBudget > test.wantRead {
				t.Errorf("first read budget = %v, want roughly %v", readBudget, test.wantRead)
			}
		})
	}
}

type fallbackBudgetTransport func(*http.Request) (*http.Response, error)

func (transport fallbackBudgetTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}
