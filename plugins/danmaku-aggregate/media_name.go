package main

import (
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var (
	hanDigits        = map[rune]int{'零': 0, '〇': 0, '一': 1, '二': 2, '两': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	videoExtension   = regexp.MustCompile(`(?i)\.(mkv|mp4|m4v|avi|mov|m2ts|ts|flv|webm|strm|wmv|mpg|mpeg|iso|rmvb)$`)
	releaseSuffix    = regexp.MustCompile(`(?i)(?:^|[\s._\-\[【(（])(?:[248]k|(?:4320|2160|1080|720|480)[pi]|uhd|web[ .-]?(?:dl|rip)|blu[ .-]?ray|b[dr]rip|remux|hdr10\+?|hdr|dovi|x26[45]|h[.]?26[45]|hevc|avc|10bit|dts[-.]?hd|truehd|atmos)(?:\b|$)`)
	groupPrefix      = regexp.MustCompile(`^(?:\[[^]\r\n]{1,48}\]|【[^】\r\n]{1,48}】)[ ._-]*`)
	identifierSuffix = regexp.MustCompile(`(?i)[ ._-]*[\[{【](?:tmdb|imdb|tvdb|douban)(?:id)?[ =:_-]+(?:tt)?\d+[\]}】].*$`)
	yearEnd          = regexp.MustCompile(`(?:[\(（\[【]\s*((?:18|19|20)\d{2})\s*[\)）\]】]|[ ._]((?:18|19|20)\d{2}))$`)
	opaqueName       = regexp.MustCompile(`(?i)^(?:[0-9]{6,}|[0-9a-f]{16,}|[a-z0-9_-]{32,}|[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12})$`)
	privateName      = regexp.MustCompile(`(?i)(?:[?&#](?:[^=&\s]*=)|(?:api[_-]?key|token|sign(?:ature)?|password|auth|access[_-]?key)=|%2f|%5c|%3f|%23|%3d|://)`)
)

// A library title can be a literal URL or path when scraping failed. Never use
// that value as a label or pass it on as a title to an external service.
func mediaLabel(value string) string {
	value = strings.TrimSpace(normalizeWidth(value))
	if len(value) > compatTextLimit || strings.ContainsAny(value, "\\/\r\n\x00") || privateName.MatchString(value) {
		return ""
	}
	value = compatText(value)
	if privateName.MatchString(value) {
		return ""
	}
	return value
}

// Only a spaced slash between individually safe labels denotes an alias.
func libraryLabel(value string) string {
	if len(value) > compatTextLimit {
		return ""
	}
	labels := strings.Split(normalizeWidth(value), " / ")
	if len(labels) > 4 {
		return ""
	}
	for i, part := range labels {
		labels[i] = mediaLabel(part)
		if labels[i] == "" {
			return ""
		}
	}
	return strings.Join(labels, " / ")
}

// Only local media basenames are evidence for native matching. For an explicit
// player /match request, a URL may carry the media name in its last segment.
func mediaBase(value string, player bool) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	if strings.Contains(value, "://") {
		u, err := url.Parse(value)
		if !player || err != nil || u.Host == "" || !videoExtension.MatchString(u.Path) {
			return ""
		}
		value = u.Path
	}
	value, _, _ = strings.Cut(value, "?")
	value, _, _ = strings.Cut(value, "#")
	if value == "" || strings.HasSuffix(value, "/") {
		return ""
	}
	base := mediaLabel(path.Base(value))
	if base == "." || base == ".." || !player && !videoExtension.MatchString(base) || opaqueName.MatchString(videoExtension.ReplaceAllString(base, "")) {
		return ""
	}
	return base
}

func cleanTitle(value string, file bool, knownYear int) (string, int) {
	value = mediaLabel(value)
	stem := videoExtension.ReplaceAllString(value, "")
	if stem != value {
		file = true
	}
	stem = teamTag.ReplaceAllString(identifierSuffix.ReplaceAllString(stem, ""), "")
	if i := releaseSuffix.FindStringIndex(stem); i != nil && i[0] > 0 {
		stem = stem[:i[0]]
		file = true
	}
	if file {
		stem = groupPrefix.ReplaceAllString(stem, "")
	}
	stem = stripEditions(strings.Trim(stem, " ._-–—"))
	year := 0
	if match := yearEnd.FindStringSubmatch(stem); match != nil {
		n, _ := strconv.Atoi(match[1] + match[2])
		// Do not remove title digits such as "1917" or "Blade Runner 2049".
		if match[1] != "" || knownYear == n || file && (match[0][0] != ' ' || knownYear == 0) {
			if title := strings.Trim(strings.TrimSuffix(stem, match[0]), " ._-–—"); title != "" {
				stem, year = title, n
			}
		}
	}
	stem = unwrapTitle(stripEditions(stem))
	if file {
		stem = strings.NewReplacer(".", " ", "_", " ").Replace(stem)
	}
	stem = strings.Join(strings.Fields(stem), " ")
	switch strings.ToLower(stem) {
	case "", "unknown", "null", "n/a", "未命名", "未知", "未知影片", "未知电影", "未知剧集":
		return "", 0
	case "index", "stream", "file", "video", "movie", "play", "download", "playlist":
		if file {
			return "", 0
		}
	}
	if opaqueName.MatchString(stem) || !strings.ContainsFunc(stem, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return "", 0
	}
	return stem, year
}

const hanNumber = `[0-9零〇一二两三四五六七八九十百]{1,5}`

var (
	seasonMarker    = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])((?:s|season)[ ._-]*(\d{1,3}))(?:[^0-9]|$)|第\s*(` + hanNumber + `)\s*(?:季|部)|(?:^|[^a-z0-9])((\d{1,3})(?:st|nd|rd|th)[ ._-]+season)\b`)
	episodeMarker   = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])((?:s[ ._-]*(\d{1,3})[ ._-]*)?(?:episode|ep|e)[ ._-]*(\d{1,5}))(?:[^0-9]|$)|第\s*(` + hanNumber + `)\s*(?:集|话|話|回)|(?:^|[^a-z0-9])((\d{1,2})[x×](\d{1,3}))(?:[^0-9a-z]|$)`)
	episodeRange    = regexp.MustCompile(`(?i)(?:e(?:p|pisode)?[ ._-]*\d{1,5}|第\s*` + hanNumber + `\s*[集话話期回]?|\d{1,2}[x×]\d{1,3})\s*(?:[-~～–—+&至]\s*(?:s\d+)?(?:ep?|第)?\s*(?:\d{1,5}|` + hanNumber + `(?:[集话話期回\s._:：-]|$))|e\d+)`)
	numericEpisode  = regexp.MustCompile(`(?:^|[ ._\-–—]+)([0-9]{1,3})$|[\[【(]([0-9]{1,3})[\]】)]$`)
	clashingNumbers = regexp.MustCompile(`\d[._\-/~～–—+&至]\s*\d|[0-9]\s+(?:-|~|～|–|—|至)\s*[0-9]`)
	platformNumber  = regexp.MustCompile(`^(?:【[^】]{1,32}】|\[[^]]{1,32}\])\s*([0-9]{1,3})$`)
	partialEpisode  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:s[ ._-]*\d+[ ._-]*)?(?:e(?:p|pisode)?|第)[ ._-]*\d+(?:\.\d{1,2}(?:[^0-9]|$)|[ab](?:[^a-z0-9]|$))`)
	specialEpisode  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])((?:sp|special|ova|oad|特别篇|特別篇|番外篇?)[ ._-]*(\d{1,3}))(?:[^0-9]|$)`)
)

