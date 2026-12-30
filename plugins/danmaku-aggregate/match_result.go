package main

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

type matchCall struct {
	Name           string `json:"name,omitempty"`
	Filter         string `json:"filter,omitempty"`
	Catalog        bool   `json:"catalog,omitempty"`
	Issue          string `json:"issue,omitempty"`
	CatalogSummary string `json:"catalogSummary,omitempty"`
	ElapsedMs      int64  `json:"elapsedMs"`
	Outcome        string `json:"outcome"`
	Basis          string `json:"basis,omitempty"`
}

type matchResult struct {
	episode      sourceEpisode
	name         matchName
	attempts     int
	reason       string
	searchStatus int
	calls        []matchCall
	triedTitles  []string
	// A tie between otherwise verified works may benefit from another
	// title. A rejected ID alone is never evidence of a title miss.
	tiedTitles   bool
	rejected     bool
	issueMissing bool // only after a successful search by explicit issue
}

// All attempts share the original source's matching budget. Do not multiply
// timeouts, retry a failing endpoint, or try a different work after reading it.
func (c sourceClient) identifyPlan(ctx context.Context, s source, plan matchPlan) (matchResult, error) {
	var result matchResult
	if plan.hasLocalIssue() && plan.rejectedIssues == nil {
		plan.rejectedIssues = make(rejectedIssues)
	}
	dottedFallback := false
	var anchor *checkedMatch
	for i := 0; (i < len(plan.Names) || anchor != nil) && result.attempts < maxMatchNames; i++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		var name matchName
		if anchor != nil {
			// The title already matched. Use the next attempt to check this
			// candidate's order instead of guessing another series alias.
			name = matchName{Title: result.name.Title, Via: "分集目录核对", Search: true, catalog: true}
		} else {
			name = plan.Names[i]
		}
		if name.SeriesID != "" {
			var ok bool
			if name, ok = plan.seriesAlias(ctx, name); !ok {
				continue
			}
			// A subsequent search can return the parent's foreign title.
			// Only this source may see the privately resolved name.
			plan.Names = slices.Clone(plan.Names)
			plan.Names[i] = name
		}
		if name.WithoutYear && dottedFallback {
			name = plan.dottedMovie(name.Title)
		}
		result.name = name
		result.attempts++
		if plan.assistant != nil {
			result.triedTitles = append(result.triedTitles, name.Title)
		}
		var candidates []sourceEpisode
		var catalog []upstreamAnime
		var partialCatalog bool
		var err error
		filter := ""
		started := time.Now()
		if name.Search {
			if name.catalog {
				catalog, partialCatalog, err = c.episodeListings(ctx, s, name.Title)
			} else {
				filter = "movie"
				if plan.Kind == "episode" {
					filter = strconv.Itoa(plan.Episode)
				}
				candidates, err = c.episodes(ctx, s, name.Title, filter)
			}
			if err == nil {
				result.searchStatus = http.StatusOK
			}
		} else {
			var listing matchListing
			listing, err = c.matchCandidates(ctx, s, name.FileName)
			candidates = listing.episodes
			// danmu_api's filename parser separates the year on a dot.
			// Preserve the year instead of dropping it on a clean first miss.
			dottedFallback = plan.native && plan.Kind == "movie" && plan.Year > 0 && listing.dandanEmpty
		}
		var call *matchCall
		if plan.native {
			// Never include raw player or manual probe input, source URLs,
			// upstream suggestions, or storage paths.
			value := name.FileName
			if name.Search {
				value = name.Title
			}
			result.calls = append(result.calls, matchCall{
				Name: mediaLabel(value), Filter: filter, Catalog: name.catalog, ElapsedMs: time.Since(started).Milliseconds(), Outcome: "未匹配",
			})
			call = &result.calls[len(result.calls)-1]
			if plan.hasLocalIssue() && (name.catalog || len(plan.aiOriginal) > 0) {
				call.Issue = plan.Issue.String()
			}
		}
		if err != nil {
			if call != nil {
				call.Outcome = "请求失败"
				if status, ok := err.(upstreamStatus); ok {
					call.Outcome = "HTTP " + strconv.Itoa(int(status))
				}
			}
			// Search is optional on servers implementing only /match and /comment.
			if name.Search && (err == upstreamStatus(http.StatusNotFound) || err == upstreamStatus(http.StatusMethodNotAllowed)) {
				result.searchStatus = int(err.(upstreamStatus))
				if name.catalog {
					if anchor == nil {
						result.reason = "分集目录不可用，无法核实" + plan.Issue.String() + "（HTTP " + strconv.Itoa(result.searchStatus) + "）"
					}
					return result, nil
				}
				if result.reason == "" {
					result.reason = "分集搜索未找到结果或接口不存在（HTTP 404）"
					if result.searchStatus == http.StatusMethodNotAllowed {
						result.reason = "该来源不支持分集搜索（HTTP 405）"
					}
				}
				continue
			}
			return result, err
		}
		var episode sourceEpisode
		var reason string
		if name.catalog && (partialCatalog || catalog == nil) {
			reason = "来源未返回完整分集目录，无法核实唯一正片"
			result.rejected = anchor != nil // an unresolved ordinal must still block AI
		} else if name.catalog && anchor != nil {
			episode, reason = plan.verifyIssueCatalog(name, *anchor, catalog)
		} else if name.catalog {
			review := plan.findRequestedIssue(name, catalog)
			if call != nil {
				call.CatalogSummary = review.summary
			}
			episode, reason = review.episode, review.reason
			result.issueMissing = review.missing
			result.rejected = episode.ID == 0 && !review.missing
		} else {
			review := plan.reviewMatches(name, candidates)
			episode, reason = review.episode, review.reason
			pending := review.pending
			if len(candidates) > 0 && episode.ID == 0 {
				result.tiedTitles = result.tiedTitles || review.tiedTitles
				result.rejected = result.rejected || !review.tiedTitles
				if plan.rejectedIssues != nil {
					for _, row := range candidates {
						plan.rejectedIssues[row.ID] = true
					}
				}
			}
			if pending != nil && plan.native && !plan.hasLocalIssue() && plan.Episode > 0 && plan.Season > 0 &&
				slices.ContainsFunc(plan.Names, func(n matchName) bool { return n.Search }) {
				anchor = pending
			}
		}
		if episode.ID > 0 {
			if call != nil {
				call.Outcome = "已匹配"
				call.Basis = episode.basis
				if episode.Suggested {
					call.Outcome = "已核对唯一候选"
				}
			}
			result.episode = episode
			result.reason = ""
			return result, nil
		}
		if reason != "" {
			if call != nil {
				call.Outcome = reason
			}
			result.reason = reason
		}
		if name.catalog {
			// Do not repeat the directory request or guess by position.
			return result, nil
		}
	}
	return result, nil
}

