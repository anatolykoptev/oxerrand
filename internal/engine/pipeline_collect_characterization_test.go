package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anatolykoptev/go-engine/search"
)

func collectCharSetup(t *testing.T) {
	t.Helper()
	t.Cleanup(setupMinimalFetchers(t))
	origCfg, origSearx := cfg, searxngInst
	t.Cleanup(func() { cfg, searxngInst = origCfg, origSearx })
	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""
}

func collectURLs(rs []SearxngResult) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.URL)
	}
	return out
}

func TestCollectCharacterization(t *testing.T) {
	t.Run("extra results fuse with direct results", func(t *testing.T) {
		collectCharSetup(t)
		stubDirectFn(t, []SearxngResult{{Title: "Direct", URL: "https://direct.example.com/a", Content: "d"}},
			search.DirectStats{Attempted: 1, OK: 1})
		got, err := Collect(context.Background(), "q", "all", CollectOpts{
			Caller:       CallerRaw,
			ExtraResults: []SearxngResult{{Title: "Extra", URL: "https://extra.example.com/b", Content: "e"}},
		})
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		set := strings.Join(collectURLs(got), ",")
		if len(got) != 2 || !strings.Contains(set, "direct.example.com/a") || !strings.Contains(set, "extra.example.com/b") {
			t.Fatalf("urls = %v", collectURLs(got))
		}
	})
	t.Run("extras alone satisfy an all-blocked direct leg", func(t *testing.T) {
		collectCharSetup(t)
		stubDirectFn(t, nil, search.DirectStats{Attempted: 2, Failed: 2})
		got, err := Collect(context.Background(), "q", "all", CollectOpts{
			Caller:       CallerRaw,
			ExtraResults: []SearxngResult{{Title: "Extra", URL: "https://extra.example.com/b", Content: "e"}},
		})
		if err != nil || len(got) != 1 {
			t.Fatalf("got=%v err=%v", collectURLs(got), err)
		}
	})
	t.Run("healthy zero-hit is not an error", func(t *testing.T) {
		collectCharSetup(t)
		stubDirectFn(t, nil, search.DirectStats{Attempted: 2, OK: 2})
		got, err := Collect(context.Background(), "q", "all", CollectOpts{Caller: CallerRaw})
		if err != nil || len(got) != 0 {
			t.Fatalf("got=%v err=%v", collectURLs(got), err)
		}
	})
	t.Run("no attempted legs and no error is a quiet empty result", func(t *testing.T) {
		collectCharSetup(t)
		stubDirectFn(t, nil, search.DirectStats{})
		got, err := Collect(context.Background(), "q", "all", CollectOpts{Caller: CallerRaw})
		if err != nil || len(got) != 0 {
			t.Fatalf("got=%v err=%v", collectURLs(got), err)
		}
	})
	t.Run("searxng error with nothing else is wrapped as search failed", func(t *testing.T) {
		collectCharSetup(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		cfg.SearxngURL = srv.URL
		searxngInst = search.NewSearXNG(srv.URL)
		stubDirectFn(t, nil, search.DirectStats{})
		_, err := Collect(context.Background(), "q", "all", CollectOpts{
			Caller:  CallerRaw,
			Queries: []SearchQuery{{Query: "q"}},
		})
		if err == nil || !strings.HasPrefix(err.Error(), "search failed: ") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("brave escalation is skipped when the cap check fails closed", func(t *testing.T) {
		collectCharSetup(t)
		cfg.DirectBraveAPI = true
		cfg.BraveAPIKey = "test-key-not-used"
		cfg.BraveEscalateThreshold = 3
		stubDirectFn(t, []SearxngResult{{Title: "Direct", URL: "https://direct.example.com/a", Content: "d"}},
			search.DirectStats{Attempted: 1, OK: 1})
		got, err := Collect(context.Background(), "q", "all", CollectOpts{Caller: CallerRaw})
		if err != nil || len(got) != 1 {
			t.Fatalf("got=%v err=%v", collectURLs(got), err)
		}
	})
}
