package engine

// ox_circuit_test.go — RED-then-GREEN tests for the per-engine 429-aware breaker
// (go-kit/breaker) and human-like pacing (go-kit/pacing.KeyedPacer, the canonical
// per-key pacing primitive) guarding every ox-browser outbound call.
//
// Falsification contract (each test names the mutation that turns it RED):
//   (1) TestOxBreaker_Keyed_EngineA429DoesNotOpenEngineB: make the pool single-keyed
//       (constant key) → B fast-fails on A's open circuit → RED.
//   (2) TestOxBreaker_429CooldownLongerThanTransport: collapse the two cooldowns to
//       the same value → RL recovery == trans recovery → RED.
//   (3) TestOxBreaker_RejectedRequestSkipsPacing: swap to pace-before-breaker →
//       rejected request waits the pacing delay → elapsed assertion RED.
//   (4) TestOxPacer_CancelledContextReturnsPromptly: replace pacer.Wait with a
//       ctx-blind time.Sleep → returns after full delay → elapsed assertion RED.
//   (5) TestSearchViaOxBrowser_FailuresVisible: revert searchViaOxBrowser to call
//       fetchViaOxBrowserFetch directly (bypassing oxExecute) → no metric, breaker
//       never trips → RED.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/go-kit/breaker"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

// withTestOxCircuit installs a fresh oxCircuit with the given breaker cooldowns
// and pacer specs for the duration of the test, restoring the prior value on
// cleanup. threshold is the consecutive-fail trip count; rlOpen/transOpen are the
// rate-limit and transport cooldowns; specs maps target-domain -> pacing spec.
func withTestOxCircuit(t *testing.T, rlOpen, transOpen time.Duration, threshold uint32,
	specs map[string]PaceSpec, defMin, defJitter time.Duration) {
	t.Helper()
	orig := oxCirc
	t.Cleanup(func() { oxCirc = orig })
	pacer := newOxPacerRegistry(specs, defMin, defJitter)
	oxCirc = newOxCircuit(rlOpen, transOpen, threshold, pacer, true)
}

// tripBreaker records `count` consecutive failures on the named breaker pool for
// the given domain, bypassing pacing so test setup is fast.
func tripBreaker(t *testing.T, pool breakerPool, domain string, count int) {
	t.Helper()
	b := pool.Get(domain)
	for i := 0; i < count; i++ {
		if !b.Allow() {
			t.Fatalf("tripBreaker: Allow=false at i=%d before reaching threshold", i)
		}
		b.Record(false)
	}
}

// recoverWindow measures how long after tripping the breaker for `domain` takes
// to allow a call again (the open cooldown). Trips directly, then polls Allow at
// 2ms intervals until true or 2s timeout. Returns the elapsed recovery time.
func recoverWindow(t *testing.T, pool breakerPool, domain string, tripCount int) time.Duration {
	t.Helper()
	tripBreaker(t, pool, domain, tripCount)
	if pool.Get(domain).Allow() {
		return 0 // already half-open immediately (cooldown 0) — degenerate
	}
	start := time.Now()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pool.Get(domain).Allow() {
			return time.Since(start)
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("breaker for %s never recovered within 2s", domain)
	return 0
}

// TestOxBreaker_Keyed_EngineA429DoesNotOpenEngineB verifies the breaker is keyed
// per target domain: repeated 429s from engine A open A's rate-limit breaker but
// leave engine B's breaker closed, so a failing engine does not fast-fail a
// healthy one. This is the deliberate behaviour change at the heart of the task.
//
// Mutation: make the pool single-keyed (oxExecute uses a constant key instead of
// the domain) → B's breaker IS A's open breaker → B fast-fails → RED.
func TestOxBreaker_Keyed_EngineA429DoesNotOpenEngineB(t *testing.T) {
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, nil, 0, 0)

	const domainA = "search.brave.com"
	const domainB = "html.duckduckgo.com"
	rlA := oxCirc.rl.Get(domainA)

	// Trip A's rate-limit breaker with 429s.
	for i := 0; i < 3; i++ {
		_, err := oxExecute(context.Background(), "https://search.brave.com/search?q=x",
			func() (string, error) {
				return "", &oxUpstreamStatusError{Status: 429, URL: "https://search.brave.com/search"}
			})
		if err == nil {
			t.Fatalf("call %d: expected 429 error, got nil", i)
		}
	}
	if rlA.State() != breaker.StateOpen {
		t.Fatalf("engine A RL breaker must be Open after 3x429; got %s", rlA.State())
	}

	// Engine B must still be allowed (closed).
	bRL := oxCirc.rl.Get(domainB)
	bT := oxCirc.trans.Get(domainB)
	if bRL.State() != breaker.StateClosed {
		t.Fatalf("engine B RL breaker must stay Closed when A is failing; got %s", bRL.State())
	}
	if bT.State() != breaker.StateClosed {
		t.Fatalf("engine B transport breaker must stay Closed; got %s", bT.State())
	}

	// A real call to B through oxExecute must proceed (not fast-fail).
	called := false
	_, err := oxExecute(context.Background(), "https://html.duckduckgo.com/html/?q=y",
		func() (string, error) { called = true; return "ok", nil })
	if err != nil {
		t.Fatalf("engine B call must succeed while A is open; got err=%v", err)
	}
	if !called {
		t.Fatal("engine B fn was not invoked — breaker for B was incorrectly fast-failing (pool not keyed by domain)")
	}
}

