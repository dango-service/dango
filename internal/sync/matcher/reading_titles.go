package matcher

import (
	"strings"
	"unicode/utf8"
)

// ReadingTitleQueries generates retrieval queries, never identity evidence.
// All supplied titles take priority over generated fragments. The fixed budget
// bounds catalog requests even when a community entry has many aliases.
func ReadingTitleQueries(titles []string) []string {
	const budget = 12
	queries := make([]string, 0, budget)
	seen := make(map[string]bool, budget)
	add := func(title string) {
		title = strings.Join(strings.Fields(strings.TrimSpace(title)), " ")
		key := strings.ToLower(title)
		if title != "" && !seen[key] && len(queries) < budget {
			seen[key] = true
			queries = append(queries, title)
		}
	}
	for _, title := range titles {
		add(title)
	}
	originals := append([]string(nil), queries...)
	for _, title := range originals {
		core := readingMainTitle(title)
		if core != title && utf8.RuneCountInString(core) >= 8 {
			add(core)
		}
		words := strings.Fields(core)
		if utf8.RuneCountInString(core) > 40 && len(words) >= 6 {
			for _, length := range []int{6, 3} {
				prefix := strings.TrimRight(strings.Join(words[:length], " "), ",;:~～〜- ")
				if utf8.RuneCountInString(prefix) >= 8 {
					add(prefix)
				}
			}
		}
	}
	return queries
}

func readingMainTitle(title string) string {
	title = strings.TrimSpace(title)
	for index, char := range title {
		if strings.ContainsRune(":：~～〜", char) {
			main := strings.TrimSpace(title[:index])
			if utf8.RuneCountInString(main) >= 8 {
				return main
			}
		}
	}
	return title
}

// ReadingTitleSimilarity also recognizes a supplied complete main title when
// the catalog adds a subtitle. It does not promote arbitrary short prefixes or
// discard a supplied subtitle: those must pass the ordinary full-title score.
// Callers must still enforce their threshold and competing-candidate margin.
func ReadingTitleSimilarity(query, candidate string) float64 {
	score := Similarity(query, candidate)
	query, candidate = strings.TrimSpace(query), strings.TrimSpace(candidate)
	main := readingMainTitle(candidate)
	if readingMainTitle(query) != query || main == candidate {
		return score
	}
	if utf8.RuneCountInString(query) < 12 || len(strings.Fields(query)) < 3 {
		return score
	}
	// Main-title evidence is deliberately weaker than an exact full-title match.
	return max(score, 0.96*Similarity(query, main))
}
