package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

const maxMatchNames = 3

// Only sanitized names and matching constraints belong in the plan. The same
// plan drives cache identity, shared requests and each individual source.
type matchPlan struct {
	Kind                  string
	Year, Season, Episode int
	Names                 []matchName
	Issue                 issueLabel `json:",omitzero"`
	// Only display normalized library lookups in the admin timeline.
	native bool
	// Only scopes source-specific hints. Never serialized or sent upstream.
	workID string
	// A normal episode hit never needs an extra host call for its series.
	lookupSeries itemLookup
	// Only native media requests can use the opt-in assistant. A follow-up
	// carries no assistant, so an AI suggestion cannot trigger a second one.
	assistant      *titleAssistant
	aiOriginal     []string
	verifyUntil    time.Time
	rejectedIssues rejectedIssues // assigned only on a private source plan
}

type matchName struct {
	FileName    string
	Title       string
	Via         string
	WithoutYear bool
	Search      bool
	SeriesID    string `json:",omitempty"` // lazy library lookup, never sent to a source
	dottedYear  bool
	catalog     bool // request the directory without an episode-number filter
}

func (m matchPlan) dottedMovie(title string) matchName {
	return matchName{Title: title, FileName: fmt.Sprintf("%s.%d.mkv", title, m.Year), Via: "点分年份", dottedYear: true}
}

func (m *matchPlan) add(name matchName) {
	if name.FileName == "" && !name.Search || len(m.Names) >= maxMatchNames {
		return
	}
	for _, previous := range m.Names {
		if previous.SeriesID == "" && previous.Search == name.Search && strings.EqualFold(previous.FileName, name.FileName) && (!name.Search || strings.EqualFold(previous.Title, name.Title)) {
			return
		}
	}
	m.Names = append(m.Names, name)
}

func (m *matchPlan) addSearch() {
	if len(m.Names) == 0 || m.Kind == "movie" && m.Year <= 0 || m.Kind == "episode" && (m.Season == 0 || m.Episode == 0) {
		return
	}
	if m.hasLocalIssue() {
		// An episode number can be a platform's list offset. Reserve a
		// regular attempt to look up the actual issue instead of that offset.
		if len(m.Names) == maxMatchNames {
			m.Names = m.Names[:maxMatchNames-1]
		}
		m.add(matchName{Title: m.Names[0].Title, Via: "按期号查目录", Search: true, catalog: true})
		return
	}
	m.add(matchName{Title: m.Names[0].Title, Via: "精确搜索", Search: true})
}

func (m matchPlan) hasLocalIssue() bool {
	return m.native && m.Kind == "episode" && m.Season > 0 && m.Episode > 0 && m.Issue.Number > 0
}

func (m *matchPlan) addTitle(title, via string) {
	if title == "" {
		return
	}
	fileName := title
	if m.Kind == "episode" {
		fileName += fmt.Sprintf(" S%02dE%02d", m.Season, m.Episode)
	} else if m.Year > 0 {
		fileName += fmt.Sprintf(" (%d)", m.Year)
	}
	m.add(matchName{FileName: fileName + ".mkv", Title: title, Via: via})
}

func (m *matchPlan) addBareTitle() {
	if m.Year > 0 && len(m.Names) > 0 {
		title := m.Names[0].Title
		m.add(matchName{FileName: title + ".mkv", Title: title, Via: "不带年份的片名", WithoutYear: true})
	}
}

func (m *matchPlan) addSimplified() {
	if len(m.Names) == 1 {
		m.addTitle(simplifiedTitle(m.Names[0].Title), "简体片名")
	}
}

type itemLookup func(context.Context, string) (*sdk.Item, error)

func mediaMatchPlan(ctx context.Context, item *sdk.Item, hint playbackHint, lookup itemLookup) (matchPlan, string) {
	kind := strings.ToLower(strings.TrimSpace(item.Type))
	file := mediaBase(item.Path, false)
	if hint.kind != "" && hint.kind != kind {
		hint = playbackHint{}
	}
	if kind == "video" {
		// Generic videos are not necessarily movies. Require a release year
		// or an explicit episode marker instead of treating extras as films.
		if item.EpisodeNumber != nil || item.SeriesID != "" || item.SeriesName != "" ||
			splitEpisode(file).numbered() || splitEpisode(mediaLabel(item.Name)).numbered() {
			kind = "episode"
		} else {
			kind = "movie"
		}
	}
	switch kind {
	case "movie":
		return movieMatchPlan(item, file, hint)
	case "episode":
		return episodeMatchPlan(ctx, item, file, hint, lookup)
	default:
		return matchPlan{}, "该媒体类型不支持自动匹配，请选择电影或单集播放"
	}
}

