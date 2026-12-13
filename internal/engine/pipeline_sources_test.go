package engine

// pipeline_sources_test.go — TDD tests for the narrow Collect function and CollectOpts type.
//
// (a) TestCollect_NoEmbedderInvoked: spy embedder proves Collect never touches
//     the embed layer. Falsification: insert any embedder call into Collect → spy
//     fires → RED.
// (b) TestCollect_AcceptsCollectOpts_DecoupledFromPipelineOpts: calling Collect
//     with CollectOpts compiles. If the signature reverts to PipelineOpts the
//     struct literal CollectOpts{} won't satisfy the parameter type → compile RED.
// (c) TestCallerKind_Values: raw/research constants are distinct.
// (d) TestCollect_OxBrowserLegPresent: ox-browser leg dispatches when OX_BROWSER_URL
//     is configured. RED if the ox-browser goroutine is removed from Collect.
// (e) TestCollect_AllDirectLegsBlocked_ReturnsError: DirectStats Attempted>0 && OK==0
//     makes Collect return a non-nil error (closes the dormant-Degraded gap).
//     RED if the guard is reverted in pipeline_sources.go.
// (f) TestCollect_SomeLegsOK_NoError: Attempted>0 && OK>0 → Collect returns nil
//     error (existing results still flow through).
//
// Falsification contract:
//   (a) Remove Collect → compile error = RED.
//       Change Collect to call Embed or EmbedQuery → spy fires = RED.
//   (b) Change Collect param to PipelineOpts → CollectOpts{} arg mismatch = RED.
//   (c) Make CallerRaw == CallerResearch → assertion fails = RED.
//   (d) Remove searchViaOxBrowser call from Collect → server never called → RED.
//   (e) Remove stats.Attempted>0&&stats.OK==0 guard → error not returned → RED.
//   (f) Guard fires on OK>0 → results dropped, err returned → RED.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-engine/search"
)

// spyEmbedder is a test-only embed.Embedder that records whether Embed or
// EmbedQuery were ever called. It satisfies the embed.Embedder interface (4 methods).
type spyEmbedder struct {
	embedCalled      bool
	embedQueryCalled bool
}

func (s *spyEmbedder) Embed(_ context.Context, _ []string) ([][]float32, error) {
	s.embedCalled = true
	return nil, nil
}

func (s *spyEmbedder) EmbedQuery(_ context.Context, _ string) ([]float32, error) {
	s.embedQueryCalled = true
	return nil, nil
}

func (s *spyEmbedder) Dimension() int { return 384 }
func (s *spyEmbedder) Close() error   { return nil }

// setupMinimalFetchers wires package-level fetchers so that directSearchConfig
// does not panic. fetcherDirect without WithDirectFirst → DirectClient()==nil →
// SearchDirect returns nil immediately (no network). fetcherProxy without a pool
// → BrowserClient()==nil → same nil fallback path.
// Returns a cleanup that restores the originals.
func setupMinimalFetchers(t *testing.T) func() {
	t.Helper()
	origDirect := fetcherDirect
	origProxy := fetcherProxy
	fetcherDirect = fetch.New(fetch.WithTimeout(5 * time.Second))
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))
	return func() {
		fetcherDirect = origDirect
		fetcherProxy = origProxy
	}
}