// TestOxBreaker_429CooldownLongerThanTransport verifies a 429 (engine refusing us)
// produces a longer cooldown than a transport timeout (service slow). Both
// cooldowns are derived from breaker.Options.
//
// Mutation: collapse both cooldowns to the same value → rlWindow == transWindow →
// the `rlWindow > transWindow` assertion RED.
func TestOxBreaker_429CooldownLongerThanTransport(t *testing.T) {
	withTestOxCircuit(t, 180*time.Millisecond, 40*time.Millisecond, 3, nil, 0, 0)

	const domainRL = "search.brave.com"
	const domainT = "html.duckduckgo.com"

	rlWindow := recoverWindow(t, oxCirc.rl, domainRL, 3)
	transWindow := recoverWindow(t, oxCirc.trans, domainT, 3)

	if rlWindow <= transWindow {
		t.Fatalf("429 cooldown (%v) must be longer than transport cooldown (%v); "+
			"collapsing the two cooldowns makes this fail", rlWindow, transWindow)
	}
}

// TestOxBreaker_RejectedRequestSkipsPacing verifies a request the breaker rejects
// returns without waiting out the pacing delay — the breaker gate runs BEFORE
// pacing, so a fast-fail does not pay the human-pace tax.
//
// Mutation: swap oxExecute to pace before the breaker gate → the rejected request
// waits the 400ms pacing delay → elapsed assertion RED.
func TestOxBreaker_RejectedRequestSkipsPacing(t *testing.T) {
	const domain = "search.brave.com"
	specs := map[string]PaceSpec{domain: {Min: 400 * time.Millisecond, Jitter: 0}}
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, specs, 0, 0)

	// Prime the pacer with one immediate call (KeyedPacer allows the first
	// request for a domain instantly and arms nextAllowed=now+400ms). Without
	// this, the paced wait is never exercised and a pace-before-breaker mutation
	// would still return instantly — the test would not catch it.
	if _, err := oxExecute(context.Background(), "https://search.brave.com/search?q=prime",
		func() (string, error) { return "ok", nil }); err != nil {
		t.Fatalf("prime call: %v", err)
	}

	// Trip the RL breaker directly (fast, no pacing).
	tripBreaker(t, oxCirc.rl, domain, 3)

	start := time.Now()
	_, err := oxExecute(context.Background(), "https://search.brave.com/search?q=x",
		func() (string, error) { t.Fatal("fn must not run when breaker open"); return "", nil })
	elapsed := time.Since(start)

	if !errors.Is(err, breaker.ErrOpen) {
		t.Fatalf("expected breaker.ErrOpen, got %v", err)
	}
	if elapsed > 150*time.Millisecond {
		t.Fatalf("rejected request must skip pacing; waited %v (>150ms) — "+
			"breaker gate must run BEFORE pacing", elapsed)
	}
}

// TestOxPacer_CancelledContextReturnsPromptly verifies a caller whose deadline
// expires mid-pace returns promptly rather than sleeping the full delay.
//
// Mutation: replace pacer.Wait(ctx, domain) with a ctx-blind time.Sleep(delay) →
// returns after the full 1s delay → elapsed assertion RED.
func TestOxPacer_CancelledContextReturnsPromptly(t *testing.T) {
	const domain = "search.brave.com"
	specs := map[string]PaceSpec{domain: {Min: 1 * time.Second, Jitter: 0}}
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, specs, 0, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	// Prime the pacer: the first request for a domain is always immediate
	// (KeyedPacer has no prior grant to space against), so arm nextAllowed
	// with a no-op call before the cancelled one. The next call then hits the
	// real paced wait and must honour ctx.
	if err := oxCirc.pacer.Wait(context.Background(), domain); err != nil {
		t.Fatalf("prime pace: %v", err)
	}

	start := time.Now()
	_, err := oxExecute(ctx, "https://search.brave.com/search?q=x",
		func() (string, error) { t.Fatal("fn must not run when pace cancelled"); return "", nil })
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected ctx-cancelled error, got nil")
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("cancelled pace must return promptly; waited %v (>300ms) — "+
			"pacer.Wait must honour context cancellation", elapsed)
	}
}