func parseNumber(text string) int {
	if text == "" {
		return -1
	}
	if n, err := strconv.Atoi(text); err == nil {
		return n
	}
	total, digit := 0, 0
	for _, r := range text {
		switch r {
		case '百', '十':
			unit := 10
			if r == '百' {
				unit = 100
			}
			total += max(1, digit) * unit
			digit = 0
		default:
			value, ok := hanDigits[r]
			if !ok {
				return -1
			}
			digit = digit*10 + value
		}
	}
	return total + digit
}

type episodeParts struct {
	title           string
	season, episode int        // -1 means absent. Season zero is a real specials season.
	issue           issueLabel // A numbered variety show installment can span several episodes.
	multiple        bool
	partial, loose  bool
}

func (p episodeParts) numbered() bool {
	return p.episode >= 0 || p.issue.Number != 0
}

// Keep the byte offset of the captured marker, not a preceding Chinese
// character consumed as its boundary. A standalone episode title is not a show.
func splitEpisode(value string) episodeParts {
	value = videoExtension.ReplaceAllString(normalizeWidth(value), "")
	rangeText := value
	if loc := releaseSuffix.FindStringIndex(value); loc != nil && loc[0] > 0 {
		rangeText = value[:loc[0]]
	}
	parts := episodeParts{season: -1, episode: -1, multiple: episodeRange.MatchString(rangeText)}
	parts.partial = partialEpisode.MatchString(rangeText)
	start := len(value)
	for offset := 0; offset < len(rangeText); {
		rest := rangeText[offset:]
		m := episodeMarker.FindStringSubmatchIndex(rest)
		if m == nil {
			break
		}
		season, episode := -1, -1
		var pos, end int
		if m[2] >= 0 {
			pos, end = m[2], m[3]
			episode = parseNumber(rest[m[6]:m[7]])
			if m[4] >= 0 {
				season = parseNumber(rest[m[4]:m[5]])
			}
		} else if m[8] >= 0 {
			pos, end = m[0], m[1]
			episode = parseNumber(rest[m[8]:m[9]])
		} else {
			pos, end = m[10], m[11]
			season = parseNumber(rest[m[12]:m[13]])
			episode = parseNumber(rest[m[14]:m[15]])
		}
		// A repeated label such as S01E06 第6集 is normal. Do not ignore
		// a second explicit marker that contradicts the first one.
		if (parts.episode >= 0 && parts.episode != episode) || (season >= 0 && parts.season >= 0 && parts.season != season) {
			parts.multiple = true
			break
		}
		start = min(start, offset+pos)
		parts.episode = episode
		if season >= 0 {
			parts.season = season
		}
		offset += end
	}
	if m := specialEpisode.FindStringSubmatchIndex(rangeText); parts.episode < 0 && m != nil {
		start = m[2]
		parts.season = 0
		parts.episode = parseNumber(value[m[4]:m[5]])
	}
	if m := seasonMarker.FindStringSubmatchIndex(value[:min(start, len(rangeText))]); m != nil {
		previous := parts.season
		if m[2] >= 0 {
			start = m[2]
			parts.season = parseNumber(value[m[4]:m[5]])
		} else if m[6] >= 0 {
			start = m[0]
			parts.season = parseNumber(value[m[6]:m[7]])
		} else {
			start = m[8]
			parts.season = parseNumber(value[m[10]:m[11]])
		}
		parts.multiple = parts.multiple || previous >= 0 && previous != parts.season
	}
	if issue, pos := parseIssue(rangeText); pos >= 0 {
		parts.issue = issue
		parts.multiple = parts.multiple || issue.Number < 0
		start = min(start, pos)
	}
	if start < len(value) {
		parts.title, _ = cleanTitle(value[:start], true, 0)
	}
	return parts
}

