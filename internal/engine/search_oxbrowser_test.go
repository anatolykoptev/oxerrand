package engine

// search_oxbrowser_test.go — admission semaphore for the always-on parallel
// DDG-via-ox-browser leg (#235).
//
// Falsification contract:
//   (1) TestSearchViaOxBrowser_SemaphoreFull_LegDropped: remove the TryAcquire
//       select (leg proceeds unconditionally) → ox /fetch server IS hit and
//       the Throttled counter stays 0 → RED.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

// TestSearchViaOxBrowser_SemaphoreFull_LegDropped verifies that when the
// process-level oxSearchSem has no free slot, the always-on DDG leg is skipped
// (not queued) and the Throttled counter increments — the leg is a best-effort
// secondary RRF list, so dropping under saturation is correct.
//
// Mutation: remove the TryAcquire select → the leg fires the HTTP call anyway
// → oxSrv hit + Throttled stays 0 → RED.
func TestSearchViaOxBrowser_SemaphoreFull_LegDropped(t *testing.T) {
	var oxBrowserHits atomic.Int32
	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oxBrowserHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"body":"<html></html>","status":200}`)
	}))
	defer oxSrv.Close()

	origCfg := cfg
	origSem := oxSearchSem
	origReg := reg
	origHTTP := httpClient
	t.Cleanup(func() {
		cfg = origCfg
		oxSearchSem = origSem
		reg = origReg
		httpClient = origHTTP
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 5 * time.Second}
	cfg.OxBrowserURL = oxSrv.URL
	cfg.OxFetchTimeoutSecs = 2

	// Fill the only semaphore slot — the leg must be dropped, not queued.
	oxSearchSem = make(chan struct{}, 1)
	oxSearchSem <- struct{}{}

	results := searchViaOxBrowser(context.Background(), "test query", "")

	if results != nil {
		t.Fatalf("leg must return nil when the semaphore is full; got %d results", len(results))
	}
	if got := oxBrowserHits.Load(); got > 0 {
		t.Fatalf("ox /fetch must NOT be hit when the semaphore is full; got %d hits — "+
			"remove the TryAcquire select to see RED", got)
	}
	if got := reg.Value(MetricOxBrowserSearchThrottled); got != 1 {
		t.Fatalf("MetricOxBrowserSearchThrottled must be 1 on a dropped leg; got %d", got)
	}
}

// TestSearchViaOxBrowser_SemaphoreFree_LegRuns is the companion admission-path
// check: with a free slot the leg must reach ox-browser (the semaphore must
// not silently disable a healthy leg).
func TestSearchViaOxBrowser_SemaphoreFree_LegRuns(t *testing.T) {
	var oxBrowserHits atomic.Int32
	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oxBrowserHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// Empty DDG results page → parse returns zero results → Empty counter.
		_, _ = fmt.Fprint(w, `{"body":"<html><body></body></html>","status":200}`)
	}))
	defer oxSrv.Close()

	origCfg := cfg
	origSem := oxSearchSem
	origReg := reg
	origHTTP := httpClient
	t.Cleanup(func() {
		cfg = origCfg
		oxSearchSem = origSem
		reg = origReg
		httpClient = origHTTP
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 5 * time.Second}
	cfg.OxBrowserURL = oxSrv.URL
	cfg.OxFetchTimeoutSecs = 2
	oxSearchSem = make(chan struct{}, 1)

	_ = searchViaOxBrowser(context.Background(), "test query", "")

	if got := oxBrowserHits.Load(); got == 0 {
		t.Fatal("with a free semaphore slot the leg must reach ox /fetch")
	}
	if got := reg.Value(MetricOxBrowserSearchThrottled); got != 0 {
		t.Fatalf("Throttled must stay 0 on an admitted leg; got %d", got)
	}
}
