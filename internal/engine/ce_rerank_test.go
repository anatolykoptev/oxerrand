package engine

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/anatolykoptev/go-kit/rerank"
)

// newCEStubServer returns an httptest server that mimics embed-server's
// /v1/rerank endpoint. `reorder` receives the documents sent to the server
// and returns a score for each (same-length slice).
func newCEStubServer(t *testing.T, reorder func([]string) []float64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Documents []string `json:"documents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		scores := reorder(req.Documents)
		results := make([]map[string]any, len(scores))
		for i, s := range scores {
			results[i] = map[string]any{
				"index":           i,
				"relevance_score": s,
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCERerankSnippets_ReordersByCE(t *testing.T) {
	// Server gives idx 2 the top score, then idx 0, then idx 1.
	srv := newCEStubServer(t, func(docs []string) []float64 {
		out := make([]float64, len(docs))
		for i := range docs {
			switch i {
			case 2:
				out[i] = 0.9
			case 0:
				out[i] = 0.5
			default:
				out[i] = 0.1
			}
		}
		return out
	})
	prev := ceClient
	ceClient = rerank.NewClient(srv.URL, rerank.WithModel("t"), rerank.WithTimeout(time.Second), rerank.WithMaxDocs(20))
	t.Cleanup(func() { ceClient = prev })

	input := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "u0", Title: "alpha"}, Score: 0.7, CosineScore: 0.7},
		{SearxngResult: SearxngResult{URL: "u1", Title: "beta"}, Score: 0.6, CosineScore: 0.6},
		{SearxngResult: SearxngResult{URL: "u2", Title: "gamma"}, Score: 0.5, CosineScore: 0.5},
	}
	got := CERerankSnippets(context.Background(), "query", input, nil, nil)
	if len(got) != 3 {
		t.Fatalf("len: got %d want 3", len(got))
	}
	want := []string{"u2", "u0", "u1"}
	for i, s := range got {
		if s.URL != want[i] {
			t.Errorf("pos %d: got %q want %q (CE order)", i, s.URL, want[i])
		}
		if !s.Reranked {
			t.Errorf("pos %d Reranked=false, want true", i)
		}
		if s.CosineScore == 0 {
			t.Errorf("pos %d CosineScore lost after rerank", i)
		}
	}
	if got[0].Score != got[0].CEScore {
		t.Errorf("Score %v != CEScore %v", got[0].Score, got[0].CEScore)
	}
	if got[0].CEScore != 0.9 {
		t.Errorf("top CEScore: got %v want 0.9", got[0].CEScore)
	}
}

func TestCERerankSnippets_NoClient_Passthrough(t *testing.T) {
	prev := ceClient
	ceClient = nil
	t.Cleanup(func() { ceClient = prev })

	input := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "u0"}, Score: 0.7, CosineScore: 0.7},
		{SearxngResult: SearxngResult{URL: "u1"}, Score: 0.6, CosineScore: 0.6},
	}
	got := CERerankSnippets(context.Background(), "q", input, nil, nil)
	if len(got) != 2 || got[0].URL != "u0" || got[1].URL != "u1" {
		t.Errorf("passthrough broken: %+v", got)
	}
	if got[0].Reranked {
		t.Error("Reranked must be false when CE disabled")
	}
}

func TestCERerankSnippets_SingleResult_Skip(t *testing.T) {
	// With only 1 result, nothing to rerank.
	srv := newCEStubServer(t, func(docs []string) []float64 {
		t.Fatalf("server should not be called for len<=1")
		return nil
	})
	prev := ceClient
	ceClient = rerank.NewClient(srv.URL, rerank.WithTimeout(time.Second))
	t.Cleanup(func() { ceClient = prev })

	input := []ScoredResult{{SearxngResult: SearxngResult{URL: "u0"}, Score: 0.7, CosineScore: 0.7}}
	got := CERerankSnippets(context.Background(), "q", input, nil, nil)
	if len(got) != 1 || got[0].URL != "u0" || got[0].Reranked {
		t.Errorf("single-result skip broken: %+v", got)
	}
}

func TestCERerankFulltext_ReordersByCE(t *testing.T) {
	srv := newCEStubServer(t, func(docs []string) []float64 {
		out := make([]float64, len(docs))
		// Give highest score to longest doc — proxy for "full content" gotten.
		for i, d := range docs {
			out[i] = float64(len(d)) / 100.0
		}
		return out
	})
	prev := ceClient
	ceClient = rerank.NewClient(srv.URL, rerank.WithTimeout(time.Second), rerank.WithMaxDocs(20))
	t.Cleanup(func() { ceClient = prev })

	input := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "u0"}, Score: 0.5, CosineScore: 0.5, Reranked: true},
		{SearxngResult: SearxngResult{URL: "u1"}, Score: 0.4, CosineScore: 0.4, Reranked: true},
	}
	contents := map[string]string{
		"u0": "short",
		"u1": "this is a much longer piece of text that should score higher",
	}
	got := CERerankFulltext(context.Background(), "q", input, contents, nil, nil)
	if len(got) != 2 {
		t.Fatalf("len: got %d want 2", len(got))
	}
	// u1 has longer content → higher score → first.
	if got[0].URL != "u1" || got[1].URL != "u0" {
		t.Errorf("fulltext reorder wrong: %v %v", got[0].URL, got[1].URL)
	}
}

func TestCERerankFulltext_FallbackToSnippet(t *testing.T) {
	// When a URL has no fetched content, CE should fall back to title+content
	// from the SearxngResult. Otherwise the rerank.Doc.Text would be empty
	// and the server wouldn't discriminate.
	var observedDocs []string
	srv := newCEStubServer(t, func(docs []string) []float64 {
		observedDocs = append([]string{}, docs...)
		out := make([]float64, len(docs))
		for i := range docs {
			out[i] = 0.5
		}
		return out
	})
	prev := ceClient
	ceClient = rerank.NewClient(srv.URL, rerank.WithTimeout(time.Second), rerank.WithMaxDocs(20))
	t.Cleanup(func() { ceClient = prev })

	input := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "u0", Title: "titleA", Content: "snippetA"}, Score: 0.5, CosineScore: 0.5},
		{SearxngResult: SearxngResult{URL: "u1", Title: "titleB", Content: "snippetB"}, Score: 0.4, CosineScore: 0.4},
	}
	// Only u0 has fetched content; u1 must fall back to snippet.
	contents := map[string]string{"u0": "fetched-full-content-A"}
	_ = CERerankFulltext(context.Background(), "q", input, contents, nil, nil)

	if len(observedDocs) != 2 {
		t.Fatalf("server saw %d docs, want 2", len(observedDocs))
	}
	if observedDocs[0] != "fetched-full-content-A" {
		t.Errorf("u0 should have sent fetched content, got: %q", observedDocs[0])
	}
	if observedDocs[1] != "titleB snippetB" {
		t.Errorf("u1 should have fallen back to 'titleB snippetB', got: %q", observedDocs[1])
	}
}

func TestCERerankFulltext_NoClient_Passthrough(t *testing.T) {
	prev := ceClient
	ceClient = nil
	t.Cleanup(func() { ceClient = prev })

	input := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "u0"}, Score: 0.5},
		{SearxngResult: SearxngResult{URL: "u1"}, Score: 0.4},
	}
	got := CERerankFulltext(context.Background(), "q", input, map[string]string{}, nil, nil)
	if len(got) != 2 || got[0].URL != "u0" || got[1].URL != "u1" {
		t.Errorf("passthrough broken: %+v", got)
	}
}

// Mutation: ce_rerank.go demoteBelow, floor := head[0].Score with no finite filter -> the first case returns 0.9.
func TestDemoteBelow_IgnoresNonFiniteHeadScores(t *testing.T) {
	nan := float32(math.NaN())
	// issue #455: head must include -Inf and +Inf so removing the IsInf
	// check goes red.
	head := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "h0"}, Score: nan},
		{SearxngResult: SearxngResult{URL: "h_neg_inf"}, Score: float32(math.Inf(-1))},
		{SearxngResult: SearxngResult{URL: "h_pos_inf"}, Score: float32(math.Inf(1))},
		{SearxngResult: SearxngResult{URL: "h1"}, Score: 0.4},
		{SearxngResult: SearxngResult{URL: "h2"}, Score: 0.6},
	}
	tail := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "t0"}, Score: 0.9},
		{SearxngResult: SearxngResult{URL: "t1"}, Score: 0.2},
	}
	got := demoteBelow(tail, head)
	if len(got) != 2 {
		t.Fatalf("len: got %d want 2", len(got))
	}
	if got[0].Score != 0.4 {
		t.Errorf("tail[0].Score: got %v want 0.4 (floor from finite head scores)", got[0].Score)
	}
	if got[1].Score != 0.2 {
		t.Errorf("tail[1].Score: got %v want 0.2", got[1].Score)
	}

	// All-NaN head: nothing to demote below -> tail returned unchanged.
	headAllNaN := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "h0"}, Score: nan},
		{SearxngResult: SearxngResult{URL: "h1"}, Score: nan},
	}
	got = demoteBelow(tail, headAllNaN)
	if len(got) != 2 {
		t.Fatalf("len: got %d want 2", len(got))
	}
	if got[0].Score != 0.9 || got[1].Score != 0.2 {
		t.Errorf("all-NaN head: got scores %v, %v want 0.9, 0.2 (unchanged)", got[0].Score, got[1].Score)
	}
}