// TestCollect_NoEmbedderInvoked verifies that the source-collection stage (Collect)
// never invokes the embedder. Embedding belongs to the rerank stage, not retrieval.
//
// Setup: all network sources disabled (SearXNG URL empty, BraveAPI off, direct
// scrapers produce no-ops via nil Browser), ExtraResults pre-seeded so Collect
// has something to return. A spy embedder is installed in embedInst.
//
// If Collect calls Embed or EmbedQuery at any point the spy fires and the
// test fails → RED on revert.
func TestCollect_NoEmbedderInvoked(t *testing.T) {
	cleanupFetchers := setupMinimalFetchers(t)
	t.Cleanup(cleanupFetchers)

	// Capture and restore config + embedder.
	origCfg := cfg
	origEmbed := embedInst
	t.Cleanup(func() {
		cfg = origCfg
		embedInst = origEmbed
	})

	// Disable all network sources so no HTTP calls are made.
	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""

	// Install spy — if Collect calls the embedder, test fails.
	spy := &spyEmbedder{}
	embedInst = spy

	// Pre-seed one ExtraResult so Collect produces non-empty output
	// without hitting any network source.
	extraResults := []SearxngResult{
		{URL: "https://example.com/1", Title: "Extra result"},
	}

	ctx := context.Background()
	results, err := Collect(ctx, "test query", "all", CollectOpts{
		ExtraResults: extraResults,
		Caller:       CallerResearch,
	})

	if err != nil {
		t.Fatalf("Collect: unexpected error: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("Collect: expected at least one result from ExtraResults, got none")
	}
	if spy.embedCalled {
		t.Fatal("Collect must not call Embed; spy detected an Embed() invocation")
	}
	if spy.embedQueryCalled {
		t.Fatal("Collect must not call EmbedQuery; spy detected an EmbedQuery() invocation")
	}
}

// TestCollect_AcceptsCollectOpts_DecoupledFromPipelineOpts confirms that Collect
// accepts CollectOpts (not PipelineOpts). The compile-time check is the RED gate:
// if Collect's parameter type reverts to PipelineOpts, this file will not compile
// when passed CollectOpts{}, and go test will report a compile error = RED.
func TestCollect_AcceptsCollectOpts_DecoupledFromPipelineOpts(t *testing.T) {
	cleanupFetchers := setupMinimalFetchers(t)
	t.Cleanup(cleanupFetchers)

	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })

	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false

	opts := CollectOpts{
		Queries:      []SearchQuery{{Query: "decoupling test"}},
		TimeRange:    "month",
		ExtraResults: []SearxngResult{{URL: "https://example.com", Title: "Test"}},
		Caller:       CallerRaw,
	}

	// Call Collect with CollectOpts — if the parameter type were PipelineOpts
	// this would not compile (different struct types). Reaching here = GREEN.
	_, err := Collect(context.Background(), "decoupling test", "all", opts)
	if err != nil {
		t.Fatalf("Collect: unexpected error: %v", err)
	}
}

