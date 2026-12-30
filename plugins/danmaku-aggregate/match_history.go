package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"
)

// A preference only changes the order of candidates verified for this request.
// No source URLs, media titles, episode IDs or comments are retained here.
const (
	maxMatchHints    = 1024
	matchHintTTL     = 6 * time.Hour
	searchRetryDelay = 2 * time.Minute
)

type matchHistory struct {
	mu            sync.Mutex
	picks         map[[32]byte]matchPick
	searchRetryAt map[[32]byte]time.Time
}

type matchPick struct {
	method [32]byte
	until  time.Time
}

func (plan matchPlan) historyKey(url string) [32]byte {
	// Deliberately exclude the episode number but separate shows, seasons,
	// remakes, and sources. An alias must still exist in the current plan.
	return sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d\x00%s",
		url, plan.Kind, plan.workID, plan.Year, plan.Season, plan.Names[0].Title)))
}

func methodKey(name matchName) [32]byte {
	if name.SeriesID != "" {
		return sha256.Sum256([]byte("series-original:" + name.SeriesID))
	}
	return sha256.Sum256([]byte(fmt.Sprintf("%t:%t:%t:%s", name.Search, name.WithoutYear, name.dottedYear, name.Title)))
}

// order returns a private slice if a change is necessary. Other concurrently
// running sources and the comment cache always see the canonical plan.
func (h *matchHistory) order(url string, plan matchPlan) (matchPlan, bool, bool) {
	if plan.Kind == "" || len(plan.Names) < 2 {
		return plan, false, false
	}
	key := plan.historyKey(url)
	src := sha256.Sum256([]byte(url))
	h.mu.Lock()
	pick := h.picks[key]
	retryAt := h.searchRetryAt[src]
	h.mu.Unlock()
	now := time.Now()
	skipped := now.Before(retryAt) && plan.Names[len(plan.Names)-1].Search
	if skipped {
		last := len(plan.Names) - 1
		plan.Names = plan.Names[:last:last]
		if plan.native && plan.Kind == "movie" {
			plan.addBareTitle()
		}
	}
	if now.Before(pick.until) {
		for i := 1; i < len(plan.Names); i++ {
			candidate := plan.Names[i]
			// A filtered search for a previous episode is not a preference
			// for downloading the entire catalog before an ordinary /match.
			if candidate.catalog {
				continue
			}
			if candidate.WithoutYear && plan.native && plan.Kind == "movie" {
				dotted := plan.dottedMovie(candidate.Title)
				if pick.method == methodKey(dotted) {
					candidate = dotted
				}
			}
			if pick.method == methodKey(candidate) {
				names := slices.Clone(plan.Names)
				copy(names[1:i+1], plan.Names[:i])
				names[0] = candidate
				plan.Names = names
				return plan, true, skipped
			}
		}
	}
	return plan, false, skipped
}

func (h *matchHistory) record(url string, plan matchPlan, name matchName, useful bool) {
	if name.catalog || plan.Kind == "" || len(plan.Names) < 2 {
		return
	}
	key := plan.historyKey(url)
	method := methodKey(name)
	h.mu.Lock()
	defer h.mu.Unlock()
	if !useful {
		if h.picks[key].method == method {
			delete(h.picks, key)
		}
		return
	}
	if name == plan.Names[0] {
		delete(h.picks, key)
		return
	}
	if h.picks == nil {
		h.picks = make(map[[32]byte]matchPick)
	}
	if _, known := h.picks[key]; !known && len(h.picks) >= maxMatchHints {
		var oldest [32]byte
		var until time.Time
		for k, pick := range h.picks {
			if until.IsZero() || pick.until.Before(until) {
				oldest, until = k, pick.until
			}
		}
		delete(h.picks, oldest)
	}
	h.picks[key] = matchPick{method: method, until: time.Now().Add(matchHintTTL)}
}

// Even repeated 404s can be title-specific. Only a method rejection is a
// capability signal. A successful concurrent search clears the cooldown.
func (h *matchHistory) observeSearch(url string, code int) {
	if code != http.StatusMethodNotAllowed && code != http.StatusOK {
		return
	}
	src := sha256.Sum256([]byte(url))
	h.mu.Lock()
	defer h.mu.Unlock()
	if code == http.StatusOK {
		delete(h.searchRetryAt, src)
		return
	}
	if h.searchRetryAt == nil || len(h.searchRetryAt) >= sourceTimingLimit {
		h.searchRetryAt = make(map[[32]byte]time.Time)
	}
	h.searchRetryAt[src] = time.Now().Add(searchRetryDelay)
}
