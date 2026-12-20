package matcher

import (
	"testing"
)

func TestNormalizeTitle(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"Frieren: Beyond Journey's End (TV)", "frieren beyond journey s end"},
		{"Romelia Senki Part 2", "romelia senki"},
		{"Tensei shitara Ken deshita [1080p]", "tensei shitara ken deshita"},
		{"Shingeki no Kyojin: The Final Season", "shingeki no kyojin"},
		{"World Is Dancing", "world is dancing"},
	}

	for _, tt := range tests {
		got := NormalizeTitle(tt.input)
		if got != tt.expected {
			t.Errorf("NormalizeTitle(%q) = %q, want %q", tt.input, got, tt.expected)
		}
	}
}

func TestSimilarity(t *testing.T) {
	if score := Similarity("던전을 그리는 화가", "다른 만화"); score != 0 {
		t.Fatalf("different native-script titles matched with score %f", score)
	}
	if score := Similarity("던전을 그리는 화가", "던전을 그리는 화가"); score != 1 {
		t.Fatalf("identical native-script titles scored %f", score)
	}
	// Exact matches
	if score := Similarity("Sousou no Frieren", "Sousou no Frieren"); score != 1.0 {
		t.Fatalf("expected exact match score 1.0, got %f", score)
	}

	// Exact matches with or without leading article "The"
	if score := Similarity("World Is Dancing", "The World Is Dancing"); score < 0.99 {
		t.Fatalf("expected article match score 1.0, got %f", score)
	}

	// Minor punctuation / case differences
	if score := Similarity("Frieren: Beyond Journey's End", "Frieren: Beyond Journeys End"); score < 0.95 {
		t.Fatalf("expected high similarity, got %f", score)
	}

	// The problem case: "World Is Dancing" vs an unrelated anime/hentai
	unrelated := []string{
		"Dancing Blade: Katte ni Momokan",
		"Sekai de Ichiban Tsuyoku Naritai!",
		"World Destruction: Sekai Bokumetsu no Rokunin",
		"Dance in the Vampire Bund",
	}

	for _, cand := range unrelated {
		score := Similarity("World Is Dancing", cand)
		if score >= 0.70 {
			t.Errorf("expected low similarity for %q vs %q, got %f", "World Is Dancing", cand, score)
		}
	}

	// Romelia Senki vs Romelia Senki Part 2
	if score := Similarity("Romelia Senki Part 2", "Romelia Senki"); score < 0.85 {
		t.Errorf("expected high similarity for Romelia Senki, got %f", score)
	}
}

func TestMatches(t *testing.T) {
	candidates := []string{
		"Dancing Blade: Katte ni Momokan",
		"Sekai de Ichiban Tsuyoku Naritai!",
	}

	_, score, ok := Matches("World Is Dancing", candidates, 0.75)
	if ok {
		t.Fatalf("expected Matches to return false for unrelated candidates, got score %f", score)
	}

	validCandidates := []string{
		"Sousou no Frieren (TV)",
		"Frieren: Beyond Journey's End",
	}
	best, score, ok := Matches("Sousou no Frieren", validCandidates, 0.75)
	if !ok || best != "Sousou no Frieren (TV)" {
		t.Fatalf("expected valid match, got best=%q, score=%f, ok=%t", best, score, ok)
	}
}
