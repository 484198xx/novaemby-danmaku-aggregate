package main

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Players send the media file name they see, which is rarely the bare title:
// "Show.Name.S01E03.2160p.WEB-DL.mkv", "[Group] 示例作品 - 第3集 [1080p].mkv".
// These patterns recover the title and the episode number so the search API can
// be used when an upstream cannot match the raw name.
var (
	seasonEpisodePattern = regexp.MustCompile(`(?i)(?:^|[^0-9a-z])s(\d{1,2})[ ._-]*e(\d{1,4})(?:[^0-9]|$)`)
	episodeWordPattern   = regexp.MustCompile(`(?i)(?:^|[^0-9a-z])(?:ep|episode)[ ._-]*(\d{1,4})(?:[^0-9]|$)`)
	episodeHanPattern    = regexp.MustCompile(`(?:^|[^0-9])第[ ]*(\d{1,4})[ ]*(?:集|话|話)`)
	bracketGroupPattern  = regexp.MustCompile(`[\[【][^\]】]*[\]】]`)
	yearSuffixPattern    = regexp.MustCompile(`(?i)[ ]*[\(（][ ]*(?:19|20)\d{2}[ ]*[\)）][ ]*$`)
	releaseTagPattern    = regexp.MustCompile(`(?i)\b(?:2160p|1080p|720p|480p|4k|uhd|web[-.]?dl|webrip|web|blu[-.]?ray|bdrip|remux|hdr10\+?|hdr|dv|dolby[.]?vision|x26[45]|h[.]?26[45]|hevc|avc|aac|ac3|eac3|dts(?:[-.]?hd)?|truehd|atmos|ddp?|flac|10bit|8bit|proper|repack)(?:\b|$)`)
	spaceRunPattern      = regexp.MustCompile(`\s{2,}`)
)

type episodeMarker struct {
	start   int
	season  int
	episode int
}

// findEpisodeMarker returns the leftmost season/episode marker in value.
func findEpisodeMarker(value string) (episodeMarker, bool) {
	var best episodeMarker
	found := false
	consider := func(indices []int, seasonIndex, episodeIndex int) {
		if indices == nil {
			return
		}
		episode, err := strconv.Atoi(value[indices[episodeIndex]:indices[episodeIndex+1]])
		if err != nil || episode <= 0 {
			return
		}
		season := 0
		if seasonIndex >= 0 {
			season, _ = strconv.Atoi(value[indices[seasonIndex]:indices[seasonIndex+1]])
		}
		if !found || indices[0] < best.start {
			best = episodeMarker{start: indices[0], season: season, episode: episode}
			found = true
		}
	}
	consider(seasonEpisodePattern.FindStringSubmatchIndex(value), 2, 4)
	consider(episodeWordPattern.FindStringSubmatchIndex(value), -1, 2)
	consider(episodeHanPattern.FindStringSubmatchIndex(value), -1, 2)
	return best, found
}

// parseEpisodeTitle splits a media file name into a searchable title and the
// episode number. It refuses names without an explicit episode marker so a movie
// title containing stray digits is never turned into a wrong episode.
func parseEpisodeTitle(fileName string) (string, int, bool) {
	marker, ok := findEpisodeMarker(fileName)
	if !ok || marker.start > len(fileName) {
		return "", 0, false
	}
	title := cleanEpisodeTitle(fileName[:marker.start])
	if title == "" {
		return "", 0, false
	}
	return title, marker.episode, true
}

// episodeNumber reports the episode number encoded in an episode title such as
// "第3集", "EP03" or "S01E03", and 0 when the text carries no usable number.
func episodeNumber(value string) int {
	marker, ok := findEpisodeMarker(value)
	if !ok {
		return 0
	}
	return marker.episode
}

func cleanEpisodeTitle(raw string) string {
	value := bracketGroupPattern.ReplaceAllString(raw, " ")
	value = strings.NewReplacer(".", " ", "_", " ", "·", " ", "\t", " ").Replace(value)
	value = strings.TrimSpace(value)
	value = yearSuffixPattern.ReplaceAllString(value, "")
	value = releaseTagPattern.ReplaceAllString(value, " ")
	value = spaceRunPattern.ReplaceAllString(value, " ")
	value = strings.Trim(value, " -–—[]()（）{}~·")
	if count := utf8.RuneCountInString(value); count == 0 || count > 120 {
		return ""
	}
	return value
}