// TestSearchViaOxBrowser_FailuresVisible verifies searchViaOxBrowser failures are
// observable: the outcome counter moves AND the breaker sees them (after enough
// 429s the breaker opens and the next call fast-fails without hitting the server).
//
// Mutation: revert searchViaOxBrowser to call fetchViaOxBrowserFetch directly
// (bypassing oxExecute) → no metric increment, breaker never trips → server keeps
// getting hit → RED.
func TestSearchViaOxBrowser_FailuresVisible(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/fetch") {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			// ox-browser surfaces the upstream 429 in the JSON status field.
			_, _ = fmt.Fprint(w, `{"body":"","status":429}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	origCfg := cfg
	origHTTP := httpClient
	origCirc := oxCirc
	origReg := reg
	t.Cleanup(func() {
		cfg = origCfg
		httpClient = origHTTP
		oxCirc = origCirc
		reg = origReg
	})

	// In-memory registry (no prom registration) so the outcome counter is
	// observable without a full engine.Init.
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 5 * time.Second}
	cfg.OxBrowserURL = srv.URL
	// Small cooldowns + threshold 3 so the breaker trips within the test and
	// the 4th call fast-fails (proving the breaker saw the 429s).
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, nil, 0, 0)

	// Call searchViaOxBrowser 4 times. The first 3 hit the server (429) and trip
	// the RL breaker for the DDG domain; the 4th must be fast-failed by the
	// breaker WITHOUT hitting the server.
	for i := 0; i < 4; i++ {
		searchViaOxBrowser(context.Background(), "test query", "")
	}

	serverHits := hits.Load()
	if serverHits > 3 {
		t.Fatalf("breaker must fast-fail the 4th call; server was hit %d times "+
			"(>3 means the breaker never saw the 429s — searchViaOxBrowser bypasses oxExecute)", serverHits)
	}
	if serverHits == 0 {
		t.Fatal("searchViaOxBrowser must dispatch /fetch to the server on the first calls; got 0 hits")
	}

	// Outcome counter must have moved (failures visible to monitoring).
	if reg.Value(MetricOxBrowserSearchFail) == 0 {
		t.Fatalf("MetricOxBrowserSearchFail must be incremented on searchViaOxBrowser failures; got 0 — " +
			"searchViaOxBrowser bypasses the outcome counter")
	}
}

// TestOxRead_BreakerPoolBounded verifies that N distinct article hosts through
// /read leave the breaker pool bounded — /read keys by article host (per-host
// isolation) and the pool is LRU-capped (oxBreakerPoolCap). Without the cap,
// breaker.Pool.Get(host) mints a breaker pair per unique host with no eviction,
// leaking on ordinary traffic (thousands of /read hosts over weeks).
//
// Mutation: remove the LRU eviction from boundedBreakerPool.Get → the pool
// grows to N entries → the "pool size <= cap" assertion RED.
func TestOxRead_BreakerPoolBounded(t *testing.T) {
	// Use a small cap so the test can exceed it without 256 HTTP calls.
	origCirc := oxCirc
	origCfg := cfg
	origHTTP := httpClient
	origReg := reg
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
		httpClient = origHTTP
		reg = origReg
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 5 * time.Second}

	// Mock ox-browser /read server — always succeeds.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":   "t",
			"content": "c",
		})
	}))
	defer srv.Close()
	cfg.OxBrowserURL = srv.URL

	// Build a circuit with a small cap (5) so we can exceed it with 10 hosts.
	pacer := newOxPacerRegistry(nil, 0, 0)
	oxCirc = newOxCircuit(30*time.Second, 5*time.Second, 5, pacer, true)
	// Override the cap on both pools + pacer for this test.
	smallCap := 5
	oxCirc.rl = newBoundedBreakerPool(func(domain string) breaker.Options {
		return breaker.Options{Name: "ox-rl:" + domain, FailThreshold: 5, OpenDuration: 30 * time.Second}
	}, smallCap)
	oxCirc.trans = newBoundedBreakerPool(func(domain string) breaker.Options {
		return breaker.Options{Name: "ox-trans:" + domain, FailThreshold: 5, OpenDuration: 5 * time.Second}
	}, smallCap)
	oxCirc.pacer = newOxPacerRegistry(nil, 0, 0)
	oxCirc.pacer.cap = smallCap

	// Call oxReadability with 10 distinct article hosts (2x the cap).
	for i := 0; i < 10; i++ {
		articleURL := fmt.Sprintf("https://article-%d.example.com/page", i)
		_, err := oxReadability(context.Background(), articleURL)
		if err != nil {
			t.Fatalf("oxReadability host %d: unexpected error: %v", i, err)
		}
	}

	// The breaker pool must be bounded — at most `smallCap` entries.
	rlSnap := oxCirc.rl.Snapshot()
	if len(rlSnap) > smallCap {
		t.Fatalf("breaker pool must be bounded at %d entries; got %d — "+
			"F3 regression: LRU eviction is not working", smallCap, len(rlSnap))
	}

	// Pacer registry must also be bounded.
	pacerSnap := oxCirc.pacer.snapshot()
	if len(pacerSnap) > smallCap {
		t.Fatalf("pacer registry must be bounded at %d entries; got %d — "+
			"F3 regression: LRU eviction is not working", smallCap, len(pacerSnap))
	}
}

// TestOxRead_PerHostIsolation verifies that a consistently-failing article host
// does NOT fast-fail /read for a different host — the breaker is keyed per
// article host, not by a single shared constant. This is the blast-radius test
// for the F3 re-review: the first fix round used a single shared "oxread" key,
// which meant one bad host tripped the breaker for ALL hosts.
//
// Mutation: revert oxReadability to key by a single shared constant (e.g.
// "https://oxread/") → host A's breaker IS host B's breaker → B fast-fails → RED.
func TestOxRead_PerHostIsolation(t *testing.T) {
	origCirc := oxCirc
	origCfg := cfg
	origHTTP := httpClient
	origReg := reg
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
		httpClient = origHTTP
		reg = origReg
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 5 * time.Second}

	// Mock ox-browser /read server: returns an error for host A, succeeds for B.
	var hostACalls, hostBCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			URL string `json:"url"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		if strings.Contains(req.URL, "host-a") {
			hostACalls.Add(1)
			// Return a non-200 status to trigger a transport-class failure.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		hostBCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":   "B title",
			"content": "B content",
		})
	}))
	defer srv.Close()
	cfg.OxBrowserURL = srv.URL

	// threshold 3, short cooldowns so the breaker trips within the test.
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, nil, 0, 0)

	// Trip host A's breaker: 3 consecutive failures.
	for i := 0; i < 3; i++ {
		_, _ = oxReadability(context.Background(), "https://host-a.example.com/page")
	}
	if hostACalls.Load() != 3 {
		t.Fatalf("host A: expected 3 server hits before breaker opens; got %d", hostACalls.Load())
	}

	// Host A's breaker must be open (transport failures tripped it).
	rlA := oxCirc.trans.Get("host-a.example.com")
	if rlA.State() != breaker.StateOpen {
		t.Fatalf("host A transport breaker must be Open after 3 failures; got %s", rlA.State())
	}

	// Host B must still succeed — its breaker is separate (per-host keying).
	res, err := oxReadability(context.Background(), "https://host-b.example.com/page")
	if err != nil {
		t.Fatalf("host B must succeed while host A's breaker is open; got err=%v — "+
			"F3 regression: /read is using a shared breaker key (one bad host fast-fails all)", err)
	}
	if res.Content != "B content" {
		t.Fatalf("host B: expected 'B content', got %q", res.Content)
	}
	if res.Title != "B title" {
		t.Fatalf("host B: expected 'B title', got %q", res.Title)
	}

	// Host B's breaker must be Closed (it succeeded).
	rlB := oxCirc.trans.Get("host-b.example.com")
	if rlB.State() != breaker.StateClosed {
		t.Fatalf("host B transport breaker must stay Closed; got %s — "+
			"F3 regression: shared breaker key", rlB.State())
	}
}

