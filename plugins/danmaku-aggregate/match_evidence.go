package main

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var (
	// Strip platform decorations, but keep bracketed years, subtitles and
	// season markers. A trailing bracket by itself isn't necessarily a tag.
	platformSuffix = regexp.MustCompile(`(?i)\s*(?:【[^】]+】|\[[^]]+\])\s*from\s+.+$|\s*[\[【](?:电视[剧劇]|TV(?:动画|劇集)?|电影|電影|剧场版|动画|动漫|综艺|番剧|纪录片|movie|tvseries)[\]】]\s*$`)
	platformPrefix = regexp.MustCompile(`(?i)^\s*[\[【](?:qq|腾讯(?:视频)?|优酷|爱奇艺|哔哩哔哩|bilibili|b站|芒果TV|youku|qiyi|iqiyi|mgtv|imgo)[\]】]\s*`)
	datePrefix     = regexp.MustCompile(`^((?:18|19|20)\d{2})(?:[-/]|$)`)
	episodeOrdinal = regexp.MustCompile(`(?i)^(?:e(?:p|pisode)?[ ._-]*)?([0-9]{1,5})(?:\.0+)?$|^第?\s*(` + hanNumber + `)\s*[集话話回期]$`)
	seasonOrdinal  = regexp.MustCompile(`(?i)^(?:s(?:eason)?[ ._-]*)?([0-9]{1,3})(?:\.0+)?$|^第?\s*(` + hanNumber + `)\s*季$`)
	extraLabel     = regexp.MustCompile(`(?i)预告|預告|先导片|先導片|花絮|抢先看|精彩片段|幕后特辑|幕后制作|下集看点|正片片段|(?:^|[^a-z])(?:teaser|trailer|behind the scenes|preview|featurette|pv)(?:$|[^a-z])`)
	specialLabel   = regexp.MustCompile(`(?i)番外|特别篇|特別篇|特別編|(?:^|[^a-z])(?:sp|specials?|ova|oad)(?:$|[^a-z])`)
	partEnding     = regexp.MustCompile(`(?i)(?:^|[ ._\-]+)part[ ._\-]*(\d{1,2})$|([Ⅰ-Ⅻⅰ-ⅻ])$`)
	specialEnding  = regexp.MustCompile(`(?i)(?:[ ._\-]*(?:番外篇?|特别篇|特別篇|特別編)|(?:^|[ ._\-]+)(?:sp|specials?|ova|oad))$`)
	sequelNumber   = regexp.MustCompile(`^(?:[0-9]{1,3}|[Ⅰ-Ⅻⅰ-ⅻ])$`)
)

func titleKey(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, simplifiedTitle(normalizeWidth(value)))
}

// Use the additional season conventions of danmu_api for series only.
// Don't reinterpret a numeral belonging to an exact library title.
func seriesParts(label string, literal bool) episodeParts {
	p := splitEpisode(label)
	if literal || p.season >= 0 || p.numbered() {
		return p
	}
	if loc := specialEnding.FindStringIndex(label); loc != nil {
		p.season = 0
		p.title = strings.TrimSpace(label[:loc[0]])
	} else if loc := partEnding.FindStringSubmatchIndex(label); loc != nil {
		if loc[2] >= 0 {
			p.season = parseNumber(label[loc[2]:loc[3]])
		} else {
			numeral := []rune(strings.ToUpper(label[loc[4]:loc[5]]))[0]
			p.season = int(numeral-'Ⅰ') + 1
		}
		p.title = strings.TrimSpace(label[:loc[0]])
	}
	return p
}

// A generic alias must not overrule an explicit sequel on the main title.
func (m matchPlan) sequelConflict(name matchName, key string) bool {
	conflicts := func(s string) bool {
		k := titleKey(s)
		if k == "" || key == "" {
			return false
		}
		if suffix, ok := strings.CutPrefix(k, key); ok {
			return sequelNumber.MatchString(suffix)
		}
		suffix, ok := strings.CutPrefix(key, k)
		return ok && sequelNumber.MatchString(suffix)
	}
	if conflicts(name.Title) {
		return true
	}
	for _, alias := range m.Names {
		if conflicts(alias.Title) {
			return true
		}
	}
	for _, original := range m.aiOriginal {
		if conflicts(original) {
			return true
		}
	}
	return false
}

