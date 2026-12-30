package main

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var aiPrivateText = regexp.MustCompile(`(?i)(?:api[ _-]?key|bearer|access[ _-]?token|passw(?:or)?d|secret|token|https?:|www\.|sk-[a-z0-9_-]{8,}|\d{1,3}(?:\.\d{1,3}){3}|[a-z0-9_-]{32,})`)

var aiSequel = regexp.MustCompile(`(?:[0-9]+|[Ⅰ-Ⅻⅰ-ⅻ]+|[一二三四五六七八九十]+)$`)

func changedAISequel(original, proposed string) bool {
	a, b := titleKey(original), titleKey(proposed)
	left, right := aiSequel.FindString(a), aiSequel.FindString(b)
	return left != right && closeAITitle(strings.TrimSuffix(a, left), strings.TrimSuffix(b, right))
}

// A model can only supply a short title. It cannot specify an endpoint,
// choose a platform, provide an episode ID, or modify local year/numbering.
func safeAITitle(s string) bool {
	if s == "" || len(s) > compatTextLimit || utf8.RuneCountInString(s) > 100 || !utf8.ValidString(s) ||
		mediaLabel(s) != s || opaqueName.MatchString(s) || aiPrivateText.MatchString(s) ||
		strings.ContainsAny(s, "@#?&%=|<>`{};") || strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Cf) }) {
		return false
	}
	return titleKey(s) != "" && !videoExtension.MatchString(s) && !releaseSuffix.MatchString(s)
}

const aiNoAlias = "AI 没有找到可信的别名"

func parseAIReply(content string) (string, string) {
	invalid := "AI 回复不是可用的单个片名"
	text := strings.TrimSpace(content)
	if strings.HasPrefix(text, "```json") && strings.HasSuffix(text, "```") {
		text = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(text, "```json"), "```"))
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		return "", invalid
	}
	field, err := decoder.Token()
	var value *string
	if err != nil || field != "title" || decoder.Decode(&value) != nil || value == nil || decoder.More() {
		return "", invalid
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		return "", invalid
	}
	title := normalizeWidth(strings.TrimSpace(*value))
	if title == "" {
		return "", aiNoAlias
	}
	if !safeAITitle(title) || extraLabel.MatchString(title) || specialLabel.MatchString(title) || yearEnd.MatchString(title) {
		return "", invalid
	}
	parts := splitEpisode(title)
	if parts.numbered() || parts.season >= 0 || parts.multiple || parts.partial {
		return "", "AI 回复包含季集号或分段，已忽略"
	}
	return strings.Join(strings.Fields(title), " "), ""
}

// An echoed model suggestion by itself is not proof of identity. Accept
// formatting differences and single-character corrections only if all
// existing digits agree. Distinct names need independent source evidence.
func closeAITitle(a, b string) bool {
	a, b = titleKey(a), titleKey(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	left, right := []rune(a), []rune(b)
	if len(left) > len(right) {
		left, right = right, left
	}
	if len(left) < 3 || len(right)-len(left) > 1 {
		return false
	}
	for i, r := range left {
		if r == right[i] {
			continue
		}
		if unicode.IsNumber(right[i]) || (len(left) == len(right) && unicode.IsNumber(r)) {
			return false
		}
		if len(left) == len(right) {
			return string(left[i+1:]) == string(right[i+1:])
		}
		return string(left[i:]) == string(right[i+1:])
	}
	return !unicode.IsNumber(right[len(right)-1])
}

func (m matchPlan) checkAIResult(name matchName, ep *checkedMatch) string {
	if m.hasLocalIssue() && (ep.issue != m.Issue || ep.explicitIssue() != m.Issue) {
		return "AI 别名结果未明确标注" + m.Issue.String() + "，已忽略"
	}
	if ep.needsOrder {
		return "AI 别名缺少明确的分集对应关系"
	}
	if ep.AnimeTitle == "" {
		return "来源未提供可核对的作品名"
	}
	// matchScore already required a known title, the correct type,
	// and the original release year or season/episode.
	// Also compare to the original, which was never replaced in the library.
	raw := platformPrefix.ReplaceAllString(platformSuffix.ReplaceAllString(normalizeWidth(ep.AnimeTitle), ""), "")
	names := libraryTitles(strings.TrimSuffix(strings.TrimSpace(raw), "(N/A)"), m.Year)
	for _, alias := range ep.Aliases {
		names = append(names, libraryTitles(alias, m.Year)...)
	}
	for _, original := range m.aiOriginal {
		if closeAITitle(original, name.Title) {
			ep.basis = "已核对原片名的写法与来源的作品资料"
			return ""
		}
		for _, n := range names {
			if m.Kind == "movie" && n.year > 0 && n.year != m.Year {
				continue
			}
			if m.Kind == "episode" {
				n.title = m.seriesTitle(n.title)
			}
			if titleKey(original) != "" && titleKey(n.title) == titleKey(original) {
				ep.basis = "来源返回的片名或别名与媒体库一致"
				return ""
			}
		}
	}
	return "来源未能证实 AI 别名与原作品相同"
}
