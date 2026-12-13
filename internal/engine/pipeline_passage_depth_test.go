package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anatolykoptev/go-kit/rerank"
)

// ceServerCap mirrors embedding server RERANK_MAX_INPUT_DOCS: a request with
// more documents is rejected whole with HTTP 400 `documents_too_many`.
const ceServerCap = 32

// newCapEnforcingCEServer is a CE stub that rejects oversized calls like the
// real server and counts the rejections.
func newCapEnforcingCEServer(t *testing.T) (srv *httptest.Server, rejected func() int) {
	t.Helper()
	var mu sync.Mutex
	rej := 0
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Documents []string `json:"documents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		defer mu.Unlock()
		if len(req.Documents) > ceServerCap {
			rej++
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"documents_too_many"}}`))
			return
		}
		results := make([]map[string]any, len(req.Documents))
		for i := range req.Documents {
			results[i] = map[string]any{"index": i, "relevance_score": 0.5}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(srv.Close)
	return srv, func() int { mu.Lock(); defer mu.Unlock(); return rej }
}

// withCEMaxDocs points the global CE client at url with the same max-docs
// the production path would derive from CROSS_ENCODER_MAX_DOCS=maxDocs.
func withCEMaxDocs(t *testing.T, url string, maxDocs int) {
	t.Helper()
	prevClient, prevMax, prevPool := ceClient, cfg.CrossEncoderMaxDocs, cfg.CrossEncoderSnippetPool
	cfg.CrossEncoderMaxDocs = maxDocs
	cfg.CrossEncoderSnippetPool = maxDocs // one budget for every stage, as before the pool setting
	ceClient = rerank.NewClient(url, rerank.WithModel("t"), rerank.WithTimeout(2*time.Second),
		rerank.WithRetry(rerank.NoRetry), rerank.WithMaxDocs(max(ceMaxDocs(), ceSnippetPool())))
	t.Cleanup(func() { ceClient, cfg.CrossEncoderMaxDocs, cfg.CrossEncoderSnippetPool = prevClient, prevMax, prevPool })
}

func manyDocs(n int) (input []ScoredResult, contents map[string]string, embs map[string][]float32) {
	contents = map[string]string{}
	embs = map[string][]float32{}
	for i := 0; i < n; i++ {
		u := "u" + string(rune('a'+i))
		input = append(input, ScoredResult{SearxngResult: SearxngResult{URL: u}})
		contents[u] = longFiller("word.", 400)
		embs[u] = []float32{1, 0}
	}
	return input, contents, embs
}

// TestPassageDocs_RespectsServerCap: CROSS_ENCODER_MAX_DOCS above what the CE
// server accepts must not produce an oversized call — the server rejects it
// whole (HTTP 400), every score then comes from the doc-vector fallback and
// the real CE never runs.
func TestPassageDocs_RespectsServerCap(t *testing.T) {
	prev := cfg.CrossEncoderMaxDocs
	cfg.CrossEncoderMaxDocs = 40
	t.Cleanup(func() { cfg.CrossEncoderMaxDocs = prev })

	input, contents, _ := manyDocs(20)
	sources := docTexts(input, contents)
	docs, _, stats := passageDocs(input, sources, nil)
	if len(docs) != ceServerCap {
		t.Fatalf("CE call carries %d docs, want %d (server cap)", len(docs), ceServerCap)
	}
	if want := 20*passageChunksPerDoc - ceServerCap; stats.overCap != want {
		t.Fatalf("overCap = %d, want %d", stats.overCap, want)
	}
}

// TestCERerankPassages_OversizedConfigDoesNotFallBack drives the whole stage
// against a server that enforces its cap: with MAX_DOCS=40 the stage must
// still get real scores and passages (no math fallback, no 400).
func TestCERerankPassages_OversizedConfigDoesNotFallBack(t *testing.T) {
	srv, rejected := newCapEnforcingCEServer(t)
	withCEMaxDocs(t, srv.URL, 40)

	input, contents, embs := manyDocs(20)
	_, passages := CERerankPassages(context.Background(), "q", input, contents, []float32{1, 0}, embs)
	if rejected() != 0 {
		t.Fatalf("CE server rejected %d oversized calls", rejected())
	}
	if passages == nil {
		t.Fatal("passages nil: stage fell back to the math reranker")
	}
}

// TestInitCEClient_ClampsMaxDocs: the snippet and fulltext stages hand the
// client every doc and rely on its own MaxDocs cap; an unclamped 40 there is
// an HTTP 400 and a silent math fallback.
func TestInitCEClient_ClampsMaxDocs(t *testing.T) {
	srv, rejected := newCapEnforcingCEServer(t)
	prevClient, prevCfg := ceClient, cfg
	cfg.CrossEncoderEnabled = true
	cfg.CrossEncoderURL = srv.URL
	cfg.CrossEncoderModel = "t"
	cfg.CrossEncoderTimeoutMs = 2000
	cfg.CrossEncoderMaxDocs = 40
	cfg.CrossEncoderCircuitEnabled = false
	t.Cleanup(func() { ceClient, cfg = prevClient, prevCfg })

	initCEClient()
	docs := make([]rerank.Doc, 40)
	for i := range docs {
		docs[i] = rerank.Doc{ID: string(rune('a' + i%26)), Text: "doc"}
	}
	res, err := ceClient.RerankWithResult(context.Background(), "q", docs)
	if err != nil || res == nil {
		t.Fatalf("rerank failed: %v %v", res, err)
	}
	if res.Status != rerank.StatusOk || rejected() != 0 {
		t.Fatalf("40 docs through initCEClient: status=%v rejected=%d (want ok, 0)", res.Status, rejected())
	}
}

func TestCEMaxDocs(t *testing.T) {
	prev := cfg.CrossEncoderMaxDocs
	t.Cleanup(func() { cfg.CrossEncoderMaxDocs = prev })
	for _, tc := range []struct{ in, want int }{
		{0, defaultCEMaxDocs}, {-1, defaultCEMaxDocs}, {16, 16}, {32, 32}, {33, 32}, {50, 32},
	} {
		cfg.CrossEncoderMaxDocs = tc.in
		if got := ceMaxDocs(); got != tc.want {
			t.Errorf("CROSS_ENCODER_MAX_DOCS=%d: ceMaxDocs()=%d, want %d", tc.in, got, tc.want)
		}
	}
}

// TestCERerankPassages_WarnsWhenDocsUnscored: when the call cap leaves docs
// with no scored chunk the stage must say so, not degrade quietly.
func TestCERerankPassages_WarnsWhenDocsUnscored(t *testing.T) {
	srv, _ := newCapEnforcingCEServer(t)
	withCEMaxDocs(t, srv.URL, 3)

	var buf bytes.Buffer
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	input, contents, _ := manyDocs(6)
	CERerankPassages(context.Background(), "q", input, contents, nil, nil)
	log := buf.String()
	if !strings.Contains(log, "docs without a scored chunk") {
		t.Fatalf("no warning for 3 unscored docs; log:\n%s", log)
	}
	if !strings.Contains(log, "docs_unscored=3") {
		t.Fatalf("unscored count missing from log:\n%s", log)
	}
	if !strings.Contains(log, "chunks_over_cap=") {
		t.Fatalf("chunks_over_cap missing from ce_passages log:\n%s", log)
	}
}