// TestCollect_OxBrowserLegPresent is a fitness guard for the ox-browser parallel
// DDG source leg inside Collect. Invariant: when OX_BROWSER_URL is configured,
// Collect dispatches a POST /fetch request to that endpoint via searchViaOxBrowser.
// This leg gives RRF a second rank-list for DDG results — without it, RRF degrades
// to preserving insertion order and relevance drops.
//
// Red-on-revert: remove the searchViaOxBrowser goroutine from Collect → server
// never called → RED.
func TestCollect_OxBrowserLegPresent(t *testing.T) {
	var serverCalled bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/fetch") && r.Method == http.MethodPost {
			serverCalled = true
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"body":"","status":200}`)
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

	_, err := Collect(context.Background(), "ox-browser fitness guard", "all", CollectOpts{
		Caller: CallerRaw,
	})
	if err != nil {
		t.Fatalf("Collect: unexpected error: %v", err)
	}
	if !serverCalled {
		t.Fatal("ox-browser leg absent: Collect did not dispatch POST /fetch to OX_BROWSER_URL; " +
			"the searchViaOxBrowser parallel leg was removed from Collect")
	}
}

// TestCallerKind_Values verifies that CallerRaw and CallerResearch are distinct
// values. If they are accidentally made equal, routing logic built on CallerKind
// becomes a no-op.
// Falsification: setting CallerRaw = CallerResearch → assertion fails → RED.
func TestCallerKind_Values(t *testing.T) {
	if CallerRaw == CallerResearch {
		t.Fatalf("CallerRaw(%d) and CallerResearch(%d) must be distinct CallerKind values",
			CallerRaw, CallerResearch)
	}
}

// stubDirectFn replaces collectDirectFn for a test and restores on cleanup.
func stubDirectFn(t *testing.T, results []SearxngResult, stats search.DirectStats) {
	t.Helper()
	orig := collectDirectFn
	t.Cleanup(func() { collectDirectFn = orig })
	collectDirectFn = func(_ context.Context, _, _, _ string) ([]SearxngResult, search.DirectStats) {
		return results, stats
	}
}

// TestCollect_AllDirectLegsBlocked_ReturnsError is the key falsification guard for the
// dormant-Degraded gap fix (go-engine v1.50.0 DirectStats). When every enabled direct
// leg is blocked (Attempted>0 && OK==0) and no other source (SearXNG / ExtraResults /
// ox-browser) returns anything, Collect must return a non-nil error so the caller can
// set Degraded=true + DegradeReasonSourcesFailed.
//
// Red-on-revert: remove the `dr.stats.Attempted > 0 && dr.stats.OK == 0` guard from
// pipeline_sources.go → Collect returns (nil, nil) → err == nil assertion fails → RED.
func TestCollect_AllDirectLegsBlocked_ReturnsError(t *testing.T) {
	cleanupFetchers := setupMinimalFetchers(t)
	t.Cleanup(cleanupFetchers)

	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })

	// All network sources off except the direct seam we control.
	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""

	// Inject: 2 legs attempted, 0 returned results (all blocked/failed).
	stubDirectFn(t, nil, search.DirectStats{Attempted: 2, OK: 0, Failed: 2, Empty: 0})

	_, err := Collect(context.Background(), "censored query", "all", CollectOpts{Caller: CallerRaw})
	if err == nil {
		t.Fatal("all-legs-blocked (Attempted=2, OK=0) must return a non-nil error; got nil — " +
			"revert of the DirectStats guard in pipeline_sources.go would cause this")
	}
}

// TestCollect_AllEmpty_NoFailed_IsAlsoBlocked pins the all-Empty semantics for the
// Attempted>0 && OK==0 guard: when every direct leg returned zero results with no hard
// failure (Empty>0, Failed==0), the guard still fires — SERP-level "empty" on broad-web
// scrapers is empirically a soft-block (censorship / anti-bot redirect), NOT a genuine
// zero-matching query.
//
// A real zero-match query would have OK>0 (the scraper successfully fetched the SERP page
// and found nothing for the query terms). When every scraper returns empty AND failed==0,
// the scrapers hit an invisible wall — the SERP returned but had no parseable results.
//
// INTENTIONAL: do NOT change this to require Failed>0 to trigger degraded. If you do,
// soft-blocks regress silently to healthy-zero responses and the monitoring gap reopens.
//
// Red-on-revert: change the guard from `OK==0` to `Failed>0 && OK==0` → Empty fan-outs
// no longer return ErrSourcesBlocked → this test gets nil → assertion fails → RED.
func TestCollect_AllEmpty_NoFailed_IsAlsoBlocked(t *testing.T) {
	cleanupFetchers := setupMinimalFetchers(t)
	t.Cleanup(cleanupFetchers)

	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })

	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""

	// 3 legs attempted, all returned empty pages (no hard failure). SERP-level soft-block.
	stubDirectFn(t, nil, search.DirectStats{Attempted: 3, OK: 0, Failed: 0, Empty: 3})

	_, err := Collect(context.Background(), "soft-blocked empty-serp query", "all", CollectOpts{Caller: CallerRaw})
	if err == nil {
		t.Fatal("all-Empty fan-out (Attempted=3, OK=0, Failed=0, Empty=3) must return a non-nil error — " +
			"on broad-web SERP scrapers all-Empty is a soft-block and must degrade; " +
			"do NOT change this to require Failed>0 or the soft-block monitoring gap reopens")
	}
	if !errors.Is(err, ErrSourcesBlocked) {
		t.Fatalf("error must wrap ErrSourcesBlocked; got %v", err)
	}
}

// TestCollect_SomeLegsOK_NoError verifies the complementary case: when at least one
// direct leg returned a usable result (OK>0), Collect must NOT return an error even
// if others failed. Prevents the guard from triggering on partially-healthy fan-outs.
//
// Red-on-revert: change the guard to `OK == 0` without the `Attempted > 0` check, or
// trigger on OK < Attempted → partially-healthy fan-outs start erroring → RED.
func TestCollect_SomeLegsOK_NoError(t *testing.T) {
	cleanupFetchers := setupMinimalFetchers(t)
	t.Cleanup(cleanupFetchers)

	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })

	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""

	// One leg succeeded (OK=1), one failed — partial success, not a failure.
	hit := SearxngResult{URL: "https://example.com/hit", Title: "Hit", Score: 0.8}
	stubDirectFn(t, []SearxngResult{hit}, search.DirectStats{Attempted: 2, OK: 1, Failed: 1, Empty: 0})

	results, err := Collect(context.Background(), "partial success query", "all", CollectOpts{Caller: CallerRaw})
	if err != nil {
		t.Fatalf("partial-success fan-out (OK=1) must not error, got %v", err)
	}
	if len(results) == 0 {
		t.Fatal("partial-success fan-out must return the one hit")
	}
}

// TestCollect_LateExtraMergeAndDrop verifies the best-effort contract of
// CollectOpts.LateExtra: a supplement delivered within LateExtraWait merges
// into the fused output, and one that misses the window is dropped while
// Collect returns promptly — the pipeline must never serialize behind a slow
// supplement (the pre-fix bug: <-apiCh blocked RunSearchPipeline on ~2min of
// yt-dlp work, consuming the entire request ctx).
//
// Mutation (RED): remove the `case extra := <-opts.LateExtra` merge → the
// in-window sub-case finds no supplement URL → RED. Remove the timer case →
// the never-delivered sub-case blocks past its 50ms budget → elapsed assert
// RED.
func TestCollect_LateExtraMergeAndDrop(t *testing.T) {
	cleanupFetchers := setupMinimalFetchers(t)
	t.Cleanup(cleanupFetchers)

	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })

	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""

	hasURL := func(results []SearxngResult, want string) bool {
		for _, r := range results {
			if r.URL == want {
				return true
			}
		}
		return false
	}

	// In-window delivery merges into the fused result set.
	early := make(chan []SearxngResult, 1)
	early <- []SearxngResult{{URL: "https://supplement.example/chunk", Title: "supplement"}}
	out, err := Collect(context.Background(), "q", "all", CollectOpts{
		ExtraResults:  []SearxngResult{{URL: "https://web.example/1", Title: "web"}},
		LateExtra:     early,
		LateExtraWait: 5 * time.Second,
		Caller:        CallerResearch,
	})
	if err != nil {
		t.Fatalf("Collect: unexpected error: %v", err)
	}
	if !hasURL(out, "https://supplement.example/chunk") {
		t.Error("in-window supplement must merge into the fused results")
	}

	// Late delivery is dropped AND Collect returns inside the wait window.
	never := make(chan []SearxngResult) // unbuffered, never sent
	start := time.Now()
	out2, err := Collect(context.Background(), "q", "all", CollectOpts{
		ExtraResults:  []SearxngResult{{URL: "https://web.example/1", Title: "web"}},
		LateExtra:     never,
		LateExtraWait: 50 * time.Millisecond,
		Caller:        CallerResearch,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Collect: unexpected error: %v", err)
	}
	if hasURL(out2, "https://supplement.example/chunk") {
		t.Error("late supplement must be dropped")
	}
	if elapsed > 5*time.Second {
		t.Errorf("Collect must return within the wait window, took %v", elapsed)
	}
}
