package matcher

import (
	"math"
	"regexp"
	"strings"
	"unicode"
)

var (
	nonAlphanumericRegex = regexp.MustCompile(`[^a-z0-9\s]`)
	multiSpaceRegex      = regexp.MustCompile(`\s+`)
	suffixRegex          = regexp.MustCompile(`(?i)\b((the\s+)?final\s*season|season\s*\d+|\d+(nd|rd|th|st)\s*season|part\s*\d+|tv|movie|special|ova|ona|dub|sub)\b`)
	sequenceLabelRegex   = regexp.MustCompile(`(?i)\b(?:season|part)\s*(1[0-9]|[1-9]|ii|iii|iv|v|vi|vii|viii|ix|x)\b`)
	romanSuffixRegex     = regexp.MustCompile(`(?i)\s+(iii|ii|iv|viii|vii|vi|ix|x|v)$`)

	latinTitleReplacer = strings.NewReplacer(
		"ā", "a", "ă", "a", "ą", "a", "á", "a", "à", "a", "â", "a", "ä", "a", "ã", "a", "å", "a",
		"ē", "e", "ĕ", "e", "ę", "e", "é", "e", "è", "e", "ê", "e", "ë", "e",
		"ī", "i", "ĭ", "i", "į", "i", "í", "i", "ì", "i", "î", "i", "ï", "i",
		"ō", "o", "ŏ", "o", "ő", "o", "ó", "o", "ò", "o", "ô", "o", "ö", "o", "õ", "o", "ø", "o",
		"ū", "u", "ŭ", "u", "ų", "u", "ű", "u", "ú", "u", "ù", "u", "û", "u", "ü", "u",
		"ý", "y", "ÿ", "y",
		"ć", "c", "č", "c", "ç", "c",
		"ď", "d", "đ", "d", "ð", "d",
		"ń", "n", "ň", "n", "ñ", "n",
		"ř", "r",
		"ś", "s", "ş", "s", "š", "s",
		"ť", "t", "ţ", "t", "ț", "t",
		"ź", "z", "ž", "z", "ż", "z",
		"ĝ", "g", "ğ", "g", "ģ", "g",
		"ł", "l",
		"æ", "ae", "œ", "oe", "ß", "ss", "þ", "th",
	)
)

// NormalizeTitle strips punctuation, brackets, release tags, and collapses spaces.
func NormalizeTitle(title string) string {
	s := strings.ToLower(strings.TrimSpace(title))
	if s == "" {
		return ""
	}

	// Remove common bracketed annotations like [1080p], (TV), (2024)
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch r {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	cleaned := b.String()
	if cleaned == "" {
		cleaned = s
	}
	cleaned = latinTitleReplacer.Replace(cleaned)
	cleaned = sequenceLabelRegex.ReplaceAllStringFunc(cleaned, func(label string) string {
		fields := strings.Fields(label)
		if len(fields) < 2 {
			return label
		}
		return fields[0] + " " + romanOrNumber(fields[len(fields)-1])
	})
	cleaned = romanSuffixRegex.ReplaceAllStringFunc(cleaned, func(label string) string {
		fields := strings.Fields(label)
		return " " + romanOrNumber(fields[len(fields)-1])
	})

	// Remove known anime metadata suffixes
	cleaned = suffixRegex.ReplaceAllString(cleaned, " ")

	// Replace non-alphanumeric characters with space
	cleaned = nonAlphanumericRegex.ReplaceAllString(cleaned, " ")

	// Collapse multiple spaces
	cleaned = multiSpaceRegex.ReplaceAllString(cleaned, " ")
	cleaned = strings.TrimSpace(cleaned)

	// Strip leading English articles
	if strings.HasPrefix(cleaned, "the ") {
		cleaned = strings.TrimPrefix(cleaned, "the ")
	}

	return strings.TrimSpace(cleaned)
}

func romanOrNumber(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "i":
		return "1"
	case "ii":
		return "2"
	case "iii":
		return "3"
	case "iv":
		return "4"
	case "v":
		return "5"
	case "vi":
		return "6"
	case "vii":
		return "7"
	case "viii":
		return "8"
	case "ix":
		return "9"
	case "x":
		return "10"
	default:
		return value
	}
}