func movieMatchPlan(item *sdk.Item, file string, hint playbackHint) (matchPlan, string) {
	year := item.Year
	if year <= 0 && item.PremiereDate != 0 {
		year = time.Unix(item.PremiereDate, 0).UTC().Year()
	}
	if year < 1880 || year > 2100 {
		year = 0
	}
	names := libraryTitles(item.Name, year)
	originals := libraryTitles(item.OriginalTitle, year)
	playback, playbackYear := cleanTitle(hint.name, false, year)
	fileTitle, fileYear := cleanTitle(file, true, year)
	if episode := splitEpisode(file); episode.numbered() || episode.multiple {
		fileTitle, fileYear = "", 0
	}
	if len(names) > 0 || len(originals) > 0 {
		// The playback event frequently contains a generic or shortened label.
		playback, playbackYear = "", 0
	}
	if year == 0 {
		for _, variants := range [][]titleVariant{names, originals, {{year: playbackYear}, {year: fileYear}}} {
			for _, candidate := range variants {
				if year == 0 && candidate.year > 0 {
					year = candidate.year
				}
			}
		}
	}
	if year == 0 && strings.EqualFold(item.Type, "video") {
		return matchPlan{}, "普通视频缺少年份或明确的季集号，无法确认对应作品"
	}
	m := matchPlan{Kind: "movie", Year: year, workID: item.ID, native: true}
	addVariants := func(variants []titleVariant, via string) {
		for _, v := range variants {
			if v.year == 0 || v.year == year {
				m.addTitle(v.title, via)
			}
		}
	}
	if len(names) > 0 {
		addVariants(names[:1], "媒体库片名")
		names = names[1:]
	}
	addVariants(originals, "原片名")
	addVariants(names, "媒体库别名")
	m.addTitle(playback, "开播片名")
	// A path-only alias must have a matching release year if we already
	// have a real library title. This excludes arbitrary storage labels.
	if (len(m.Names) == 0 && fileYear == 0) || (fileYear > 0 && fileYear == year) {
		m.addTitle(fileTitle, "文件名")
	}
	if len(m.Names) == 0 {
		return m, "缺少可识别的电影片名、原片名或文件名"
	}
	m.addSimplified()
	// When a translated name is available, spend the remaining request on
	// structured results rather than sending a third filename without a year.
	if len(m.Names) == 1 {
		m.addBareTitle()
	}
	m.addSearch()
	return m, ""
}

func indexValue(value *int) int {
	if value != nil && *value >= 0 {
		return *value
	}
	return -1
}

func (m matchPlan) compatible(parts episodeParts) bool {
	return (parts.season < 0 || m.Season < 0 || parts.season == m.Season) &&
		(parts.episode < 0 || m.Episode < 0 || parts.episode == m.Episode)
}

