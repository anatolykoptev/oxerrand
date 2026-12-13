package engine

import (
	"testing"
)

func TestRerankByEmbedding_Sorts(t *testing.T) {
	query := []float32{1, 0, 0}
	results := []SearxngResult{
		{Title: "A", URL: "https://a.com", Content: "low match"},
		{Title: "B", URL: "https://b.com", Content: "high match"},
	}
	embeddings := map[string][]float32{
		"https://a.com": {0, 1, 0},
		"https://b.com": {0.9, 0, 0},
	}
	scored := RerankByEmbedding(query, results, embeddings)
	if len(scored) != 2 {
		t.Fatalf("expected 2 results, got %d", len(scored))
	}
	if scored[0].URL != "https://b.com" {
		t.Errorf("expected b.com first (highest cosine), got %s", scored[0].URL)
	}
	if scored[0].Score <= scored[1].Score {
		t.Errorf("scores not descending: %f <= %f", scored[0].Score, scored[1].Score)
	}
}

func TestRerankByEmbedding_NoEmbeddings(t *testing.T) {
	results := []SearxngResult{{Title: "A", URL: "https://a.com"}}
	scored := RerankByEmbedding(nil, results, nil)
	if len(scored) != 1 {
		t.Fatalf("expected 1 result, got %d", len(scored))
	}
}

func TestShouldSkipLLM_HighConfidence(t *testing.T) {
	results := []ScoredResult{
		{Score: 0.95, CosineScore: 0.95},
		{Score: 0.80, CosineScore: 0.80},
		{Score: 0.70, CosineScore: 0.70},
		{Score: 0.60, CosineScore: 0.60},
	}
	decision := ShouldSkipLLM(results)
	if !decision.Skip {
		t.Error("expected skip for high-confidence top result")
	}
	if decision.Reason != "high-confidence" {
		t.Errorf("expected reason high-confidence, got %s", decision.Reason)
	}
}

func TestShouldSkipLLM_WideSpread(t *testing.T) {
	results := []ScoredResult{
		{Score: 0.85, CosineScore: 0.85},
		{Score: 0.70, CosineScore: 0.70},
		{Score: 0.55, CosineScore: 0.55},
		{Score: 0.50, CosineScore: 0.50},
	}
	decision := ShouldSkipLLM(results)
	if !decision.Skip {
		t.Error("expected skip for wide spread")
	}
}

func TestShouldSkipLLM_Clustered(t *testing.T) {
	// All scores clustered with mean > 0.80 → clustered-high → skip.
	results := []ScoredResult{
		{Score: 0.82, CosineScore: 0.82},
		{Score: 0.81, CosineScore: 0.81},
		{Score: 0.80, CosineScore: 0.80},
		{Score: 0.79, CosineScore: 0.79},
	}
	decision := ShouldSkipLLM(results)
	if !decision.Skip {
		t.Error("expected skip for clustered-high scores (mean > 0.80)")
	}
	if decision.Reason != "clustered-high" {
		t.Errorf("expected reason clustered-high, got %s", decision.Reason)
	}
}

func TestShouldSkipLLM_ClusteredLow(t *testing.T) {
	// All scores clustered but mean < 0.80 → NOT skip.
	results := []ScoredResult{
		{Score: 0.72, CosineScore: 0.72},
		{Score: 0.71, CosineScore: 0.71},
		{Score: 0.70, CosineScore: 0.70},
		{Score: 0.69, CosineScore: 0.69},
	}
	decision := ShouldSkipLLM(results)
	if decision.Skip {
		t.Error("expected NOT skip for clustered-low scores")
	}
	if decision.Reason != "clustered" {
		t.Errorf("expected reason clustered, got %s", decision.Reason)
	}
}

func TestShouldSkipLLM_TooFew(t *testing.T) {
	results := []ScoredResult{
		{Score: 0.80, CosineScore: 0.80},
		{Score: 0.70, CosineScore: 0.70},
	}
	decision := ShouldSkipLLM(results)
	if !decision.Skip {
		t.Error("expected skip for too few results")
	}
}

func TestSplitByFetchWorthiness(t *testing.T) {
	scored := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "https://a.com"}, Score: 0.95, CosineScore: 0.95},
		{SearxngResult: SearxngResult{URL: "https://b.com"}, Score: 0.80, CosineScore: 0.80},
		{SearxngResult: SearxngResult{URL: "https://c.com"}, Score: 0.55, CosineScore: 0.55},
		{SearxngResult: SearxngResult{URL: "https://d.com"}, Score: 0.40, CosineScore: 0.40},
	}
	fetch, skip := SplitByFetchWorthiness(scored)
	if len(fetch) != 2 {
		t.Errorf("expected 2 fetch-worthy, got %d", len(fetch))
	}
	if len(skip) != 2 {
		t.Errorf("expected 2 snippet-only, got %d", len(skip))
	}
}

