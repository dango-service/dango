package api

import (
	"slices"
	"strings"
)

type LibrarySourceWarning struct {
	Kind      string   `json:"kind"`
	Libraries []string `json:"libraries"`
	Trackers  []string `json:"trackers"`
}

// These are overlap risks, not proof of duplicate content. Do not collapse
// libraries or histories based on display names or approximate timestamps.
func librarySourceWarnings(libraries []RoutedLibrary) []LibrarySourceWarning {
	var warnings []LibrarySourceWarning
	for i, a := range libraries {
		for _, b := range libraries[i+1:] {
			if a.Server == b.Server && a.ConnectionID == b.ConnectionID {
				continue
			}
			if len(a.Trackers) == 0 || len(b.Trackers) == 0 {
				continue
			}
			var common []string
			for _, tracker := range a.Trackers {
				if slices.Contains(b.Trackers, tracker) {
					common = append(common, tracker)
				}
			}
			if len(common) == 0 {
				continue
			}
			kind := "possible_overlap"
			if strings.EqualFold(strings.TrimSpace(a.Name), strings.TrimSpace(b.Name)) {
				kind = "same_name"
			} else if a.IsAnime != b.IsAnime {
				continue
			} else if strings.Contains(a.Type, "movie") != strings.Contains(b.Type, "movie") && a.Type != "mixed" && b.Type != "mixed" {
				continue
			}
			warnings = append(warnings, LibrarySourceWarning{Kind: kind, Libraries: []string{a.Server + ": " + a.Name, b.Server + ": " + b.Name}, Trackers: common})
		}
	}
	return warnings
}