func episodeMatchPlan(ctx context.Context, item *sdk.Item, file string, hint playbackHint, lookup itemLookup) (matchPlan, string) {
	m := matchPlan{Kind: "episode", Season: indexValue(item.SeasonNumber), Episode: indexValue(item.EpisodeNumber), workID: item.SeriesID, native: true}
	names := libraryTitles(item.SeriesName, 0)
	series := ""
	if len(names) > 0 {
		series = names[0].title
	}
	labels := []string{file, mediaLabel(item.Name), mediaLabel(hint.name)}
	parts := make([]episodeParts, len(labels))
	for i, label := range labels {
		part := numberedEpisode(label)
		if part.partial || extraLabel.MatchString(label) || (m.Season > 0 && specialLabel.MatchString(label)) {
			if i == 0 {
				return m, "文件标记为非完整单集、预告或特别篇，无法确认对应正片"
			}
			parts[i] = episodeParts{season: -1, episode: -1}
			continue
		}
		// A bare number is weaker evidence than an explicit episode label.
		// A numbered file from a different show must not fill the gap.
		if part.loose && !numberBelongsToSeries(part, label, names, i == 0) {
			part.episode = -1
		}
		parts[i] = part
	}
	if item.EpisodeNumberEnd != nil && *item.EpisodeNumberEnd > m.Episode || parts[0].multiple {
		return m, "该文件包含多集，无法确定弹幕对应的单集"
	}
	// Preserve a separate issue label even with a complete SxxEyy. An
	// episode's original title is evidence here, never a series alias.
	for i, part := range parts {
		if part.issue.Number != 0 && !part.multiple && m.compatible(part) &&
			(i != 0 || numberBelongsToSeries(part, file, names, true)) {
			m.Issue = m.Issue.merge(part.issue)
		}
	}
	if strings.Contains(item.OriginalTitle, "期") {
		label := mediaLabel(item.OriginalTitle)
		part := splitEpisode(label)
		if !part.multiple && !part.partial && !extraLabel.MatchString(label) && !issueExtra.MatchString(label) && m.compatible(part) {
			m.Issue = m.Issue.merge(part.issue)
		}
	}
	for _, loose := range []bool{false, true} {
		for _, part := range parts {
			if part.loose != loose || part.multiple || !m.compatible(part) {
				continue
			}
			if m.Season < 0 {
				m.Season = part.season
			}
			if m.Episode < 0 {
				m.Episode = part.episode
			}
		}
	}
	if m.Season < 0 && series != "" {
		m.Season = splitEpisode(series).season
	}
	// Retain the old fallback for an unsplit 第N期 when the library has
	// no episode number. Never turn 第N期(下) into an assumed episode N.
	if m.Episode < 0 && m.Issue.Number > 0 && m.Issue.Part == "" {
		m.Episode = m.Issue.Number
	}
	if m.Episode < 0 {
		return m, "缺少集号，媒体库和文件名都没有明确的集号"
	}

	// Only follow library-provided parent IDs, inside the original metadata
	// deadline. A complete episode needs no extra host calls.
	parent := func(id, kind string) *sdk.Item {
		if lookup == nil || id == "0" || id == item.ID || !itemIDPattern.MatchString(id) || ctx.Err() != nil {
			return nil
		}
		value, err := lookup(ctx, id)
		if err != nil || value == nil || !strings.EqualFold(value.Type, kind) || value.ID != "" && value.ID != id {
			return nil
		}
		return value
	}
	// Both IDs come from the episode. These independent lookups share the
	// metadata deadline and need not wait for one another.
	var seasonResult chan *sdk.Item
	if m.Season < 0 {
		seasonResult = make(chan *sdk.Item, 1)
		go func() { seasonResult <- parent(item.SeasonID, "season") }()
	}
	var original string
	via := "媒体库剧名"
	if series == "" {
		if show := parent(item.SeriesID, "series"); show != nil {
			names = libraryTitles(show.Name, 0)
			if len(names) > 0 {
				series = names[0].title
			}
			original = show.OriginalTitle
			via = "所属剧集"
		}
	}
	if seasonResult != nil {
		if season := <-seasonResult; season != nil &&
			(season.SeriesID == "" || item.SeriesID == "" || season.SeriesID == item.SeriesID) {
			m.Season = indexValue(season.SeasonNumber)
			if m.Season < 0 {
				m.Season = seriesParts(mediaLabel(season.Name), false).season
			}
		}
		if m.Season < 0 {
			m.Season = splitEpisode(series).season
		}
	}
	if m.Season < 0 {
		return m, "缺少季号，未自动假定为第一季"
	}
	m.addTitle(m.seriesTitle(series), via)
	for _, v := range libraryTitles(original, 0) {
		m.addTitle(m.seriesTitle(v.title), "剧集原名")
	}
	for i, v := range names {
		if i > 0 {
			m.addTitle(m.seriesTitle(v.title), "媒体库别名")
		}
	}
	for i, part := range parts {
		if part.multiple || !part.numbered() || !m.compatible(part) {
			continue
		}
		if len(m.Names) == 0 || i == 0 && part.season >= 0 {
			m.addTitle(part.title, []string{"文件名", "分集名称", "开播片名"}[i])
		}
	}
	if len(m.Names) == 0 {
		return m, "缺少剧名，所属剧集和文件名也未提供可用剧名"
	}
	m.addSimplified()
	// OriginalTitle on an episode is the episode title, not the show's.
	// Only try the parent for an alternate if we have no filename alias.
	if len(m.Names) == 1 && series != "" && via == "媒体库剧名" && lookup != nil &&
		item.SeriesID != "0" && item.SeriesID != item.ID && itemIDPattern.MatchString(item.SeriesID) {
		m.lookupSeries = lookup
		m.Names = append(m.Names, matchName{Via: "剧集原名", SeriesID: item.SeriesID})
	}
	m.addSearch()
	return m, ""
}