func workType(ep sourceEpisode) (movie, series bool) {
	kind := strings.ToLower(strings.TrimSpace(ep.Type))
	desc := simplifiedTitle(ep.TypeDescription)
	movie = kind == "movie" || kind == "film" || kind == "电影" || kind == "電影" || strings.Contains(desc, "电影") || strings.Contains(desc, "剧场版")
	series = !movie && (kind == "tvseries" || kind == "tv" || kind == "series" || kind == "tvshow" ||
		kind == "variety" || kind == "综艺" || kind == "綜藝" || kind == "真人秀" || kind == "电视剧" || kind == "電視劇" ||
		strings.Contains(desc, "电视剧") || strings.Contains(desc, "TV动画") || strings.Contains(desc, "综艺") || strings.Contains(desc, "真人秀"))
	return
}

func parseOrdinal(s string, format *regexp.Regexp) int {
	s = strings.TrimSpace(normalizeWidth(s))
	if s == "" {
		return -1
	}
	if match := format.FindStringSubmatch(s); match != nil {
		return parseNumber(match[1] + match[2])
	}
	// In particular, never round 3.5 or a split episode such as 03A to 3.
	return -2
}

// Compare dates with the requested movie, not the episode's first-air year.
// A platform's air date is only a fallback when it provides no release year.
func (m matchPlan) checkMovie(ep sourceEpisode, titleYear int, strict bool) (int, string) {
	year := titleYear
	if info := datePrefix.FindStringSubmatch(strings.TrimSpace(ep.Year)); info != nil {
		n, _ := strconv.Atoi(info[1])
		if year != 0 && year != n {
			return 0, "返回的年份互相冲突"
		}
		year = n
	}
	if year == 0 {
		if date := datePrefix.FindStringSubmatch(firstText(ep.StartDate, ep.AirDate)); date != nil {
			year, _ = strconv.Atoi(date[1])
		}
	}
	if year > 0 && m.Year > 0 {
		if year != m.Year {
			return 0, "上映年份不符"
		}
		return 1, ""
	}
	if strict {
		return 0, "缺少年份，无法排除同名电影"
	}
	return 0, ""
}

// Season IDs are joined to their names at decode time. Check *all* explicit
// ordinals before using any indirect evidence or accepting an upstream hit.
func (m matchPlan) checkEpisode(name matchName, ep *checkedMatch, show episodeParts, series bool) (int, string) {
	detail := numberedEpisode(ep.Title)
	if show.partial || detail.partial {
		return 0, "返回的是非完整单集"
	}
	if show.multiple || detail.multiple {
		return 0, "返回的内容包含多集或冲突的季号"
	}
	for _, part := range []episodeParts{show, detail} {
		if !m.compatible(part) {
			return 0, m.numberConflict(part.season, part.episode)
		}
	}
	hasSeason := show.season >= 0 || detail.season >= 0
	hasEpisode := detail.episode >= 0 || show.episode >= 0
	for _, n := range []int{parseOrdinal(ep.SeasonNumber, seasonOrdinal), parseOrdinal(ep.SeriesSeason, seasonOrdinal), seriesParts(ep.SeasonName, false).season} {
		if n == -1 {
			continue
		}
		if n < 0 {
			return 0, "来源的季号格式无法识别"
		}
		if n != m.Season {
			return 0, m.numberConflict(n, -1)
		}
		hasSeason = true
	}
	issue := detail.issue.merge(show.issue)
	field := strings.TrimSpace(normalizeWidth(ep.Number))
	if tag, pos := parseIssue(field); pos == 0 && issueMarker.FindString(field) == field {
		issue = issue.merge(tag)
	} else if n := parseOrdinal(field, episodeOrdinal); n != -1 {
		if n < 0 {
			return 0, "来源的集号格式无法识别或不是完整单集"
		}
		if n != m.Episode {
			return 0, m.numberConflict(-1, n)
		}
		hasEpisode = true
	}
	if m.hasLocalIssue() && issue.Number == 0 && len(m.aiOriginal) == 0 &&
		(!hasEpisode || m.Issue.Part != "" || m.Issue.Number != m.Episode) {
		return 0, "来源没有标明" + m.Issue.String() + "，无法核实对应分集"
	}
	if issue.Number != 0 {
		if issue.Number < 0 || m.Issue.Number < 0 {
			return 0, "分集资料里存在互相冲突的期号或分段"
		}
		if issueExtra.MatchString(ep.Title) || issueExtra.MatchString(ep.AnimeTitle) {
			return 0, "返回的是加更或其他非正片内容"
		}
		if m.Issue.merge(issue).Number < 0 || m.hasLocalIssue() && m.Issue.Part != issue.Part ||
			(m.Issue.Part != "" && issue.Part == "" && !hasEpisode) {
			return 0, "需要 " + m.requestedLabel() + "，来源标为 " + issue.String()
		}
		ep.issue = issue
		// A split issue or a differently numbered installment needs actual
		// evidence of the mapping. A suggested ID is never such evidence.
		needsMapping := issue.Part != "" || issue.Number != m.Episode
		if needsMapping && !hasSeason && !(m.Season == 1 && series && ep.SeasonID == "") {
			return 0, "来源标为 " + issue.String() + "，无法确认所属季"
		}
		switch {
		case hasEpisode:
			ep.basis = "来源集号与媒体库一致，" + episodeLabel(m.Season, m.Episode) + " 对应" + issue.String()
		case ep.Suggested && needsMapping:
			return 0, "候选只标明" + issue.String() + "，没有明确集号"
		case m.Issue == issue:
			ep.basis = "媒体库与来源均标为" + issue.String()
			hasEpisode = true
		case !needsMapping && m.Issue.Part == "":
			ep.basis = "集号与来源的" + issue.String() + "一致"
			hasEpisode = true
		default:
			ep.needsOrder = true
		}
	}
	if m.Season == 0 && !hasSeason && !specialLabel.MatchString(ep.Title) && (ep.AnimeTitle != "" || ep.Title != "") {
		return 0, "无法确认返回内容是特别篇"
	}
	if ep.Suggested && (!hasSeason || !hasEpisode || !series) {
		return 0, "候选缺少明确的剧集类型或季集号"
	}
	if name.Search {
		if !hasEpisode && !ep.needsOrder {
			return 0, "搜索结果未标明集号"
		}
		// danmu_api commonly omits "第一季" from the base series. Only
		// accept an exact, unique show with an explicit episode number.
		if !hasSeason && !(m.Season == 1 && series && ep.SeasonID == "") {
			return 0, "搜索结果未标明季号"
		}
	}
	score := 0
	if hasSeason {
		score++
	}
	if hasEpisode {
		score++
	}
	return score, ""
}

