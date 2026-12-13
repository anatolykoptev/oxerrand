package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/anatolykoptev/go-kit/embed"
)

// mustEmbed builds a go-kit/embed HTTP client for tests, fatal on err.
func mustEmbed(t *testing.T, url, model string) embed.Embedder {
	t.Helper()
	c, err := embed.NewClient(url,
		embed.WithModel(model),
		embed.WithTimeout(2*time.Second),
		embed.WithRetry(embed.NoRetry),
	)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// --- embedAndRerank integration tests ---

func TestEmbedAndRerank_NoEmbedder(t *testing.T) {
	// When embedder is nil, should return original order + Skip=false.
	old := embedInst
	embedInst = nil
	defer func() { embedInst = old }()

	results := []SearxngResult{
		{Title: "A", URL: "https://a.com", Content: "first"},
		{Title: "B", URL: "https://b.com", Content: "second"},
	}

	scored, decision, _, _ := embedAndRerank(context.Background(), "test query", results)

	if decision.Skip {
		t.Error("expected Skip=false when no embedder")
	}
	if decision.Reason != "no-embedder" {
		t.Errorf("expected reason 'no-embedder', got %q", decision.Reason)
	}
	if len(scored) != 2 {
		t.Fatalf("expected 2 results, got %d", len(scored))
	}
	// Order should be preserved (not shuffled).
	if scored[0].URL != "https://a.com" {
		t.Errorf("expected original order preserved, got %s first", scored[0].URL)
	}
}

func TestEmbedAndRerank_EmbedError(t *testing.T) {
	// When embed-server returns error, should gracefully degrade.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte("embed server down"))
	}))
	defer srv.Close()

	old := embedInst
	embedInst = mustEmbed(t, srv.URL, "test")
	defer func() { embedInst = old }()

	results := []SearxngResult{
		{Title: "A", URL: "https://a.com", Content: "first"},
	}

	scored, decision, _, _ := embedAndRerank(context.Background(), "query", results)

	if decision.Skip {
		t.Error("expected Skip=false on embed error")
	}
	if decision.Reason != "embed-error" {
		t.Errorf("expected reason 'embed-error', got %q", decision.Reason)
	}
	if len(scored) != 1 {
		t.Fatalf("expected 1 result, got %d", len(scored))
	}
}

func TestEmbedAndRerank_WithEmbedder(t *testing.T) {
	// Mock embed-server that returns predictable vectors.
	// Query vector = [1,0,0], passage A = [0,1,0] (low), passage B = [0.9,0.1,0] (high).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		json.NewDecoder(r.Body).Decode(&req)

		vecs := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			switch i {
			case 0: // query
				vecs[i] = map[string]any{"embedding": []float64{1, 0, 0}, "index": i}
			case 1: // passage A (low relevance)
				vecs[i] = map[string]any{"embedding": []float64{0, 1, 0}, "index": i}
			case 2: // passage B (high relevance)
				vecs[i] = map[string]any{"embedding": []float64{0.9, 0.1, 0}, "index": i}
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": vecs})
	}))
	defer srv.Close()

	old := embedInst
	embedInst = mustEmbed(t, srv.URL, "test")
	defer func() { embedInst = old }()

	results := []SearxngResult{
		{Title: "A", URL: "https://a.com", Content: "low relevance"},
		{Title: "B", URL: "https://b.com", Content: "high relevance"},
	}

	scored, _, _, _ := embedAndRerank(context.Background(), "test query", results)

	if len(scored) != 2 {
		t.Fatalf("expected 2 results, got %d", len(scored))
	}
	// B should be ranked first (higher cosine to query).
	if scored[0].URL != "https://b.com" {
		t.Errorf("expected b.com first (highest cosine), got %s", scored[0].URL)
	}
	// Both should have non-zero scores.
	if scored[0].Score == 0 || scored[1].Score == 0 {
		t.Error("expected non-zero scores for both results")
	}
}

func TestEmbedAndRerank_EmptyResults(t *testing.T) {
	old := embedInst
	embedInst = mustEmbed(t, "http://unused", "test")
	defer func() { embedInst = old }()

	scored, decision, _, _ := embedAndRerank(context.Background(), "query", nil)

	if len(scored) != 0 {
		t.Errorf("expected 0 results, got %d", len(scored))
	}
	if decision.Skip {
		t.Error("expected Skip=false for empty results")
	}
}

// TestEmbedAndRerank_BatchCap verifies that when more than embedBatchCap
// results are passed in (simulating a Brave render escalation that yields
// 20-25 docs), embedAndRerank sends at most embedBatchCap+1 texts to the
// embed server (1 query + embedBatchCap passages), never the full oversize
// count. This prevents ARM e5-large saturation under concurrent queries.
//
// Falsification: remove the `if len(results) > embedBatchCap` cap from
// embedAndRerank → the mock server receives 26 texts (1 query + 25
// passages) → the assertion `textsReceived != embedBatchCap+1` fires RED.
func TestEmbedAndRerank_BatchCap(t *testing.T) {
	const oversize = embedBatchCap + 10 // 25 results: simulate Brave SERP escalation
	var textsReceived int

	// Mock embed server that counts texts in the request body and returns
	// predictable 3D unit vectors (one per text).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		textsReceived = len(req.Input)
		vecs := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			vecs[i] = map[string]any{"embedding": []float64{1, 0, 0}, "index": i}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": vecs})
	}))
	defer srv.Close()

	old := embedInst
	embedInst = mustEmbed(t, srv.URL, "test")
	defer func() { embedInst = old }()

	// Build oversize result set (simulates 25 docs from Brave render SERP).
	results := make([]SearxngResult, oversize)
	for i := range results {
		results[i] = SearxngResult{
			Title: fmt.Sprintf("result %d", i),
			URL:   fmt.Sprintf("https://example.com/%d", i),
		}
	}

	scored, _, _, _ := embedAndRerank(context.Background(), "query", results)

	// The embed server must have received exactly embedBatchCap+1 texts
	// (1 query + embedBatchCap passages), not oversize+1 = 26.
	if textsReceived != embedBatchCap+1 {
		t.Errorf("embed server received %d texts; want %d (embedBatchCap+1=%d, oversize+1=%d)",
			textsReceived, embedBatchCap+1, embedBatchCap+1, oversize+1)
	}
	// Scored results must be capped too.
	if len(scored) != embedBatchCap {
		t.Errorf("got %d scored results; want %d (embedBatchCap)", len(scored), embedBatchCap)
	}
}