// keysOf returns the map keys for a readable error message.
func keysOf(m map[string]*breaker.Breaker) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestSearchViaOxBrowser_OutcomeCounters verifies that searchViaOxBrowser
// increments the correct outcome counter for each result class: transport
// failure → Fail, empty SERP → Empty, success → Ok. ParseErr is structurally
// separate (two if-blocks, not one) but not triggerable with goquery's lenient
// parser — the empty-SERP subtest proves Empty is distinct from Fail (the
// original F4 conflation) and from ParseErr (the re-review's mirror conflation).
//
// Mutation (empty SERP): change IncrOxBrowserSearchEmpty() to
// IncrOxBrowserSearchFail() → the "empty" subtest sees Fail climb instead of
// Empty → RED.
// Mutation (success): remove IncrOxBrowserSearchOk() → the "ok" subtest sees
// Ok stay at 0 → RED.
func TestSearchViaOxBrowser_OutcomeCounters(t *testing.T) {
	cases := []struct {
		name      string
		body      string // /fetch response body (JSON)
		wantOk    int64
		wantFail  int64
		wantEmpty int64
		wantParse int64
	}{
		{
			name:      "empty SERP increments Empty not Fail/ParseErr",
			body:      `{"body":"<html><body><div>no results found</div></body></html>","status":200}`,
			wantEmpty: 1,
		},
		{
			name:   "success increments Ok",
			body:   `{"body":"<html><body><div class=\"result\"><a class=\"result__a\" href=\"https://example.com\">Title</a><div class=\"result__snippet\">snippet</div></div></body></html>","status":200}`,
			wantOk: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			origCfg := cfg
			origHTTP := httpClient
			origCirc := oxCirc
			origReg := reg
			t.Cleanup(func() {
				cfg = origCfg
				httpClient = origHTTP
				oxCirc = origCirc
				reg = origReg
			})
			reg = kitmetrics.NewRegistry()
			httpClient = &http.Client{Timeout: 5 * time.Second}
			cfg.OxBrowserURL = srv.URL
			withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

			searchViaOxBrowser(context.Background(), "test query", "")

			if v := reg.Value(MetricOxBrowserSearchOk); v != tc.wantOk {
				t.Errorf("Ok: got %d, want %d", v, tc.wantOk)
			}
			if v := reg.Value(MetricOxBrowserSearchFail); v != tc.wantFail {
				t.Errorf("Fail: got %d, want %d", v, tc.wantFail)
			}
			if v := reg.Value(MetricOxBrowserSearchEmpty); v != tc.wantEmpty {
				t.Errorf("Empty: got %d, want %d", v, tc.wantEmpty)
			}
			if v := reg.Value(MetricOxBrowserSearchParseErr); v != tc.wantParse {
				t.Errorf("ParseErr: got %d, want %d", v, tc.wantParse)
			}
		})
	}
}

