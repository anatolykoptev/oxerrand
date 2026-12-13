package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"
)

// poolServer is a CE stub that records the size of every /v1/rerank request.
func poolServer(t *testing.T) (url string, sizes func() []int) {
	t.Helper()
	var mu sync.Mutex
	var got []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Documents []string `json:"documents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		got = append(got, len(req.Documents))
		mu.Unlock()
		results := make([]map[string]any, len(req.Documents))
		for i := range req.Documents {
			results[i] = map[string]any{"index": i, "relevance_score": 0.5}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []int { mu.Lock(); defer mu.Unlock(); return append([]int(nil), got...) }
}

// withCEPool wires the global CE client through initCEClient (the production
// path) with the production-shaped split: passage budget maxDocs, snippet
// pool pool.
func withCEPool(t *testing.T, url string, maxDocs, pool int) {
	t.Helper()
	prev, prevCfg := ceClient, cfg
	cfg.CrossEncoderEnabled = true
	cfg.CrossEncoderURL = url
	cfg.CrossEncoderModel = "t"
	cfg.CrossEncoderTimeoutMs = 2000
	cfg.CrossEncoderMaxDocs = maxDocs
	cfg.CrossEncoderSnippetPool = pool
	cfg.CrossEncoderServerMaxDocs = 0 // default 32
	initCEClient()
	t.Cleanup(func() { ceClient, cfg = prev, prevCfg })
}

// TestCERerankSnippets_SendsSnippetPoolNotPassageBudget: production runs with
// CROSS_ENCODER_MAX_DOCS=16 (passage budget) and a snippet pool of 24. With 30
// candidates the CE must receive 24 and the other 6 stay unreranked.
func TestCERerankSnippets_SendsSnippetPoolNotPassageBudget(t *testing.T) {
	url, sizes := poolServer(t)
	withCEPool(t, url, 16, 24)

	got := CERerankSnippets(context.Background(), "q", inputsN(30, false, 0.9), nil, nil)
	if s := sizes(); len(s) != 1 || s[0] != 24 {
		t.Fatalf("CE request sizes = %v, want [24]", s)
	}
	if len(got) != 30 {
		t.Fatalf("len = %d, want 30", len(got))
	}
	for i, r := range got {
		if want := i < 24; r.Reranked != want {
			t.Fatalf("doc %d Reranked=%v, want %v", i, r.Reranked, want)
		}
	}
}

// TestCERerankSnippets_PoolBelowCapSendsAll: fewer candidates than the pool
// are all sent; nothing is padded or dropped.
func TestCERerankSnippets_PoolBelowCapSendsAll(t *testing.T) {
	url, sizes := poolServer(t)
	withCEPool(t, url, 16, 24)
	CERerankSnippets(context.Background(), "q", inputsN(18, false, 0.9), nil, nil)
	if s := sizes(); len(s) != 1 || s[0] != 18 {
		t.Fatalf("CE request sizes = %v, want [18]", s)
	}
}

// TestCEPassageBudgetUnaffectedBySnippetPool: the passage stage keeps its own
// CROSS_ENCODER_MAX_DOCS budget however large the snippet pool is.
func TestCEPassageBudgetUnaffectedBySnippetPool(t *testing.T) {
	url, sizes := poolServer(t)
	withCEPool(t, url, 16, 24)
	input, contents, embs := manyDocs(20) // 20 pages x 3 chunks = 60 chunks
	CERerankPassages(context.Background(), "q", input, contents, []float32{1, 0}, embs)
	if s := sizes(); len(s) != 1 || s[0] != 16 {
		t.Fatalf("passage CE request sizes = %v, want [16]", s)
	}
}

// TestCESnippetPool_Cap: the pool is configurable, defaults to 24 and never
// exceeds the CE server's per-request cap (a larger call is rejected whole).
func TestCESnippetPool_Cap(t *testing.T) {
	prev := cfg
	t.Cleanup(func() { cfg = prev })
	for _, tc := range []struct{ pool, server, want int }{
		{0, 0, 24},   // unset -> default
		{-1, 0, 24},  // nonsense -> default
		{12, 0, 12},  // configured below default
		{40, 0, 32},  // clamped to the server default cap
		{40, 28, 28}, // clamped to an overridden server cap
	} {
		cfg.CrossEncoderSnippetPool, cfg.CrossEncoderServerMaxDocs = tc.pool, tc.server
		if got := ceSnippetPool(); got != tc.want {
			t.Errorf("pool=%d server=%d: ceSnippetPool()=%d, want %d", tc.pool, tc.server, got, tc.want)
		}
	}
}

// TestEmbedAndRerank_PoolReachesCE: with the CE available the embed stage must
// pass the whole snippet pool on (24), not the 15-doc embed cap that held the
// production pool at 14-15.
func TestEmbedAndRerank_PoolReachesCE(t *testing.T) {
	url, sizes := poolServer(t)
	withCEPool(t, url, 16, 24)
	embSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vecs := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			vecs[i] = map[string]any{"embedding": []float64{1, 0, 0}, "index": i}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": vecs})
	}))
	defer embSrv.Close()
	old := embedInst
	embedInst = mustEmbed(t, embSrv.URL, "test")
	defer func() { embedInst = old }()

	results := make([]SearxngResult, 30)
	for i := range results {
		results[i] = SearxngResult{Title: fmt.Sprintf("r%d", i), URL: fmt.Sprintf("https://e.test/%d", i)}
	}
	scored, _, embs, qv := embedAndRerank(context.Background(), "q", results)
	if len(scored) != 24 {
		t.Fatalf("embedAndRerank returned %d candidates, want 24", len(scored))
	}
	if len(qv) == 0 || len(embs) != 24 {
		t.Fatalf("embed did not run: queryVec=%d embeddings=%d, want vectors for 24", len(qv), len(embs))
	}
	// What reaches the CE is what the production caller passes on.
	CERerankSnippets(context.Background(), "q", scored, qv, embs)
	if s := sizes(); len(s) != 1 || s[0] != 24 {
		t.Fatalf("CE received %v docs, want one call with 24", s)
	}
}

// TestEmbedAndRerank_AggregateInflightBound: N concurrent pipelines, each
// wanting a full 24-candidate embed, must never put more than
// EmbedMaxInflightTexts texts in flight at the embedder at once, including when
// one batch (25 texts) is larger than the budget itself (16), and the vectors
// must still land on the right candidates.
func TestEmbedAndRerank_AggregateInflightBound(t *testing.T) {
	for _, limit := range []int{64, 16} {
		t.Run(fmt.Sprintf("limit%d", limit), func(t *testing.T) {
			url, _ := poolServer(t)
			withCEPool(t, url, 16, 24)
			const pipelines = 6 // 6 x 25 texts = 150 unbounded
			cfg.EmbedMaxInflightTexts = limit
			idRe := regexp.MustCompile(`t(\d+)-(\d+)`)
			var mu sync.Mutex
			inflight, peak := 0, 0
			embSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Input []string `json:"input"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				inflight += len(req.Input)
				peak = max(peak, inflight)
				mu.Unlock()
				time.Sleep(60 * time.Millisecond)
				mu.Lock()
				inflight -= len(req.Input)
				mu.Unlock()
				vecs := make([]map[string]any, len(req.Input))
				for i, txt := range req.Input {
					v := []float64{-1, 0, 0} // the query text
					if m := idRe.FindStringSubmatch(txt); m != nil {
						p, _ := strconv.Atoi(m[1])
						n, _ := strconv.Atoi(m[2])
						v = []float64{float64(p), float64(n), 1}
					}
					vecs[i] = map[string]any{"embedding": v, "index": i}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": vecs})
			}))
			defer embSrv.Close()
			old := embedInst
			embedInst = mustEmbed(t, embSrv.URL, fmt.Sprintf("test%d", limit))
			defer func() { embedInst = old }()

			var wg sync.WaitGroup
			errs := make(chan string, pipelines)
			for p := 0; p < pipelines; p++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					results := make([]SearxngResult, 24)
					for i := range results {
						results[i] = SearxngResult{Title: fmt.Sprintf("t%d-%d", p, i), URL: fmt.Sprintf("https://inflight%d.test/%d/%d", limit, p, i)}
					}
					_, _, embs, qv := embedAndRerank(context.Background(), "q", results)
					if len(qv) == 0 || qv[0] != -1 {
						errs <- fmt.Sprintf("pipeline %d: query vector %v", p, qv)
						return
					}
					for i, r := range results {
						if v := embs[r.URL]; len(v) != 3 || v[0] != float32(p) || v[1] != float32(i) {
							errs <- fmt.Sprintf("pipeline %d doc %d: vector %v out of order", p, i, v)
							return
						}
					}
				}()
			}
			wg.Wait()
			close(errs)
			for e := range errs {
				t.Error(e)
			}
			if peak == 0 || peak > limit {
				t.Fatalf("peak embed texts in flight = %d, want 1..%d", peak, limit)
			}
		})
	}
}

// TestDedupPool_KeepsSnippetPool: the pool cap after dedup follows the
// configured snippet pool when it is above the old fixed 25.
func TestDedupPool_KeepsSnippetPool(t *testing.T) {
	url, _ := poolServer(t)
	withCEPool(t, url, 16, 30)
	merged := make([]SearxngResult, 40)
	for i := range merged {
		merged[i] = SearxngResult{Title: fmt.Sprintf("distinct title %d zz%d", i, i*7919), URL: fmt.Sprintf("https://h%d.test/p", i)}
	}
	if got := deduplicateAndLimitWithOpts(merged, 2, 8, true); len(got) != 30 {
		t.Fatalf("pool after dedup = %d, want 30 (snippet pool)", len(got))
	}
}
