package engine

// ox_circuit_f2f5_test.go — RED-then-GREEN tests for the round-3 fix findings:
//   F2+F3: class-aware ErrOpen, fallback rule, telemetry
//   F4: silent_downgrade in pace-domain parser
//   F5: guard-proxy timeout invariant
//
// Falsification contract (each test names the mutation that turns it RED):
//   (1) TestOxFetch_RateLimitBreakerOpen_NoWowaFallback: remove the class check
//       (always fall back) → wowa IS hit → RED.
//   (2) TestOxFetch_TransportBreakerOpen_FallbackPaced: remove the pacer.Wait
//       call before /render → wowa hit in <200ms → RED.
//   (3) TestOxCircuit_OnTrip_CounterAndLog: remove the OnTrip hook → counter
//       stays 0 → RED.
//   (4) TestSearchViaOxBrowser_BreakerOpen_NotGenericFail: remove the errors.As
//       check → Fail increments instead of BreakerOpen → RED.
//   (5) TestParseOxFetchPaceDomains_BadValueSkipped: restore atoiSafe → "8s"
//       parses to 0, entry added → RED.
//   (6) TestParseOxFetchPaceDomains_NegativeAndOverflow: restore atoiSafe →
//       negative/overflow accepted → RED.
//   (7) TestOxGuardProxy_BudgetCoversPaceAndForward: remove http.TimeoutHandler
//       wrapping → forward completes, response 200 not 503 → RED.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// --- F2+F3: class-aware ErrOpen, fallback rule ---

// TestOxFetch_RateLimitBreakerOpen_NoWowaFallback verifies that when the
// rate-limit breaker is open, fetchWithOxBrowser does NOT fall back to renderer
// /render — renderer's Chrome egresses from the same IP, and the engine
// rate-limits by IP. Re-firing through Chrome is the same offence from the same
// address.
//
// Mutation: remove the class check (always fall back on ErrOpen) → wowa IS hit
// → RED.
func TestOxFetch_RateLimitBreakerOpen_NoWowaFallback(t *testing.T) {
	const domain = "search.brave.com"

	// Mock wowa /render server — records hits.
	var wowaHits atomic.Int32
	wowaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wowaHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"html":  "<html><body>rendered</body></html>",
			"title": "t",
		})
	}))
	defer wowaSrv.Close()

	// Mock ox-browser /fetch — should NOT be hit (breaker is open).
	var oxBrowserHits atomic.Int32
	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oxBrowserHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"body":"<html></html>","status":200}`)
	}))
	defer oxSrv.Close()

	origCfg := cfg
	origCirc := oxCirc
	origReg := reg
	origHTTP := httpClient
	t.Cleanup(func() {
		cfg = origCfg
		oxCirc = origCirc
		reg = origReg
		httpClient = origHTTP
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 5 * time.Second}
	cfg.OxBrowserURL = oxSrv.URL
	cfg.GoWowaRenderURL = wowaSrv.URL
	cfg.GoWowaRenderTimeoutSecs = 5
	cfg.OxFetchTimeoutSecs = 5

	// Circuit with the RL breaker tripped for the domain.
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, nil, 0, 0)
	tripBreaker(t, oxCirc.rl, domain, 3)
	// OnTrip fires in a goroutine — wait for it to complete before cleanup
	// restores reg, avoiding a data race on the package-level reg var.
	time.Sleep(50 * time.Millisecond)

	_, err := fetchWithOxBrowser(context.Background(), "https://search.brave.com/search?q=test")

	if !errors.Is(err, breaker.ErrOpen) {
		t.Fatalf("expected breaker.ErrOpen, got %v", err)
	}
	if wowaHits.Load() > 0 {
		t.Fatalf("rate-limit breaker open must NOT fall back to renderer (same-IP rule); "+
			"wowa was hit %d times — remove the class check to see RED", wowaHits.Load())
	}
	if oxBrowserHits.Load() > 0 {
		t.Fatalf("ox-browser /fetch must NOT be hit when breaker is open; got %d hits",
			oxBrowserHits.Load())
	}
}

// TestOxFetch_TransportBreakerOpen_FallbackPaced verifies that when the
// transport breaker is open, fetchWithOxBrowser DOES fall back to renderer
// /render AND calls pacer.Wait for the target domain BEFORE the /render POST.
// The order is asserted via timing: the wowa server is hit at least minPace
// after the call starts.
//
// Mutation: remove the pacer.Wait call before /render → wowa hit in <minPace
// → RED.
func TestOxFetch_TransportBreakerOpen_FallbackPaced(t *testing.T) {
	const domain = "search.brave.com"
	const minPace = 200 * time.Millisecond

	// Mock wowa /render server — records the hit time.
	var wowaHits atomic.Int32
	wowaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wowaHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"html":  "<html><body>rendered</body></html>",
			"title": "t",
		})
	}))
	defer wowaSrv.Close()

	// Mock ox-browser /fetch — should NOT be hit (breaker is open).
	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"body":"<html></html>","status":200}`)
	}))
	defer oxSrv.Close()

	origCfg := cfg
	origCirc := oxCirc
	origReg := reg
	origHTTP := httpClient
	t.Cleanup(func() {
		cfg = origCfg
		oxCirc = origCirc
		reg = origReg
		httpClient = origHTTP
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 5 * time.Second}
	cfg.OxBrowserURL = oxSrv.URL
	cfg.GoWowaRenderURL = wowaSrv.URL
	cfg.GoWowaRenderTimeoutSecs = 5
	cfg.OxFetchTimeoutSecs = 5

	// Circuit with a pacer (minPace for the domain) and the transport breaker
	// tripped. The pacer must be primed first so nextAllowed is armed.
	specs := map[string]PaceSpec{domain: {Min: minPace, Jitter: 0}}
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, specs, 0, 0)
	// Trip the transport breaker.
	tripBreaker(t, oxCirc.trans, domain, 3)
	// OnTrip fires in a goroutine — wait for it before cleanup restores reg.
	time.Sleep(50 * time.Millisecond)
	// Prime the pacer AFTER the sleep so nextAllowed is armed fresh — the
	// pacer.Wait call goes directly (not through oxExecute, which would
	// fast-fail on the open breaker). First call arms nextAllowed = now + minPace.
	if err := oxCirc.pacer.Wait(context.Background(), domain); err != nil {
		t.Fatalf("prime pace: %v", err)
	}

	start := time.Now()
	html, err := fetchWithOxBrowser(context.Background(), "https://search.brave.com/search?q=test")
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("transport breaker open must fall back to renderer; got err=%v", err)
	}
	if !strings.Contains(html, "rendered") {
		t.Fatalf("expected rendered HTML from wowa fallback, got %q", html)
	}
	if wowaHits.Load() != 1 {
		t.Fatalf("wowa /render must be hit exactly once; got %d", wowaHits.Load())
	}
	// The pacer.Wait must have been called before the /render POST. Since the
	// pacer was primed, the next call for this domain waits minPace. If
	// pacer.Wait was skipped, the wowa POST fires immediately (< minPace).
	if elapsed < minPace {
		t.Fatalf("transport breaker fallback must pace before /render; elapsed %v < %v — "+
			"pacer.Wait was not called (remove the pacer.Wait call to see RED)",
			elapsed, minPace)
	}
}