// TestInitOxCircuit_WarnOnNonDefaultInertVars verifies that initOxCircuit emits
// slog.Warn when a previously-inert env var (OX_FETCH_CIRCUIT_THRESHOLD,
// OX_FETCH_CIRCUIT_OPEN_SECS) resolves to a non-default value — the meaning
// silently changed across this deploy (finding F8).
//
// Mutation: remove the slog.Warn call for THRESHOLD → the "threshold" subtest
// sees no warning → RED.
// Mutation: remove the slog.Warn call for OPEN_SECS → the "open_secs" subtest
// sees no warning → RED.
func TestInitOxCircuit_WarnOnNonDefaultInertVars(t *testing.T) {
	cases := []struct {
		name      string
		threshold int
		openSecs  int
		wantWarn  string
	}{
		{
			name:      "non-default threshold warns",
			threshold: 1,
			openSecs:  0, // default → no warn for this one
			wantWarn:  "OX_FETCH_CIRCUIT_THRESHOLD",
		},
		{
			name:      "non-default open_secs warns",
			threshold: 0, // default → no warn for this one
			openSecs:  10,
			wantWarn:  "OX_FETCH_CIRCUIT_OPEN_SECS",
		},
		{
			name:      "default values do NOT warn",
			threshold: 0,
			openSecs:  0,
			wantWarn:  "", // no warning expected
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origCfg := cfg
			origCirc := oxCirc
			t.Cleanup(func() {
				cfg = origCfg
				oxCirc = origCirc
			})
			cfg = Config{
				OxFetchCircuitEnabled:       true,
				OxFetchCircuitThreshold:     tc.threshold,
				OxFetchCircuitOpenSecs:      tc.openSecs,
				OxFetchCircuitTransOpenSecs: 0,
			}

			// Capture slog output.
			var buf strings.Builder
			origDefault := slog.Default()
			t.Cleanup(func() { slog.SetDefault(origDefault) })
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))

			initOxCircuit()

			output := buf.String()
			if tc.wantWarn == "" {
				if strings.Contains(output, "was inert") {
					t.Fatalf("expected no warning for default values; got: %s", output)
				}
				return
			}
			if !strings.Contains(output, tc.wantWarn) {
				t.Fatalf("expected warning containing %q; got: %s", tc.wantWarn, output)
			}
			if !strings.Contains(output, "was inert") {
				t.Fatalf("expected 'was inert' in warning; got: %s", output)
			}
		})
	}
}
