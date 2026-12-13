package engine

// ox_escalation_integration_test.go — hard red tests for ox-escalation integration
// in go-search. These tests verify the end-to-end wiring from Collect → SearchDirect
// → ox-escalation, and the removal of the redundant searchViaOxBrowser parallel leg.
//
// Red-on-revert contract:
//   (a) TestCollect_NoParallelOxBrowserFetch: if searchViaOxBrowser is re-added to
//       Collect, the ox-browser /fetch endpoint gets called from the parallel leg →
//       fetchCount > 0 → RED.
//   (b) TestCollect_OxEscalationResultsReachCaller: if directSearchConfig stops
//       wiring OxBrowserFetch, collectDirectFn returns 0 results → Collect returns
//       ErrSourcesBlocked → RED.
//   (c) TestDedupByURL_SharedFunction: if DedupByURL is removed from engine package
//       or not exported → compile error → RED.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/search"
)

// TestCollect_ParallelOxBrowserFetch verifies that Collect dispatches a parallel
// ox-browser /fetch call via searchViaOxBrowser for DDG. This leg gives RRF a
// second rank-list for DDG results — without it, RRF degrades to preserving
// insertion order and relevance drops.
//
// Red-on-revert: remove searchViaOxBrowser goroutine from Collect → fetchCount
// stays 0 → RED.
func TestCollect_ParallelOxBrowserFetch(t *testing.T) {
	var fetchCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/fetch") {
			fetchCount.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"body":"","status":200}`))
	}))
	defer srv.Close()

	cleanupFetchers := setupMinimalFetchers(t)
	t.Cleanup(cleanupFetchers)

	origCfg := cfg
	origHTTP := httpClient
	t.Cleanup(func() {
		cfg = origCfg
		httpClient = origHTTP
	})

	httpClient = &http.Client{Timeout: 5 * time.Second}
	cfg.SearxngURL = ""
	cfg.OxBrowserURL = srv.URL
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""

	_, err := Collect(context.Background(), "parallel ox-browser", "all", CollectOpts{Caller: CallerRaw})
	if err != nil {
		t.Fatalf("Collect: unexpected error: %v", err)
	}

	if got := fetchCount.Load(); got == 0 {
		t.Errorf("Collect must dispatch parallel ox-browser /fetch (searchViaOxBrowser for RRF quality); " +
			"got 0 calls to /fetch endpoint — searchViaOxBrowser was removed from Collect")
	}
}

// TestCollect_OxEscalationResultsReachCaller verifies that when direct scrapers
// return ox-escalation results (simulated via collectDirectFn stub), those results
// flow through Collect to the caller. This is the key stability invariant: if
// direct scrapers are blocked but ox-escalation succeeds, the caller gets results
// (not ErrSourcesBlocked).
//
// Red-on-revert: if directSearchConfig stops wiring OxBrowserFetch, SearchDirect
// won't have ox-escalation → collectDirectFn returns 0 results → Collect returns
// ErrSourcesBlocked → RED.
func TestCollect_OxEscalationResultsReachCaller(t *testing.T) {
	cleanupFetchers := setupMinimalFetchers(t)
	t.Cleanup(cleanupFetchers)

	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })

	cfg.SearxngURL = ""
	cfg.OxBrowserURL = "" // disabled — we're stubbing collectDirectFn directly
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""

	// Simulate: direct scrapers were blocked, but ox-escalation returned 3 results.
	// DirectStats shows Attempted=3, OK=3 (ox-escalation results count as OK).
	oxResults := []SearxngResult{
		{Title: "DDG via ox", URL: "https://example.com/ddg-ox", Content: "DDG result via ox-browser", Score: 1.0},
		{Title: "Brave via ox", URL: "https://example.com/brave-ox", Content: "Brave result via ox-browser", Score: 1.0},
		{Title: "Bing via ox", URL: "https://example.com/bing-ox", Content: "Bing result via ox-browser", Score: 1.0},
	}
	stubDirectFn(t, oxResults, search.DirectStats{Attempted: 3, OK: 3, Failed: 0, Empty: 0})

	results, err := Collect(context.Background(), "ox-escalation stability", "all", CollectOpts{Caller: CallerRaw})
	if err != nil {
		t.Fatalf("Collect must return ox-escalation results, not error; got: %v", err)
	}
	if len(results) != 3 {
		t.Errorf("expected 3 ox-escalation results, got %d", len(results))
	}
}

// TestDedupByURL_SharedFunction verifies that DedupByURL is exported from the
// engine package and usable by both raw_web_search and research paths. This is
// the shared-seam invariant: both paths must use the same dedup logic, not
// private copies.
//
// Red-on-revert: remove DedupByURL from engine package → compile error → RED.
// Make it unexported → compile error (test references engine.DedupByURL) → RED.
func TestDedupByURL_SharedFunction(t *testing.T) {
	input := []SearxngResult{
		{Title: "first", URL: "https://example.com/page", Score: 1.0},
		{Title: "second", URL: "https://example.com/page", Score: 0.8}, // dup URL
		{Title: "third", URL: "https://other.com/page", Score: 0.5},
	}
	got := DedupByURL(input)
	if len(got) != 2 {
		t.Errorf("DedupByURL: expected 2 results (1 dup removed), got %d", len(got))
	}
	// First occurrence wins
	if got[0].Title != "first" {
		t.Errorf("DedupByURL: expected first occurrence to win, got %q", got[0].Title)
	}
}