func TestSplitByFetchWorthiness_AllHigh(t *testing.T) {
	scored := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "https://a.com"}, Score: 0.95, CosineScore: 0.95},
		{SearxngResult: SearxngResult{URL: "https://b.com"}, Score: 0.90, CosineScore: 0.90},
		{SearxngResult: SearxngResult{URL: "https://c.com"}, Score: 0.85, CosineScore: 0.85},
	}
	fetch, skip := SplitByFetchWorthiness(scored)
	if len(fetch) != 3 {
		t.Errorf("expected 3, got %d", len(fetch))
	}
	if len(skip) != 0 {
		t.Errorf("expected 0, got %d", len(skip))
	}
}

func TestSplitByFetchWorthiness_Empty(t *testing.T) {
	fetch, skip := SplitByFetchWorthiness(nil)
	if len(fetch) != 0 || len(skip) != 0 {
		t.Error("expected empty for nil input")
	}
}

func TestShouldSkipLLM_SafetyNet_RequiresBothScores(t *testing.T) {
	prevCfg := cfg
	cfg.CEDropCosineGate = false
	cfg.CESkipThreshold = 0.50
	// Legacy test expectations use the original 0.80+ cosine threshold.
	cfg.CosineSkipThreshold = 0.85
	t.Cleanup(func() { cfg = prevCfg })

	cases := []struct {
		name     string
		results  []ScoredResult
		wantSkip bool
	}{
		{
			"cosine high, CE high — skip",
			[]ScoredResult{
				{CosineScore: 0.90, Score: 0.60, CEScore: 0.60, Reranked: true},
				{CosineScore: 0.85, Score: 0.55, CEScore: 0.55, Reranked: true},
				{CosineScore: 0.82, Score: 0.52, CEScore: 0.52, Reranked: true},
			},
			true,
		},
		{
			"cosine high, CE low — NO skip (safety-net)",
			[]ScoredResult{
				{CosineScore: 0.90, Score: 0.20, CEScore: 0.20, Reranked: true},
				{CosineScore: 0.87, Score: 0.18, CEScore: 0.18, Reranked: true},
				{CosineScore: 0.85, Score: 0.15, CEScore: 0.15, Reranked: true},
			},
			false,
		},
		{
			"cosine low, CE high — NO skip",
			[]ScoredResult{
				{CosineScore: 0.50, Score: 0.80, CEScore: 0.80, Reranked: true},
				{CosineScore: 0.48, Score: 0.78, CEScore: 0.78, Reranked: true},
				{CosineScore: 0.45, Score: 0.76, CEScore: 0.76, Reranked: true},
			},
			false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := ShouldSkipLLM(c.results)
			if d.Skip != c.wantSkip {
				t.Errorf("got Skip=%v want %v (reason=%s)", d.Skip, c.wantSkip, d.Reason)
			}
		})
	}
}

func TestShouldSkipLLM_CEOnlyMode_UsesCEOnly(t *testing.T) {
	prevCfg := cfg
	cfg.CEDropCosineGate = true
	cfg.CESkipThreshold = 0.50
	t.Cleanup(func() { cfg = prevCfg })

	results := []ScoredResult{
		{CosineScore: 0.20, Score: 0.80, CEScore: 0.80, Reranked: true},
		{CosineScore: 0.18, Score: 0.78, CEScore: 0.78, Reranked: true},
		{CosineScore: 0.15, Score: 0.76, CEScore: 0.76, Reranked: true},
	}
	d := ShouldSkipLLM(results)
	if !d.Skip {
		t.Errorf("CE-only mode with high CE should skip; got %v", d)
	}
}

func TestScoreGate_NotRerankedFallsBackToCosine(t *testing.T) {
	prevCfg := cfg
	cfg.CEDropCosineGate = false
	t.Cleanup(func() { cfg = prevCfg })

	gate := ScoreGate{Cosine: 0.80, CE: 0.50}
	// Reranked=false means CE didn't run; must fall back to cosine-only.
	r := ScoredResult{CosineScore: 0.85, Score: 0.85, Reranked: false}
	if !gate.Pass(r) {
		t.Error("unreranked result with high cosine should pass cosine-only fallback")
	}
	rLow := ScoredResult{CosineScore: 0.75, Score: 0.75, Reranked: false}
	if gate.Pass(rLow) {
		t.Error("unreranked result below cosine threshold should not pass")
	}
}