type checkedMatch struct {
	sourceEpisode
	issue      issueLabel
	needsOrder bool
}

func (m matchPlan) selectMatch(name matchName, candidates []sourceEpisode) (sourceEpisode, string) {
	review := m.reviewMatches(name, candidates)
	return review.episode, review.reason
}

type matchReview struct {
	episode    sourceEpisode
	reason     string
	pending    *checkedMatch
	tiedTitles bool
}

// A positive /match with a single ID may omit all other metadata. Search
// results and multiple matches are suggestions and need independent evidence.
// An issue without a verified sequence number is never a playable ID here.
func (m matchPlan) reviewMatches(name matchName, candidates []sourceEpisode) matchReview {
	best := sourceEpisode{}
	var pending *checkedMatch
	ambiguous := false
	bestScore, tied, reason := -1, false, ""
	for _, raw := range candidates {
		if raw.ID <= 0 {
			continue
		}
		candidate := checkedMatch{sourceEpisode: raw}
		score, rejected := m.matchScore(name, &candidate)
		if rejected == "" && len(m.aiOriginal) != 0 {
			rejected = m.checkAIResult(name, &candidate)
		}
		if rejected != "" {
			reason = rejected
			continue
		}
		if m.rejectedIssues[raw.ID] {
			reason = "同一分集编号先前已被排除，不能用别名重新选取"
			continue
		}
		if candidate.needsOrder {
			if pending != nil && (pending.ID != candidate.ID || pending.AnimeID != candidate.AnimeID || pending.issue != candidate.issue) {
				ambiguous = true
			}
			pending = &candidate
			continue
		}
		if score > bestScore {
			best, bestScore, tied = candidate.sourceEpisode, score, false
		} else if score == bestScore && candidate.ID != best.ID {
			tied = true
		}
	}
	if tied || len(candidates) > 1 && bestScore >= 0 && bestScore < 4 || best.ID == 0 && ambiguous {
		return matchReview{reason: "有多个候选，无法确认唯一作品", tiedTitles: tied && bestScore >= 4 && pending == nil}
	}
	if best.ID > 0 {
		if best.basis == "" || bestScore < 4 {
			best.basis = m.matchBasis(name, best, bestScore)
		}
		return matchReview{episode: best}
	}
	if pending != nil {
		reason = "需要 " + m.requestedLabel() + "，来源标为 " + pending.issue.String() + "，未核实集序"
	}
	return matchReview{reason: reason, pending: pending}
}