// LevenshteinDistance computes edit distance between two runes slices.
func LevenshteinDistance(s1, s2 string) int {
	r1, r2 := []rune(s1), []rune(s2)
	l1, l2 := len(r1), len(r2)
	if l1 == 0 {
		return l2
	}
	if l2 == 0 {
		return l1
	}

	row := make([]int, l2+1)
	for j := 0; j <= l2; j++ {
		row[j] = j
	}

	for i := 1; i <= l1; i++ {
		prev := row[0]
		row[0] = i
		for j := 1; j <= l2; j++ {
			tmp := row[j]
			cost := 1
			if r1[i-1] == r2[j-1] {
				cost = 0
			}
			row[j] = min(row[j]+1, min(row[j-1]+1, prev+cost))
			prev = tmp
		}
	}

	return row[l2]
}

// TokenJaccardSimilarity computes word overlap coefficient.
func TokenJaccardSimilarity(s1, s2 string) float64 {
	tokens1 := strings.Fields(s1)
	tokens2 := strings.Fields(s2)
	if len(tokens1) == 0 && len(tokens2) == 0 {
		return 1.0
	}
	if len(tokens1) == 0 || len(tokens2) == 0 {
		return 0.0
	}

	set1 := make(map[string]struct{}, len(tokens1))
	for _, t := range tokens1 {
		set1[t] = struct{}{}
	}

	set2 := make(map[string]struct{}, len(tokens2))
	for _, t := range tokens2 {
		set2[t] = struct{}{}
	}

	intersection := 0
	for t := range set1 {
		if _, exists := set2[t]; exists {
			intersection++
		}
	}

	union := len(set1) + len(set2) - intersection
	if union == 0 {
		return 0.0
	}
	return float64(intersection) / float64(union)
}

// Similarity returns a confidence score between 0.0 and 1.0 comparing two anime/manga titles.
func Similarity(titleA, titleB string) float64 {
	normA := NormalizeTitle(titleA)
	normB := NormalizeTitle(titleB)
	if normA == "" || normB == "" {
		if strings.TrimSpace(titleA) != "" && strings.EqualFold(strings.TrimSpace(titleA), strings.TrimSpace(titleB)) {
			return 1.0
		}
		return 0.0
	}

	if normA == normB {
		return 1.0
	}

	// Exact word substring containment
	if strings.Contains(normA, normB) || strings.Contains(normB, normA) {
		lenA := len(normA)
		lenB := len(normB)
		shorter := min(lenA, lenB)
		longer := max(lenA, lenB)
		ratio := float64(shorter) / float64(longer)
		if shorter >= 5 && ratio >= 0.70 {
			return 0.90 + (0.10 * ratio)
		}
	}

	// Levenshtein ratio
	dist := LevenshteinDistance(normA, normB)
	maxLen := max(len(normA), len(normB))
	levRatio := 1.0 - (float64(dist) / float64(maxLen))
	if levRatio < 0 {
		levRatio = 0
	}

	// Token Jaccard ratio
	jaccard := TokenJaccardSimilarity(normA, normB)

	// Return maximum confidence
	return math.Max(levRatio, jaccard)
}

// Matches evaluates query against all candidate titles and returns the best candidate,
// its score, and whether it satisfies the required threshold (default 0.75).
func Matches(query string, candidates []string, threshold float64) (string, float64, bool) {
	if threshold <= 0 {
		threshold = 0.75
	}

	bestCandidate := ""
	bestScore := -1.0

	for _, cand := range candidates {
		trimmed := strings.TrimSpace(cand)
		if trimmed == "" {
			continue
		}
		score := Similarity(query, trimmed)
		if score > bestScore {
			bestScore = score
			bestCandidate = trimmed
		}
	}

	if bestScore >= threshold {
		return bestCandidate, bestScore, true
	}

	return bestCandidate, bestScore, false
}

// IsASCII reports whether string contains exclusively ASCII characters.
func IsASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > unicode.MaxASCII {
			return false
		}
	}
	return true
}