func numberBelongsToSeries(part episodeParts, label string, series []titleVariant, file bool) bool {
	if len(series) == 0 {
		return file || part.title == ""
	}
	key := titleKey(part.title)
	for _, v := range series {
		if titleKey(label) == titleKey(v.title) {
			return false
		}
		if key == "" || key == titleKey(v.title) {
			return true
		}
	}
	return false
}

// Resolve a candidate privately for this source. All sources share the host
// read, but each must keep its own priority order and remaining match budget.
func (m matchPlan) seriesAlias(ctx context.Context, name matchName) (matchName, bool) {
	if m.lookupSeries == nil {
		return name, false
	}
	ctx, cancel := context.WithTimeout(ctx, min(itemReadTimeout, remainingAggregateBudget(ctx)/4))
	defer cancel()
	show, err := m.lookupSeries(ctx, name.SeriesID)
	if err != nil || show == nil || !strings.EqualFold(show.Type, "Series") || show.ID != "" && show.ID != name.SeriesID {
		return name, false
	}
	variants := libraryTitles(show.OriginalTitle, 0)
	if labels := libraryTitles(show.Name, 0); len(labels) > 1 {
		variants = append(variants, labels[1:]...)
	}
	for _, variant := range variants {
		title := m.seriesTitle(variant.title)
		if title == "" || m.knownTitle(name, titleKey(title)) {
			continue
		}
		name.Title = title
		name.FileName = fmt.Sprintf("%s S%02dE%02d.mkv", title, m.Season, m.Episode)
		return name, true
	}
	return name, false
}

func (m matchPlan) seriesTitle(value string) string {
	title, _ := cleanTitle(value, false, 0)
	if title == "" {
		return ""
	}
	if marker := splitEpisode(title); marker.season >= 0 {
		if marker.season != m.Season {
			return ""
		}
		return marker.title
	}
	return title
}

func singleMatch(fileName string) matchPlan {
	return matchPlan{Names: []matchName{{FileName: fileName, Via: "播放器文件名"}}}
}

// Only prefer a normalized player name with explicit season/episode or year
// evidence plus release noise. Respect danmu_api's @platform selection.
func playerMatchPlan(base string) matchPlan {
	m := singleMatch(base)
	if strings.Contains(base, "@") {
		return m
	}
	if part := splitEpisode(base); part.numbered() || part.season >= 0 || part.multiple {
		if part.episode < 0 && part.issue.Part == "" && part.issue.Number > 0 {
			part.episode = part.issue.Number
		}
		if !part.multiple && part.season >= 0 && part.episode >= 0 && part.title != "" {
			m.Kind, m.Season, m.Episode = "episode", part.season, part.episode
			m.Issue = part.issue
			m.Names[0].Title = part.title
			m.addTitle(part.title, "整理后的文件名")
			m.preferCleanName(base)
		}
		return m
	}
	title, year := cleanTitle(base, true, 0)
	if title != "" && (year > 0 || releaseSuffix.MatchString(base)) {
		m.Year = year
		if year > 0 {
			m.Kind = "movie"
		}
		m.Names[0].Title = title
		m.addTitle(title, "整理后的文件名")
		m.preferCleanName(base)
		m.addBareTitle()
	}
	return m
}

func (m *matchPlan) preferCleanName(raw string) {
	if m.Kind != "" && len(m.Names) == 2 && releaseSuffix.MatchString(raw) {
		m.Names[0], m.Names[1] = m.Names[1], m.Names[0]
	}
}
