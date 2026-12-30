package main

import (
	_ "embed"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// The original OpenCC table and license are kept with this plugin. No title
// ever needs to go to a third party for script conversion.
//
//go:embed dictionary/TSCharacters.txt
var traditionalCharacters string

var simplifiedCharacters = func() map[rune]rune {
	table := make(map[rune]rune, 4200)
	for line := range strings.SplitSeq(traditionalCharacters, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		// If the original is itself a simplified spelling (e.g. 乾),
		// conversion would need context. Leave it alone.
		if !slices.Contains(fields[1:], fields[0]) {
			table[[]rune(fields[0])[0]] = []rune(fields[1])[0]
		}
	}
	return table
}()

func simplifiedTitle(s string) string {
	if strings.ContainsFunc(s, func(r rune) bool {
		return unicode.In(r, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
	}) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if v, ok := simplifiedCharacters[r]; ok {
			return v
		}
		return r
	}, s)
}

// Normalize before path and secret checks so full-width separators cannot
// become a URL after a title has passed validation.
func normalizeWidth(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '　':
			return ' '
		case r >= '０' && r <= '９', r >= 'Ａ' && r <= 'Ｚ', r >= 'ａ' && r <= 'ｚ',
			strings.ContainsRune("（）［］｛｝－＿．／＼？＝＆＃＠", r):
			return r - 0xfee0
		case r == '\u200b', r == '\ufeff':
			return -1
		}
		return r
	}, s)
}

var (
	editionSuffix     = regexp.MustCompile(`(?i)[\s._-]*(?:\(|\[|【)(?:国[语語]|國語|粤语|粵語|普通话|普通話|日语|英语|配音|双语|雙語|原声|原聲|国语配音|简中|繁中|简繁|简繁中字|简繁字幕|简体中文|繁體中文|中英双字|中文字幕|中字|高清|超清|蓝光|修复|修復|重制|重製|4k|uhd|hdr|imax|[248]k修复|[0-9]{3,4}p)(?:版)?(?:\)|\]|】)$`)
	teamTag           = regexp.MustCompile(`^(?:\[[^]\r\n]{0,40}(?:字幕组|字幕組|汉化组|漢化組|字幕社)\]|【[^】\r\n]{0,40}(?:字幕组|字幕組|汉化组|漢化組|字幕社)】)[ ._-]*`)
	parenthesizedName = regexp.MustCompile(`^(.+?)\s*\(([^()]+)\)$`)
)

func stripEditions(s string) string {
	s = strings.TrimSpace(s)
	for i := 0; i < 4; i++ {
		next := strings.TrimSpace(editionSuffix.ReplaceAllString(s, ""))
		if next == s {
			break
		}
		s = next
	}
	return s
}

func unwrapTitle(s string) string {
	if inner, ok := strings.CutPrefix(s, "《"); ok {
		if inner, ok = strings.CutSuffix(inner, "》"); ok && !strings.ContainsAny(inner, "《》") {
			return strings.TrimSpace(inner)
		}
	}
	return s
}

type titleVariant struct {
	title string
	year  int
}

// Only split a parenthetical bilingual pair when the writing systems differ.
// Preserve genuine title text such as The Office (US) and chapter numbers.
func libraryTitles(label string, knownYear int) []titleVariant {
	var variants []titleVariant
	for _, value := range strings.Split(libraryLabel(label), " / ") {
		title, year := cleanTitle(value, false, knownYear)
		if title == "" {
			continue
		}
		if pair := parenthesizedName.FindStringSubmatch(title); pair != nil {
			left, right := unwrapTitle(strings.TrimSpace(pair[1])), strings.TrimSpace(pair[2])
			if left != "" && right != "" && bilingualPair(left, right) {
				variants = append(variants, titleVariant{left, year}, titleVariant{right, year})
				continue
			}
		}
		variants = append(variants, titleVariant{title, year})
	}
	return variants
}

func bilingualPair(left, right string) bool {
	hasHan := func(s string) bool {
		return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) })
	}
	hasLatin := func(s string) bool {
		return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Latin, r) })
	}
	if len(right) <= 2 || releaseSuffix.MatchString(right) || strings.ContainsAny(right, "@/\\") {
		return false
	}
	return hasHan(left) && !hasHan(right) && hasLatin(right) || !hasHan(left) && hasLatin(left) && hasHan(right)
}
