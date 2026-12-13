package engine

// ox_client_test.go — tests for the consolidated ox-browser transport (#234).
//
// The behavior that changed: a transport-level 429/403 from the ox-browser
// SERVICE on /fetch used to fall in the transport breaker class (plain
// "status %d" error) — short cooldown, wowa fallback allowed. Now it surfaces
// as oxUpstreamStatusError → rate-limit class: long cooldown and, once the
// breaker opens, NO renderer refire at the same domain (same-IP rule).
//
// Mutation: revert oxPost's non-200 branch to a plain fmt.Errorf → the 429s
// classify as transport → the RL breaker never opens → wowa keeps getting hit
// on call N+1 → RED.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

func TestOxFetch_ServiceLevel429_TripsRLBreaker_NoWowaRefire(t *testing.T) {
	var oxHits, wowaHits atomic.Int32

	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oxHits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests) // transport-level 429
	}))
	defer oxSrv.Close()
	wowaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wowaHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"url":"x","html":"<html></html>","status":200}`))
	}))
	defer wowaSrv.Close()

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
	cfg.OxBrowserURL = oxSrv.URL
	cfg.GoWowaRenderURL = wowaSrv.URL
	cfg.GoWowaRenderTimeoutSecs = 5
	cfg.OxFetchTimeoutSecs = 5
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 3, nil, 0, 0)

	// Calls 1..3: 429s recorded on the RL breaker; each non-breaker error
	// still falls back to wowa (single offense is not yet a persisted ban).
	for i := 0; i < 3; i++ {
		_, _ = fetchWithOxBrowser(context.Background(), "https://eng-a.example/page")
	}
	if got := oxHits.Load(); got != 3 {
		t.Fatalf("ox server must be hit once per call before the breaker opens; got %d", got)
	}

	// Call 4: RL breaker open → oxErrOpen(Class=rl) → NO wowa refire.
	wowaBefore := wowaHits.Load()
	_, err := fetchWithOxBrowser(context.Background(), "https://eng-a.example/page")
	if err == nil {
		t.Fatal("call after RL trip must fail (breaker open), got nil error")
	}
	if oxHits.Load() != 3 {
		t.Fatalf("breaker-open call must not reach the ox server; oxHits=%d", oxHits.Load())
	}
	if wowaHits.Load() != wowaBefore {
		t.Fatalf("RL breaker open must NOT fall back to wowa (same-IP rule); wowaHits %d→%d",
			wowaBefore, wowaHits.Load())
	}
}