// TestEmbedAndRerank_BatchCap_NormalQueryUnaffected verifies that a result
// set within the normal post-dedup volume (≤12 docs, well below embedBatchCap)
// is not truncated — all results are embedded and returned.
//
// Falsification: set embedBatchCap to a value < 5 → the cap fires on this
// normal-sized input → len(scored) < 5 → this test goes RED.
func TestEmbedAndRerank_BatchCap_NormalQueryUnaffected(t *testing.T) {
	const normalCount = 5 // below embedBatchCap=15, represents typical deduped result set

	// Mock embed server: accept any count, return unit vectors.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		vecs := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			vecs[i] = map[string]any{"embedding": []float64{1, 0, 0}, "index": i}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": vecs})
	}))
	defer srv.Close()

	old := embedInst
	embedInst = mustEmbed(t, srv.URL, "test")
	defer func() { embedInst = old }()

	results := make([]SearxngResult, normalCount)
	for i := range results {
		results[i] = SearxngResult{
			Title: fmt.Sprintf("result %d", i),
			URL:   fmt.Sprintf("https://normal.com/%d", i),
		}
	}

	scored, _, _, _ := embedAndRerank(context.Background(), "query", results)

	// Normal query: all results must survive (cap must not truncate).
	if len(scored) != normalCount {
		t.Errorf("normal query: got %d scored results; want %d (no truncation below cap)", len(scored), normalCount)
	}
}

// --- Rerank edge cases ---

func TestRerankByEmbedding_PartialEmbeddings(t *testing.T) {
	// Only some URLs have embeddings — others should keep score 0.
	query := []float32{1, 0, 0}
	results := []SearxngResult{
		{Title: "A", URL: "https://a.com"},
		{Title: "B", URL: "https://b.com"},
		{Title: "C", URL: "https://c.com"},
	}
	embeddings := map[string][]float32{
		"https://b.com": {0.9, 0, 0}, // only B has embedding
	}

	scored := RerankByEmbedding(query, results, embeddings)

	// B should be first (has embedding + high cosine).
	if scored[0].URL != "https://b.com" {
		t.Errorf("expected b.com first, got %s", scored[0].URL)
	}
	// A and C should have score 0.
	if scored[1].Score != 0 || scored[2].Score != 0 {
		t.Error("expected score 0 for results without embeddings")
	}
}

func TestShouldSkipLLM_ExactlyAtThreshold(t *testing.T) {
	// Top score 0.93 > skipTopCosineThreshold (0.85) → high-confidence skip.
	results := []ScoredResult{
		{Score: 0.93, CosineScore: 0.93},
		{Score: 0.70, CosineScore: 0.70},
		{Score: 0.60, CosineScore: 0.60},
		{Score: 0.50, CosineScore: 0.50},
	}
	decision := ShouldSkipLLM(results)
	if !decision.Skip {
		t.Error("expected skip (high confidence)")
	}
	if decision.Reason != "high-confidence" {
		t.Errorf("expected high-confidence, got %s", decision.Reason)
	}
}

func TestShouldSkipLLM_ExactlyAtSpreadBoundary(t *testing.T) {
	// Spread exactly 0.05 — should be clustered (< 0.05 is clustered, = 0.05 is NOT).
	results := []ScoredResult{
		{Score: 0.80, CosineScore: 0.80},
		{Score: 0.78, CosineScore: 0.78},
		{Score: 0.77, CosineScore: 0.77},
		{Score: 0.75, CosineScore: 0.75},
	}
	decision := ShouldSkipLLM(results)
	// spread = 0.80 - 0.75 = 0.05, which is NOT < 0.05, so not clustered.
	// 0.05 < 0.25, so not wide-spread. → medium-spread, Skip=false.
	if decision.Skip {
		t.Error("expected no skip for medium spread")
	}
	if decision.Reason != "medium-spread" {
		t.Errorf("expected medium-spread, got %s", decision.Reason)
	}
}

// --- Content cache edge cases ---

func TestContentCache_EmptyContent(t *testing.T) {
	InitCache(context.Background(), "", 15*60000000000, 100, 0) // 15min as Duration
	ctx := context.Background()

	// Empty content should NOT be cached.
	ContentCacheSet(ctx, "https://empty.com", "")
	_, ok := ContentCacheGet(ctx, "https://empty.com")
	if ok {
		t.Error("empty content should not be cached")
	}
}

func TestContentCache_NilCache(t *testing.T) {
	// When cache is nil, should not panic.
	old := cacheInst
	cacheInst = nil
	defer func() { cacheInst = old }()

	ContentCacheSet(context.Background(), "https://x.com", "content")
	_, ok := ContentCacheGet(context.Background(), "https://x.com")
	if ok {
		t.Error("expected miss when cache is nil")
	}
}

// --- Embedder edge cases ---

func TestEmbedder_Nil_NotAvailable(t *testing.T) {
	old := embedInst
	embedInst = nil
	defer func() { embedInst = old }()
	if EmbedderAvailable() {
		t.Error("nil embedder should not be available")
	}
}
