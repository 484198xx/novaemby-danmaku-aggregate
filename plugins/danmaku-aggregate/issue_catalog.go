package main

import (
	"fmt"
	"regexp"
	"strings"
)

// Limit both the explicit issue lookup and the more conservative order
// check used when only an episode number is known.
const maxIssueCatalog = 512

// Per request, per source. An alias must not recycle the same ID that the
// source previously associated with another installment or a trailer.
type rejectedIssues map[int64]bool

var episodePlatform = regexp.MustCompile(`^\s*(?:【([^】]{1,32})】|\[([^]]{1,32})\])`)

func issuePlatform(s string) string {
	if tag := episodePlatform.FindStringSubmatch(normalizeWidth(s)); tag != nil {
		return strings.ToLower(strings.TrimSpace(tag[1] + tag[2]))
	}
	return ""
}

// A local issue label is independent evidence. Unlike an ordinal check,
// this can select a different ID from the filename match, but never by
// position. Only a genuine absence can be retried with an alternate title.
type issueReview struct {
	episode sourceEpisode
	reason  string
	summary string
	missing bool
}

func nonRegularIssue(title string) bool {
	return extraLabel.MatchString(title) || specialLabel.MatchString(title) || issueExtra.MatchString(title)
}

func (m matchPlan) findRequestedIssue(name matchName, catalog []upstreamAnime) issueReview {
	wanted := m.Issue.String()
	if !m.hasLocalIssue() || len(m.aiOriginal) != 0 {
		return issueReview{reason: "缺少可核对的本地期号"}
	}
	if catalog == nil {
		return issueReview{reason: "来源没有返回可核对的分集目录"}
	}
	name.Search = true
	total := 0
	for _, group := range catalog {
		total += max(len(group.Episodes), len(group.EpisodeList))
		if total > maxIssueCatalog {
			return issueReview{reason: "分集目录过长，无法唯一核实" + wanted}
		}
	}
	var found sourceEpisode
	var conflict string
	seen := make(map[int64]int, total)
	numbers := make(map[int]bool)
	extras, matches := 0, 0
	for _, group := range catalog {
		rows := group.episodes()
		if len(rows) != max(len(group.Episodes), len(group.EpisodeList)) {
			return issueReview{reason: "分集目录有无效条目，无法唯一核实" + wanted}
		}
		extraGroup := nonRegularIssue(group.Title)
		for _, row := range rows {
			seen[row.ID]++
			if extraGroup || nonRegularIssue(row.Title) {
				extras++
				continue
			}
			// Do not infer the installment from the series name or a
			// numeric episodeNumber, even when it equals the local issue.
			label := row.explicitIssue()
			if label.Number > 0 {
				numbers[label.Number] = true
			}
			if label.Number != m.Issue.Number {
				continue
			}
			if label != m.Issue {
				conflict = "分集目录的" + wanted + "分段与媒体库不一致"
				continue
			}
			ep := checkedMatch{sourceEpisode: row}
			_, series := workType(row)
			if !series {
				conflict = "分集目录无法核实" + wanted + "的作品类型"
				continue
			}
			if _, why := m.matchScore(name, &ep); why != "" {
				conflict = "分集目录中" + wanted + "未通过核验，" + why
				continue
			}
			if ep.needsOrder || ep.issue != m.Issue {
				conflict = "分集目录无法核实" + wanted + "的分段"
				continue
			}
			matches++
			found = row
		}
	}
	// Counts are safe for copied diagnostics. Never expose provider titles,
	// episode IDs, private URLs or the contents of the directory.
	info := fmt.Sprintf("目录 %d 条，识别 %d 个不同期号，跳过 %d 条非正片", total, len(numbers), extras)
	reject := func(reason string) issueReview { return issueReview{summary: info, reason: reason} }
	if matches > 1 {
		return reject("分集目录中有多条" + wanted + "正片，无法唯一确认")
	}
	if found.ID != 0 {
		if m.rejectedIssues[found.ID] {
			return reject("目录与先前结果对同一分集编号的标注不一致")
		}
		if seen[found.ID] != 1 {
			return reject("分集目录中" + wanted + "的编号重复")
		}
		if m.Issue.Part != "" {
			// An upper/lower part can be a separate numbered episode. When
			// changing candidates, require independent episode evidence too,
			// without letting the local part prove its own ordinal.
			check := m
			check.Issue = issueLabel{}
			check.rejectedIssues = nil // other rows may establish order, never selection
			anchor := checkedMatch{sourceEpisode: found, issue: m.Issue}
			if verified, why := check.verifyIssueCatalog(name, anchor, catalog); verified.ID == 0 {
				return reject(why)
			}
		}
		found.basis = "已在分集目录核实" + wanted + "正片"
		return issueReview{episode: found, summary: info}
	}
	if conflict != "" {
		return reject(conflict)
	}
	if m.rejectedIssues != nil {
		for id := range seen {
			m.rejectedIssues[id] = true
		}
	}
	return issueReview{missing: true, summary: info, reason: "分集目录未找到" + wanted + "正片"}
}

