package matcher

import (
	"reflect"
	"strings"
	"testing"
)

func TestReadingTitleQueriesPreserveTrustedTitlesAndBoundFragments(t *testing.T) {
	full := "Sono Akuyaku Kizoku, Mama Heroine ga Sukisugiru ～Shinshi na Doryoku de Saikyou to nari Fuguu na Oshikyara Tasukemakuru～"
	main := "Sono Akuyaku Kizoku, Mama Heroine ga Sukisugiru"
	got := ReadingTitleQueries([]string{full, "Official alternative", full})
	want := []string{full, "Official alternative", main, "Sono Akuyaku Kizoku, Mama Heroine ga", "Sono Akuyaku Kizoku"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("queries=%v, want %v", got, want)
	}
	var aliases []string
	for i := 1; i <= 8; i++ {
		aliases = append(aliases, strings.Repeat("long ", i+8)+"original")
	}
	queries := ReadingTitleQueries(aliases)
	if len(queries) > 12 || !reflect.DeepEqual(queries[:8], aliases) {
		t.Fatalf("trusted aliases lost or query budget exceeded: %v", queries)
	}
}

func TestReadingTitleSimilarityUsesCompleteMainTitleWithoutTrustingFragments(t *testing.T) {
	const canonical = "Sono Akuyaku Kizoku, Mama Heroine ga Suki Sugiru: Shinshi na Doryoku de Saikyou to Nari Fuguu na Oshi Chara Tasukemakuru"
	for _, tc := range []struct {
		query, candidate string
		accept           bool
	}{
		{"Sono Akuyaku Kizoku, Mama Heroine ga Sukisugiru", canonical, true},
		{"Sono Akuyaku Kizoku", canonical, false},
		{canonical, "Sono Akuyaku Kizoku", false},
		{"The Wandering Knight: a completely different story", "The Wandering Knight: a romance on the moon", false},
		{"The Wandering Knight", "The Wandering Knight: a long subtitle", true},
		{"Knight", "Knight: a long subtitle", false},
		{"Re:Zero kara Hajimeru Isekai Seikatsu", "Re:Zero kara Hajimeru Isekai Seikatsu: a long subtitle", true},
	} {
		score := ReadingTitleSimilarity(tc.query, tc.candidate)
		if (score >= 0.85) != tc.accept {
			t.Errorf("%q vs %q: score %.3f, want accepted=%t", tc.query, tc.candidate, score, tc.accept)
		}
	}
}
