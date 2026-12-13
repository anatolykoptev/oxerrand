package engine

// leg_budget_test.go — the DDG ox legs run inside one per-source deadline.
//
// Falsification contract (call-site mutations):
//   F1 TestCollect_HungOxLeg_BoundedByPerSourceDeadline: replace the
//      context.WithTimeout(ctx, directLegBudget()) in searchViaOxBrowser
//      (search_oxbrowser.go) with context.WithCancel(ctx) → Collect waits the
//      5 s ox transport timeout → RED.
//   F2 TestFetchWithOxBrowser_HungPrimaryAndFallback_StaysInLegBudget: in
//      fetchViaWowaFallback (browser.go) derive fallbackCtx from
//      context.WithoutCancel(ctx) again → the fallback gets a fresh 5 s → RED.
//   F3 TestFetchWithOxBrowser_ShortParentDeadline_FallbackStillRuns: in
//      fetchWithOxBrowser delete the `if left < budget { budget = left }` clamp
//      (split taken from the nominal budget) → a hung primary eats the whole
//      short parent deadline and the fallback never runs → RED.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/search"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

// hangServer answers every request only when the client gives up or the test
// ends — a dead upstream that accepts the connection and never replies.
func hangServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv
}

func setLegTestEnv(t *testing.T, budget time.Duration) {
	t.Helper()
	origCfg, origReg, origHTTP, origSem, origCirc := cfg, reg, httpClient, oxSearchSem, oxCirc
	t.Cleanup(func() {
		cfg, reg, httpClient, oxSearchSem, oxCirc = origCfg, origReg, origHTTP, origSem, origCirc
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 20 * time.Second}
	oxSearchSem, oxCirc = nil, nil
	cfg.SearchPerSourceTimeout = budget
	// The ox transport timeout (OxFetchTimeoutSecs+4 s) stays far above the
	// budget, so only the leg deadline can end a hung call early.
	cfg.OxFetchTimeoutSecs = 1
}

func TestCollect_HungOxLeg_BoundedByPerSourceDeadline(t *testing.T) {
	setLegTestEnv(t, 300*time.Millisecond)
	var hits atomic.Int32
	cfg.OxBrowserURL = hangServer(t, &hits).URL

	origFn := collectDirectFn
	t.Cleanup(func() { collectDirectFn = origFn })
	collectDirectFn = func(context.Context, string, string, string) ([]SearxngResult, search.DirectStats) {
		return nil, search.DirectStats{}
	}

	start := time.Now()
	_, _ = Collect(context.Background(), "q", "en", CollectOpts{Caller: CallerRaw})
	elapsed := time.Since(start)

	if hits.Load() == 0 {
		t.Fatal("the ox leg never reached the hung server — the test is not exercising the leg")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("Collect took %v with a hung ox leg; the per-source deadline is 300ms — "+
			"the leg must be bounded as a whole", elapsed)
	}
}

func TestFetchWithOxBrowser_HungPrimaryAndFallback_StaysInLegBudget(t *testing.T) {
	setLegTestEnv(t, time.Second)
	var oxHits, wowaHits atomic.Int32
	cfg.OxBrowserURL = hangServer(t, &oxHits).URL
	cfg.GoWowaRenderURL = hangServer(t, &wowaHits).URL
	cfg.GoWowaRenderTimeoutSecs = 5 // a detached fallback would run 5 s

	start := time.Now()
	_, err := fetchWithOxBrowser(context.Background(), "https://html.duckduckgo.com/html/?q=x")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected an error from a hung primary and fallback")
	}
	if wowaHits.Load() == 0 {
		t.Fatal("the fallback must still get its share of the budget when the primary hangs")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("fetchWithOxBrowser took %v; primary + fallback must share the 1s leg budget", elapsed)
	}
}

// A parent deadline shorter than the per-source budget (runOxEngine applies
// OX_FETCH_TIMEOUT_SECS) must still leave the fallback its share: the split is
// taken from the effective budget, not the nominal one.
func TestFetchWithOxBrowser_ShortParentDeadline_FallbackStillRuns(t *testing.T) {
	setLegTestEnv(t, 2*time.Second) // nominal per-source budget
	var oxHits, wowaHits atomic.Int32
	cfg.OxBrowserURL = hangServer(t, &oxHits).URL
	wowaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		wowaHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"html":"<html>rendered</html>","title":"t"}`))
	}))
	defer wowaSrv.Close()
	cfg.GoWowaRenderURL = wowaSrv.URL
	cfg.GoWowaRenderTimeoutSecs = 5

	parent, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	html, err := fetchWithOxBrowser(parent, "https://html.duckduckgo.com/html/?q=x")

	if err != nil || html == "" {
		t.Fatalf("a hung primary under a 600ms parent deadline must still reach a healthy fallback; html=%q err=%v", html, err)
	}
	if wowaHits.Load() != 1 {
		t.Fatalf("the fallback must be called once; hits=%d", wowaHits.Load())
	}
}
