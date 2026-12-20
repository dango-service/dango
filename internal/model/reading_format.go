package model

import (
	"strconv"
	"strings"
)

func IsConcreteMediaType(value string) bool {
	switch value {
	case "anime", "show", "movie", "manga", "manhwa", "manhua", "novel", "oneshot":
		return true
	}
	return false
}

func ReadingFormatClass(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.NewReplacer("-", "_", " ", "_").Replace(value)
	switch value {
	case "novel", "light_novel", "lightnovel", "web_novel", "webnovel":
		return "novel"
	case "manga", "manhwa", "manhua", "oneshot", "one_shot", "comic", "comics", "graphic_novel":
		return "comic"
	}
	return ""
}

func ReadingFormatsCompatible(source, candidate string) bool {
	want, actual := ReadingFormatClass(source), ReadingFormatClass(candidate)
	if want == "novel" {
		return actual == "novel"
	}
	return want == "" || strings.TrimSpace(candidate) == "" || want == actual
}

// ReadingPair holds the two asserted IDs until the catalog confirms their relationship.
func ReadingPair(source string) (int, int, bool) {
	value, ok := strings.CutPrefix(source, "reading-pair:")
	if !ok {
		return 0, 0, false
	}
	a, m, ok := strings.Cut(value, ":")
	if !ok {
		return 0, 0, false
	}
	ani, e1 := strconv.Atoi(a)
	mal, e2 := strconv.Atoi(m)
	return ani, mal, e1 == nil && e2 == nil && ani > 0 && mal > 0
}

func ReadingWorkKey(key string) string {
	parts := strings.SplitN(key, ":", 5)
	if len(parts) < 4 || parts[0] != "reading-v2" || len(parts[2]) != 64 {
		return ""
	}
	for _, c := range parts[2] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return ""
		}
	}
	return parts[2]
}
