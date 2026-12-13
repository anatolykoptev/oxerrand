package engine

// ox_guard_proxy_test.go — tests for the F1 guard proxy and the
// fetcherProxy.FetchBody fallback chain (previously untested).
//
// Falsification contract:
//   (1) TestFetchBody_FallbackChain_GuardedByOxBreaker: remove the guard proxy
//       wiring (point WithOxBrowser at the real URL directly) → the breaker is
//       bypassed, oxBrowserSrv is hit but the breaker pool has no entry for the
//       target domain → the breaker-saw-the-call assertion RED.
//   (2) TestOxGuardProxy_BreakerFastFail: remove the oxExecute wrapping in the
//       proxy handle → the 4th call hits the server instead of being fast-failed
//       → serverHits > 3 → RED.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-kit/breaker"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

// TestFetchBody_FallbackChain_GuardedByOxBreaker verifies that when the primary
// fetch fails (403), go-engine's tryFallbacks POSTs to /fetch-smart via the guard
// proxy, which forwards through oxExecute — so the breaker pool has an entry for
// the target domain after the call. This is the first test that exercises
// fetcherProxy.FetchBody's fallback chain at all.
//
// Falsification: point WithOxBrowser at the real ox-browser URL directly (skip
// the guard proxy) → oxExecute is never called → the breaker pool Snapshot has
// no entry for the target domain → RED. The previous version of this test used
// Get(primaryHost).State() which MINTS a fresh Closed breaker on call — so it
// passed even with the guard proxy bypassed (vacuous). The snapshot check does
// not mint: it only sees entries oxExecute actually created.
func TestFetchBody_FallbackChain_GuardedByOxBreaker(t *testing.T) {
	// Primary server returns 403 → triggers the /fetch-smart fallback.
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer primarySrv.Close()

	// Real ox-browser server returns 200 with body.
	var oxHits atomic.Int32
	oxBrowserSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oxHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200,
			"body":   "<html><body>fallback content</body></html>",
			"method": "GET",
		})
	}))
	defer oxBrowserSrv.Close()

	// Set up oxCirc + metrics for the guard proxy.
	origCirc := oxCirc
	origReg := reg
	origCfg := cfg
	t.Cleanup(func() {
		oxCirc = origCirc
		reg = origReg
		cfg = origCfg
	})
	reg = kitmetrics.NewRegistry()
	cfg.OxBrowserURL = oxBrowserSrv.URL
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

	// Start the guard proxy pointing to the real ox-browser.
	gp := startOxGuardProxy(oxBrowserSrv.URL)
	if gp == nil {
		t.Fatal("startOxGuardProxy returned nil")
	}
	t.Cleanup(func() { gp.close() })

	// Create a fetcherProxy with the guard proxy URL, no proxy pool, no
	// directFirst — so the primary path is fetchViaHTTP (plain GET).
	origProxy := fetcherProxy
	t.Cleanup(func() { fetcherProxy = origProxy })
	// The destination guard refuses loopback, so the primary is reached through
	// a public-looking fixture host that WithTestNetwork routes to primarySrv.
	fetcherProxy = fetch.New(
		fetch.WithTimeout(10*time.Second),
		fetch.WithOxBrowser("http://"+gp.addr),
		fetch.WithTestNetwork(t, primarySrv.Listener.Addr().String()),
	)

	body, err := fetcherProxy.FetchBody(context.Background(), "http://"+fixtureHost+"/")
	if err != nil {
		t.Fatalf("FetchBody fallback failed: %v", err)
	}
	if !strings.Contains(string(body), "fallback content") {
		t.Fatalf("expected fallback content in body, got %q", string(body))
	}
	if oxHits.Load() != 1 {
		t.Fatalf("ox-browser server must be hit exactly once via the guard proxy; got %d", oxHits.Load())
	}

	// The guard proxy must have routed through oxExecute — the breaker pool
	// Snapshot (which does NOT mint entries) must contain the primary server's
	// host. If the guard proxy was bypassed (WithOxBrowser pointed directly at
	// the real URL), oxExecute was never called and the pool has no entry.
	primaryHost := hostFromURL(t, "http://"+fixtureHost+"/")
	rlSnap := oxCirc.rl.Snapshot()
	if _, ok := rlSnap[primaryHost]; !ok {
		t.Fatalf("breaker pool must have an entry for %s after the fallback — "+
			"guard proxy bypassed oxExecute (F1 regression). Pool keys: %v",
			primaryHost, keysOf(rlSnap))
	}
	transSnap := oxCirc.trans.Snapshot()
	if _, ok := transSnap[primaryHost]; !ok {
		t.Fatalf("transport breaker pool must have an entry for %s after the fallback — "+
			"guard proxy bypassed oxExecute (F1 regression). Pool keys: %v",
			primaryHost, keysOf(transSnap))
	}
}