func followsIssue(prev, next issueLabel) bool {
	switch prev.Part {
	case "上":
		return next.Number == prev.Number && (next.Part == "中" || next.Part == "下")
	case "中":
		return next.Number == prev.Number && next.Part == "下"
	default:
		return next.Number == prev.Number+1 && (next.Part == "" || next.Part == "上")
	}
}

func (m matchPlan) verifyIssueCatalog(name matchName, anchor checkedMatch, catalog []upstreamAnime) (sourceEpisode, string) {
	fail := func(reason string) (sourceEpisode, string) {
		return sourceEpisode{}, "需要 " + m.requestedLabel() + "，来源标为 " + anchor.issue.String() + "，" + reason
	}
	var rows []sourceEpisode
	var target sourceEpisode
	for _, group := range catalog {
		id, _ := group.ID.Int64()
		if anchor.AnimeID > 0 && id != anchor.AnimeID {
			continue
		}
		episodes := group.episodes()
		for _, row := range episodes {
			if row.ID != anchor.ID {
				continue
			}
			if target.ID != 0 {
				return fail("分集目录中有重复条目")
			}
			if len(episodes) != max(len(group.Episodes), len(group.EpisodeList)) {
				return fail("分集目录有无效条目")
			}
			rows, target = episodes, row
		}
	}
	if target.ID == 0 {
		return fail("分集目录未找到同一候选")
	}
	platform := issuePlatform(target.Title)
	if tag := issuePlatform(anchor.Title); tag != "" && platform != "" && tag != platform {
		return fail("分集目录与候选的平台不一致")
	}
	if len(rows) > maxIssueCatalog {
		return fail("分集目录过长，无法可靠核对")
	}
	if numberedEpisode(target.Title).issue != anchor.issue {
		return fail("分集目录与候选的期号或分段不一致")
	}
	// Some catalogs include episodeNumber even when /match omits it.
	// A concrete, independently verified episode number wins over position.
	if direct, _ := m.selectMatch(name, []sourceEpisode{target}); direct.ID > 0 {
		verified, _ := m.selectMatch(name, rows)
		if verified.ID != anchor.ID {
			return fail("目录中的集号不能唯一确定该分集")
		}
		verified.basis = "分集目录已核实 " + episodeLabel(m.Season, m.Episode) + " 对应" + anchor.issue.String()
		return verified, ""
	}
	if m.Episode <= 0 || len(rows) < m.Episode {
		return fail("目录不足以核对集序")
	}
	if rows[m.Episode-1].ID != anchor.ID {
		return fail("目录中该集与候选不一致")
	}
	// Verify the whole order as supplied. Never sort, divide an episode
	// number by two, omit an extra, or silently bridge a missing part.
	var previous issueLabel
	seen := make(map[int64]bool, len(rows))
	split := false
	for index, row := range rows {
		if seen[row.ID] || row.SeasonID != target.SeasonID || issuePlatform(row.Title) != platform {
			return fail("分集目录有重复条目或混合了不同季、平台")
		}
		seen[row.ID] = true
		issue := numberedEpisode(row.Title).issue
		if !followsIssue(previous, issue) {
			return fail("期号或分段不连续")
		}
		split = split || issue.Part != ""
		// Reuse the same type, season, title and explicit number checks on
		// every entry. Only the expected ordinal is local to this loop.
		check := m
		check.Episode, check.Issue = index+1, issue
		if verified, _ := check.selectMatch(name, []sourceEpisode{row}); verified.ID == 0 {
			return fail("目录包含非正片或编号冲突")
		}
		previous = issue
	}
	// A later issue may still be airing. Its as-yet unpublished last
	// part has no bearing on a fully verified earlier installment.
	if !split || (previous.Number == anchor.issue.Number && (previous.Part == "上" || previous.Part == "中")) {
		return fail("分集目录缺少完整的分段")
	}
	target.basis = "已核对分集目录，" + episodeLabel(m.Season, m.Episode) + " 对应" + anchor.issue.String()
	return target, ""
}