func (m matchPlan) knownTitle(name matchName, key string) bool {
	if key == "" {
		return false
	}
	if key == titleKey(name.Title) {
		return true
	}
	for _, alias := range m.Names {
		if key == titleKey(alias.Title) {
			return true
		}
	}
	// A query by a translated alias can resolve directly to the original
	// library title. This is stronger evidence than an echoed translation.
	for _, original := range m.aiOriginal {
		if key == titleKey(original) {
			return true
		}
	}
	return false
}

// Only fixed phrases are included in a shared diagnostic, never the
// provider's raw fields. A positive upstream ID alone cannot verify a title.
func (m matchPlan) matchBasis(name matchName, ep sourceEpisode, score int) string {
	switch {
	case m.Kind == "":
		return ""
	case score < 4 && ep.AnimeTitle != "":
		return "来源返回了不同语言的片名，译名未核实"
	case score < 4:
		return "来源未提供作品名，按来源的匹配结果选取"
	case m.Kind == "movie" && score == 5:
		return "片名和年份一致"
	case m.Kind == "movie":
		return "片名一致，年份未核实"
	case score == 6:
		return "剧名、季号和集号一致"
	case name.Search && m.Season == 1:
		return "剧名和集号一致，来源未标首季"
	default:
		return "剧名一致，来源未提供完整季集号"
	}
}

// A source may translate an English title to Chinese or vice versa. Allow
// this only for one direct positive result when the library has no title
// using the returned script. A shared character is never positive evidence.
func (m matchPlan) possibleTranslation(name matchName, key string) bool {
	script := func(s string) int {
		var set int
		for _, r := range s {
			switch {
			case unicode.Is(unicode.Latin, r):
				set |= 1
			case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana):
				set |= 2
			case unicode.Is(unicode.Hangul, r):
				set |= 4
			}
		}
		return set
	}
	got := script(key)
	if got == 0 || script(name.Title) == 0 || script(name.Title)&got != 0 {
		return false
	}
	for _, alt := range m.Names {
		if script(alt.Title)&got != 0 {
			return false
		}
	}
	return true
}
