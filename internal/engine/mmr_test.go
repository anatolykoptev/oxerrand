package engine

import (
	"testing"
)

func TestSelectMMR_DiverseResults(t *testing.T) {
	// 4 results: A and B are very similar, C is different, D is different.
	// Without MMR: A, B, C, D (by score). With MMR: A, C, D (B penalized for similarity to A).
	scored := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "https://a.com", Title: "Go errors"}, Score: 0.95},
		{SearxngResult: SearxngResult{URL: "https://b.com", Title: "Go error handling"}, Score: 0.93},
		{SearxngResult: SearxngResult{URL: "https://c.com", Title: "Rust vs Go errors"}, Score: 0.85},
		{SearxngResult: SearxngResult{URL: "https://d.com", Title: "Production logging"}, Score: 0.80},
	}

	// A and B have very similar embeddings, C and D are different.
	embeddings := map[string][]float32{
		"https://a.com": {0.9, 0.1, 0.0},
		"https://b.com": {0.88, 0.12, 0.0}, // very similar to A
		"https://c.com": {0.3, 0.7, 0.1},   // different angle
		"https://d.com": {0.1, 0.2, 0.9},   // very different
	}

	result := SelectMMR(scored, embeddings, 3)

	if len(result) != 3 {
		t.Fatalf("expected 3 results, got %d", len(result))
	}

	// A should be first (highest relevance, seed).
	if result[0].URL != "https://a.com" {
		t.Errorf("expected a.com first, got %s", result[0].URL)
	}

	// B should NOT be second — it's too similar to A.
	// C or D should be picked instead for diversity.
	if result[1].URL == "https://b.com" {
		t.Errorf("expected MMR to deprioritize b.com (too similar to a.com), but it was second")
	}
}

func TestSelectMMR_Empty(t *testing.T) {
	result := SelectMMR(nil, nil, 5)
	if len(result) != 0 {
		t.Errorf("expected 0, got %d", len(result))
	}
}

func TestSelectMMR_FewerThanMax(t *testing.T) {
	scored := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "https://a.com"}, Score: 0.9},
		{SearxngResult: SearxngResult{URL: "https://b.com"}, Score: 0.8},
	}
	result := SelectMMR(scored, nil, 5)
	if len(result) != 2 {
		t.Errorf("expected 2, got %d", len(result))
	}
}

func TestSelectMMR_NoEmbeddings(t *testing.T) {
	scored := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "https://a.com"}, Score: 0.9},
		{SearxngResult: SearxngResult{URL: "https://b.com"}, Score: 0.8},
		{SearxngResult: SearxngResult{URL: "https://c.com"}, Score: 0.7},
	}
	// Without embeddings, falls back to score order.
	result := SelectMMR(scored, nil, 2)
	if len(result) != 2 {
		t.Fatalf("expected 2, got %d", len(result))
	}
	if result[0].URL != "https://a.com" || result[1].URL != "https://b.com" {
		t.Error("expected score order when no embeddings")
	}
}

func TestSelectMMR_AllIdentical(t *testing.T) {
	// All items have identical embeddings — MMR should still return maxResults.
	scored := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "https://a.com"}, Score: 0.9},
		{SearxngResult: SearxngResult{URL: "https://b.com"}, Score: 0.85},
		{SearxngResult: SearxngResult{URL: "https://c.com"}, Score: 0.8},
	}
	embeddings := map[string][]float32{
		"https://a.com": {1, 0, 0},
		"https://b.com": {1, 0, 0},
		"https://c.com": {1, 0, 0},
	}
	result := SelectMMR(scored, embeddings, 2)
	if len(result) != 2 {
		t.Fatalf("expected 2, got %d", len(result))
	}
}