// --- F2: telemetry ---

// TestOxCircuit_OnTrip_CounterAndLog verifies that tripping a breaker fires
// OnTrip, increments ox_circuit_trips_total with the right class and domain
// label, and emits a slog.Warn with class/domain/cooldown fields.
//
// Mutation: remove the OnTrip hook from the factory → counter stays 0 → RED.
func TestOxCircuit_OnTrip_CounterAndLog(t *testing.T) {
	const domain = "search.brave.com"

	origCirc := oxCirc
	origReg := reg
	t.Cleanup(func() {
		oxCirc = origCirc
		reg = origReg
	})
	reg = kitmetrics.NewRegistry()

	// Capture slog output.
	var buf strings.Builder
	origDefault := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origDefault) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))

	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, nil, 0, 0)

	// Trip the RL breaker with 429s.
	for i := 0; i < 3; i++ {
		_, _ = oxExecute(context.Background(), "https://search.brave.com/search?q=x",
			func() (string, error) {
				return "", &oxUpstreamStatusError{Status: 429, URL: "https://search.brave.com/search"}
			})
	}

	// OnTrip fires in a goroutine — give it a moment.
	time.Sleep(50 * time.Millisecond)

	tripsRL := reg.Value(fmt.Sprintf("%s{class=%s,domain=%s}",
		MetricOxCircuitTrips, oxBreakerClassRL, domain))
	if tripsRL == 0 {
		t.Fatalf("ox_circuit_trips_total{class=rl,domain=%s} must be incremented on trip; "+
			"got 0 — OnTrip hook is missing from the factory (remove it to see RED)", domain)
	}

	output := buf.String()
	if !strings.Contains(output, "ox-fetch circuit tripped") {
		t.Fatalf("expected slog.Warn 'ox-fetch circuit tripped'; got: %s", output)
	}
	if !strings.Contains(output, "class=rl") {
		t.Fatalf("expected class=rl in log; got: %s", output)
	}
	if !strings.Contains(output, domain) {
		t.Fatalf("expected domain=%s in log; got: %s", domain, output)
	}
}