// Loose numbering is useful only inside an episode field. Never use it to
// classify a movie or to invent a season. Reject dates, ranges and audio tags.
func numberedEpisode(value string) episodeParts {
	p := splitEpisode(value)
	if p.multiple || p.partial || p.numbered() {
		return p
	}
	s := videoExtension.ReplaceAllString(normalizeWidth(value), "")
	if loc := releaseSuffix.FindStringIndex(s); loc != nil && loc[0] > 0 {
		s = s[:loc[0]]
	}
	s = strings.TrimSpace(stripEditions(s))
	if clashingNumbers.MatchString(s) {
		return p
	}
	if match := platformNumber.FindStringSubmatch(s); match != nil {
		p.episode = parseNumber(match[1])
		p.loose = true
		return p
	}
	loc := numericEpisode.FindStringSubmatchIndex(s)
	if loc == nil || p.season >= 0 && !seasonMarker.MatchString(s[:loc[0]]) {
		return p
	}
	p.loose = true
	if loc[2] >= 0 {
		p.episode = parseNumber(s[loc[2]:loc[3]])
	} else {
		p.episode = parseNumber(s[loc[4]:loc[5]])
	}
	if p.season < 0 {
		p.title, _ = cleanTitle(s[:loc[0]], true, 0)
	}
	return p
}
