package main

import (
	"fmt"
	"regexp"
	"strings"
)

// Number is the variety show's 期 number. Zero means absent, -1 conflicting.
// Only normalized numbers and a single part marker can reach the match key.
type issueLabel struct {
	Number int
	Part   string
}

func (i issueLabel) merge(other issueLabel) issueLabel {
	if i.Number == 0 {
		return other
	}
	if other.Number == 0 {
		return i
	}
	if i.Number != other.Number || i.Part != "" && other.Part != "" && i.Part != other.Part {
		return issueLabel{Number: -1}
	}
	if i.Part == "" {
		return other
	}
	return i
}

func (i issueLabel) String() string {
	if i.Number <= 0 {
		return ""
	}
	v := fmt.Sprintf("第%d期", i.Number)
	if i.Part != "" {
		v += "（" + i.Part + "）"
	}
	return v
}

var (
	issueMarker    = regexp.MustCompile(`第\s*(` + hanNumber + `)\s*期`)
	issuePartStart = regexp.MustCompile(`^[\s._:：-]*[(【\[]?\s*([上中下])(?:半[期场場部]|[篇集部])?(?:$|[\s.、，,():：【】\[\]_-])`)
	issuePartEnd   = regexp.MustCompile(`[(【\[]\s*([上中下])(?:半[期场場部]|[篇集部])?\s*[)】\]]\s*$`)
	issueCombined  = regexp.MustCompile(`(?:^|[(【\[])[\s._:：-]*[上中下](?:半[期场場部]|[篇集部])?[\s+、/和至&~()【】\[\]-]*[上中下](?:半[期场場部]|[篇集部])?(?:$|[\s.、，,):：】\]_-])`)
	issueExtra     = regexp.MustCompile(`(?i)加更|加長版|加长版|会员版|會員版|纯享|純享|超前版|未播|彩蛋|抢先版|特别版|特別版|特辑|特輯|精华版|精華版|衍生版|预热|預熱|先导|先導|(?:^|[^a-z])plus(?:$|[^a-z])`)
)

// Input has already had full-width forms normalized. danmu_api can place
// the date before 第N期 and put (上) either here or after the whole subtitle.
func parseIssue(value string) (issueLabel, int) {
	if !strings.Contains(value, "期") {
		return issueLabel{}, -1
	}
	loc := issueMarker.FindStringSubmatchIndex(value)
	if loc == nil {
		return issueLabel{}, -1
	}
	suffix := value[loc[1]:]
	issue := issueLabel{Number: parseNumber(value[loc[2]:loc[3]])}
	if issue.Number <= 0 || issueMarker.MatchString(suffix) || issueCombined.MatchString(suffix) {
		return issueLabel{Number: -1}, loc[0]
	}
	if part := issuePartStart.FindStringSubmatch(suffix); part != nil {
		issue.Part = part[1]
	}
	if part := issuePartEnd.FindStringSubmatch(suffix); part != nil {
		issue = issue.merge(issueLabel{Number: issue.Number, Part: part[1]})
	}
	return issue, loc[0]
}

// Only a label on the episode itself can verify a requested issue. Some
// endpoints return "第N期" in the number field instead of the title.
func (ep sourceEpisode) explicitIssue() issueLabel {
	label, _ := parseIssue(normalizeWidth(ep.Title))
	field := strings.TrimSpace(normalizeWidth(ep.Number))
	if field != "" && issueMarker.FindString(field) == field {
		other, _ := parseIssue(field)
		label = label.merge(other)
	}
	return label
}

// No upstream titles, paths or free-form values are interpolated here.
func episodeLabel(season, episode int) string {
	switch {
	case season >= 0 && episode >= 0:
		return fmt.Sprintf("S%02dE%02d", season, episode)
	case season >= 0:
		return fmt.Sprintf("第%d季", season)
	case episode >= 0:
		return fmt.Sprintf("第%d集", episode)
	default:
		return "未标季集号"
	}
}

func (m matchPlan) requestedLabel() string {
	label := episodeLabel(m.Season, m.Episode)
	if m.Issue.Number > 0 {
		label += " " + m.Issue.String()
	}
	return label
}

func (m matchPlan) numberConflict(season, episode int) string {
	return "需要 " + m.requestedLabel() + "，来源标为 " + episodeLabel(season, episode)
}