// TestOxGuardProxy_BreakerFastFail verifies the guard proxy's breaker actually
// fast-fails after enough consecutive 429s from the real ox-browser — proving
// the guard is real, not just a pass-through.
//
// Mutation: remove the oxExecute wrapping in the proxy handle → the breaker
// never sees the 429s → the 4th call hits the server → serverHits > 3 → RED.
func TestOxGuardProxy_BreakerFastFail(t *testing.T) {
	var serverHits atomic.Int32
	oxBrowserSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// ox-browser service itself returns 429 (rate-limiting us).
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"error":"rate limited"}`)
	}))
	defer oxBrowserSrv.Close()

	origCirc := oxCirc
	origCfg := cfg
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
	})
	cfg.OxBrowserURL = oxBrowserSrv.URL
	// threshold 3 so the breaker trips after 3 consecutive 429s.
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, nil, 0, 0)

	gp := startOxGuardProxy(oxBrowserSrv.URL)
	if gp == nil {
		t.Fatal("startOxGuardProxy returned nil")
	}
	t.Cleanup(func() { gp.close() })

	// Call the proxy directly 4 times. The first 3 hit the real ox-browser
	// (429 → trips the RL breaker); the 4th must be fast-failed by the breaker
	// WITHOUT hitting the server.
	client := &http.Client{Timeout: 10 * time.Second}
	targetURL := "https://example.com/page"
	for i := 0; i < 4; i++ {
		reqBody := fmt.Sprintf(`{"url":%q}`, targetURL)
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
			"http://"+gp.addr+"/fetch-smart", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		resp.Body.Close()
	}

	hits := serverHits.Load()
	if hits > 3 {
		t.Fatalf("guard proxy breaker must fast-fail the 4th call; server was hit %d times "+
			"(>3 means the guard proxy bypassed oxExecute — F1 regression)", hits)
	}
	if hits == 0 {
		t.Fatal("guard proxy must forward the first calls to the real ox-browser; got 0 hits")
	}
}

// TestOxGuardProxy_Target429ClassifiedAsRateLimit verifies that a target-engine
// 429 arriving inside the /fetch-smart JSON body (HTTP 200 from ox-browser with
// status:429 in the JSON) is classified as rate-limit — not recorded as success
// on the breaker. ox-browser /fetch-smart returns HTTP 200 for the service
// itself; the target page's status is in the JSON "status" field. Without the
// body-status inspection, a target 429 records success and the breaker never
// trips (NEW LOW from re-review).
//
// Mutation: remove the body-status classification block → the breaker records
// success for the target 429 → after 3 calls the breaker is still Closed →
// the 4th call hits the server → serverHits == 4 > 3 → RED.
func TestOxGuardProxy_Target429ClassifiedAsRateLimit(t *testing.T) {
	var serverHits atomic.Int32
	oxBrowserSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// ox-browser service returns HTTP 200; the TARGET engine's 429 is in
		// the JSON "status" field — this is what /fetch-smart does.
		_, _ = w.Write([]byte(`{"body":"","status":429,"method":"GET"}`))
	}))
	defer oxBrowserSrv.Close()

	origCirc := oxCirc
	origCfg := cfg
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
	})
	cfg.OxBrowserURL = oxBrowserSrv.URL
	// threshold 3 so the RL breaker trips after 3 consecutive target 429s.
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, nil, 0, 0)

	gp := startOxGuardProxy(oxBrowserSrv.URL)
	if gp == nil {
		t.Fatal("startOxGuardProxy returned nil")
	}
	t.Cleanup(func() { gp.close() })

	client := &http.Client{Timeout: 10 * time.Second}
	targetURL := "https://example.com/page"
	for i := 0; i < 4; i++ {
		reqBody := fmt.Sprintf(`{"url":%q}`, targetURL)
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
			"http://"+gp.addr+"/fetch-smart", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		resp.Body.Close()
	}

	hits := serverHits.Load()
	if hits > 3 {
		t.Fatalf("target 429 via /fetch-smart must classify as rate-limit and trip the breaker; "+
			"server was hit %d times (>3 means the body-status 429 was not classified — "+
			"NEW LOW regression)", hits)
	}
	if hits == 0 {
		t.Fatal("guard proxy must forward the first calls to the real ox-browser; got 0 hits")
	}

	// The RL breaker for the target domain must be Open (target 429s tripped it).
	targetHost := "example.com"
	snap := oxCirc.rl.Snapshot()
	b, ok := snap[targetHost]
	if !ok {
		t.Fatalf("RL breaker pool must have an entry for %s — "+
			"target 429 was not classified as rate-limit", targetHost)
	}
	if b.State() != breaker.StateOpen {
		t.Fatalf("RL breaker for %s must be Open after 3 target 429s; got %s — "+
			"target 429 in /fetch-smart JSON body was not classified as rate-limit",
			targetHost, b.State())
	}
}

// hostFromURL extracts the host from a URL for breaker key comparison.
func hostFromURL(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse %s: %v", rawURL, err)
	}
	return u.Host
}