func (m matchPlan) matchScore(name matchName, ep *checkedMatch) (int, string) {
	if m.Kind == "" {
		if ep.Suggested {
			return 0, "来源未确认匹配"
		}
		return 0, ""
	}
	movie, series := workType(ep.sourceEpisode)
	if len(m.aiOriginal) > 0 {
		// Apply all the strict search checks to an AI-assisted /match.
		name.Search = true
		if !ep.confirmed || (m.Kind == "episode" && !series) {
			return 0, "AI 别名未得到来源明确确认"
		}
	}
	if m.Kind == "movie" && series || m.Kind == "episode" && movie {
		return 0, "电影和剧集类型不符"
	}
	strict := name.Search || name.WithoutYear || ep.Suggested || m.hasLocalIssue()
	if m.hasLocalIssue() && (nonRegularIssue(ep.AnimeTitle) || issueExtra.MatchString(ep.Title)) {
		return 0, "返回的是预告、加更或其他非正片内容"
	}
	if extraLabel.MatchString(ep.Title) || (m.Kind == "movie" || m.Season > 0) && specialLabel.MatchString(ep.Title) {
		return 0, "返回的是预告、花絮或特别篇"
	}
	raw := strings.TrimSpace(normalizeWidth(ep.AnimeTitle))
	raw = platformPrefix.ReplaceAllString(platformSuffix.ReplaceAllString(raw, ""), "")
	// danmu_api uses this literal placeholder when a platform lacks a year.
	raw = strings.TrimSpace(strings.TrimSuffix(raw, "(N/A)"))
	names := libraryTitles(raw, m.Year)
	var label string
	var year int
	if len(names) > 0 {
		label, year = names[0].title, names[0].year
	}
	score := 0
	var rejected string
	if m.Kind == "movie" {
		if (name.Search || ep.Suggested) && !movie {
			return 0, "无法确认搜索结果为电影"
		}
		score, rejected = m.checkMovie(ep.sourceEpisode, year, strict)
	} else {
		show := seriesParts(label, m.knownTitle(name, titleKey(label)))
		if show.season >= 0 || show.numbered() {
			label = show.title
		}
		score, rejected = m.checkEpisode(name, ep, show, series)
		if ep.issue.Part != "" || ep.issue.Number > 0 && ep.issue.Number != m.Episode {
			strict = true
		}
	}
	if rejected != "" {
		return 0, rejected
	}

	key := titleKey(label)
	if m.knownTitle(name, key) {
		return score + 4, ""
	}
	if m.sequelConflict(name, key) {
		return 0, "作品的续作编号不符"
	}
	for _, alias := range ep.Aliases {
		title, y := cleanTitle(alias, false, m.Year)
		if m.Kind == "episode" {
			title = m.seriesTitle(title)
		}
		if (m.Kind != "movie" || y == 0 || m.Year == 0 || y == m.Year) && m.knownTitle(name, titleKey(title)) {
			return score + 4, ""
		}
	}
	for i, alias := range names {
		if i == 0 {
			continue
		}
		if m.Kind == "episode" {
			alias.title = m.seriesTitle(alias.title)
		}
		if (m.Kind != "movie" || alias.year == 0 || m.Year == 0 || alias.year == m.Year) && m.knownTitle(name, titleKey(alias.title)) {
			return score + 4, ""
		}
	}
	if strict {
		return 0, "无法核对返回的作品名"
	}
	if raw != "" && (key == "" || !m.possibleTranslation(name, key)) {
		return 0, "返回的作品名不符"
	}
	return score, ""
}
