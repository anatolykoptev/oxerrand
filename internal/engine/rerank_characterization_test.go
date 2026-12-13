package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	kitembed "github.com/anatolykoptev/go-kit/embed"
)

// embedCharServer records every embed request's texts and answers with unit vectors.
func embedCharServer(t *testing.T) (*httptest.Server, func() [][]string) {
	t.Helper()
	var mu sync.Mutex
	var calls [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		calls = append(calls, req.Input)
		mu.Unlock()
		vecs := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			vecs[i] = map[string]any{"embedding": []float64{1, 0, 0}, "index": i}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": vecs})
	}))
	t.Cleanup(srv.Close)
	return srv, func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return append([][]string(nil), calls...)
	}
}

func TestEmbedAndRerankCharacterization(t *testing.T) {
	t.Run("cached snippet embeddings are reused and only new passages are embedded", func(t *testing.T) {
		srv, calls := embedCharServer(t)
		old := embedInst
		embedInst = mustEmbed(t, srv.URL, "test")
		t.Cleanup(func() { embedInst = old })

		const cachedURL, freshURL = "https://char-cached.example.com/a", "https://char-fresh.example.com/b"
		snippetEmbedCache.Store(cachedURL, []float32{1, 0, 0})
		t.Cleanup(func() { snippetEmbedCache.Delete(cachedURL); snippetEmbedCache.Delete(freshURL) })

		results := []SearxngResult{
			{Title: "Cached", URL: cachedURL, Content: "c"},
			{Title: "Fresh", URL: freshURL, Content: "f"},
		}
		scored, decision, embs, qv := embedAndRerank(context.Background(), "char query", results)
		if len(scored) != 2 || qv == nil || len(embs) != 2 || decision.Reason == "no-embedder" {
			t.Fatalf("scored=%d qv=%v embs=%d decision=%+v", len(scored), qv, len(embs), decision)
		}
		got := calls()
		if len(got) != 1 || len(got[0]) != 2 {
			t.Fatalf("embed calls = %v, want one call with query + 1 fresh passage", got)
		}
		if !strings.HasPrefix(got[0][0], kitembed.E5QueryPrefix) || !strings.HasPrefix(got[0][1], kitembed.E5PassagePrefix+"Fresh f") {
			t.Fatalf("texts = %q", got[0])
		}
		if _, ok := snippetEmbedCache.Load(freshURL); !ok {
			t.Fatal("fresh embedding was not stored in the snippet cache")
		}
	})
	t.Run("long unicode snippets are cut to 400 runes", func(t *testing.T) {
		srv, calls := embedCharServer(t)
		old := embedInst
		embedInst = mustEmbed(t, srv.URL, "test")
		t.Cleanup(func() { embedInst = old })

		const u = "https://char-long.example.com/x"
		t.Cleanup(func() { snippetEmbedCache.Delete(u) })
		results := []SearxngResult{{Title: "T", URL: u, Content: strings.Repeat("ж", 1000)}}
		embedAndRerank(context.Background(), "q", results)
		got := calls()
		if len(got) != 1 || len(got[0]) != 2 {
			t.Fatalf("calls = %v", got)
		}
		passage := strings.TrimPrefix(got[0][1], kitembed.E5PassagePrefix)
		if n := utf8.RuneCountInString(passage); n != 400 || !utf8.ValidString(passage) {
			t.Fatalf("passage runes = %d valid=%v", n, utf8.ValidString(passage))
		}
	})
}