// TestSearchViaOxBrowser_BreakerOpen_NotGenericFail verifies that when
// searchViaOxBrowser gets an ErrOpen from oxExecute, it increments the
// breaker-open counter (NOT the generic fail counter) — "the breaker rejected
// us" is distinguishable from "DDG timed out."
//
// Mutation: remove the errors.As check → Fail increments instead of
// BreakerOpen → RED.
func TestSearchViaOxBrowser_BreakerOpen_NotGenericFail(t *testing.T) {
	const ddgDomain = "html.duckduckgo.com"

	// Mock ox-browser — should NOT be hit (breaker is open).
	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"body":"<html></html>","status":200}`)
	}))
	defer oxSrv.Close()

	origCfg := cfg
	origCirc := oxCirc
	origReg := reg
	origHTTP := httpClient
	t.Cleanup(func() {
		cfg = origCfg
		oxCirc = origCirc
		reg = origReg
		httpClient = origHTTP
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 5 * time.Second}
	cfg.OxBrowserURL = oxSrv.URL

	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, nil, 0, 0)
	// Trip the RL breaker for the DDG domain.
	tripBreaker(t, oxCirc.rl, ddgDomain, 3)
	// OnTrip fires in a goroutine — wait for it before cleanup restores reg.
	time.Sleep(50 * time.Millisecond)

	searchViaOxBrowser(context.Background(), "test query", "")

	breakerOpen := reg.Value(MetricOxBrowserSearchBreakerOpen)
	fail := reg.Value(MetricOxBrowserSearchFail)
	if breakerOpen == 0 {
		t.Fatalf("MetricOxBrowserSearchBreakerOpen must be incremented on ErrOpen; got 0 — " +
			"errors.As check is missing (remove it to see RED)")
	}
	if fail > 0 {
		t.Fatalf("MetricOxBrowserSearchFail must NOT be incremented on ErrOpen; got %d — "+
			"breaker rejection must not be folded into the generic fail counter", fail)
	}
}

// TestOxErrOpen_WrapsBreakerErrOpen verifies errors.Is(err, breaker.ErrOpen)
// still returns true for *oxErrOpen — existing tests and call sites that use
// errors.Is must not break.
func TestOxErrOpen_WrapsBreakerErrOpen(t *testing.T) {
	oe := &oxErrOpen{Class: oxBreakerClassRL, Domain: "example.com"}
	if !errors.Is(oe, breaker.ErrOpen) {
		t.Fatal("errors.Is(*oxErrOpen, breaker.ErrOpen) must return true via Unwrap")
	}
	var target *oxErrOpen
	if !errors.As(oe, &target) {
		t.Fatal("errors.As must extract *oxErrOpen")
	}
	if target.Class != oxBreakerClassRL || target.Domain != "example.com" {
		t.Fatalf("extracted class/domain mismatch: got class=%s domain=%s", target.Class, target.Domain)
	}
}

// --- F5: guard-proxy timeout invariant ---

// TestOxGuardProxy_BudgetCoversPaceAndForward verifies that the guard proxy
// handler's total deadline (http.TimeoutHandler with oxGuardProxyBudget) covers
// pacing AND forwarding. On a paced domain where pace + forward > budget, the
// handler returns a 503 timeout — proving the budget is the TOTAL, not just
// the forward window.
//
// Mutation: remove the http.TimeoutHandler wrapping → the forward completes
// (pace + forward < client timeout), response is 200 not 503 → RED.
func TestOxGuardProxy_BudgetCoversPaceAndForward(t *testing.T) {
	const domain = "example.com"

	// Mock ox-browser that sleeps 200ms before responding.
	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"body":"<html></html>","status":200}`))
	}))
	defer oxSrv.Close()

	origCfg := cfg
	origCirc := oxCirc
	origReg := reg
	origBudget := oxGuardProxyBudget
	t.Cleanup(func() {
		cfg = origCfg
		oxCirc = origCirc
		reg = origReg
		oxGuardProxyBudget = origBudget
	})
	reg = kitmetrics.NewRegistry()
	cfg.OxBrowserURL = oxSrv.URL

	// Short budget so pace + forward exceeds it: 1.3s budget, 1.2s pace, 0.2s
	// forward = 1.4s > 1.3s → handler must timeout.
	oxGuardProxyBudget = 1300 * time.Millisecond
	specs := map[string]PaceSpec{domain: {Min: 1200 * time.Millisecond, Jitter: 0}}
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, specs, 0, 0)

	// Prime the pacer: the first request for a domain is always immediate
	// (KeyedPacer has no prior grant to space against). Without priming, the
	// guard proxy's first call skips pacing and the test doesn't exercise the
	// pace+forward > budget scenario.
	if _, err := oxExecute(context.Background(), "https://example.com/prime",
		func() (string, error) { return "ok", nil }); err != nil {
		t.Fatalf("prime call: %v", err)
	}

	gp := startOxGuardProxy(oxSrv.URL)
	if gp == nil {
		t.Fatal("startOxGuardProxy returned nil")
	}
	t.Cleanup(func() { gp.close() })

	// Client timeout > total (pace + forward) so the client doesn't abort first.
	client := &http.Client{Timeout: 5 * time.Second}
	reqBody := `{"url":"https://example.com/page"}`
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://"+gp.addr+"/fetch-smart", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("unexpected client error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("handler budget must cover pace+forward; when pace(1.2s)+forward(0.2s) > "+
			"budget(1.3s) the handler must return 503 (timeout); got %d — "+
			"remove http.TimeoutHandler wrapping to see RED", resp.StatusCode)
	}
}
