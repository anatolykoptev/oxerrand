package engine

import (
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-kit/pacing"
)

// TestDirectSearchConfig_PacerWired verifies that directSearchConfig propagates
// the package-level scraperPacer singleton into the returned DirectConfig.Pacer
// field, and that two successive calls share the same pointer (singleton, not
// per-request re-alloc). A per-request pacer would reset nextAllowed on every
// call, making inter-burst spacing permanently ineffective.
//
// Red-on-revert: removing `Pacer: scraperPacer` from directSearchConfig makes
// dcfg.Pacer nil, failing the non-nil assertion. Setting scraperPacer to nil
// before the calls also fails it. Replacing the shared assignment with
// `Pacer: search.NewScraperPacer()` makes the pointer-equality assertion fail.
func TestDirectSearchConfig_PacerWired(t *testing.T) {
	origDirect := fetcherDirect
	origProxy := fetcherProxy
	origCfg := cfg
	origPacer := scraperPacer
	t.Cleanup(func() {
		fetcherDirect = origDirect
		fetcherProxy = origProxy
		cfg = origCfg
		scraperPacer = origPacer
	})

	// Minimal fetcher setup matching other directSearchConfig tests.
	fetcherDirect = fetch.New(
		fetch.WithTimeout(5*time.Second),
		fetch.WithDirectFirst(true),
	)
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))
	cfg.DirectFallbackBrowser = false

	// Install a known singleton — frozen clock keeps the test deterministic
	// and avoids any real sleeps.
	frozenClock := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	scraperPacer = search.NewScraperPacer(pacing.WithPacerClock(frozenClock))

	got1 := directSearchConfig()
	got2 := directSearchConfig()

	// Pacer must be non-nil (wired from the singleton).
	if got1.Pacer == nil {
		t.Fatal("directSearchConfig: Pacer is nil; want singleton scraperPacer")
	}

	// Both calls must return the same pacer pointer — not a fresh allocation.
	// If this fails, pacing never accumulates across requests.
	if got1.Pacer != got2.Pacer {
		t.Errorf("directSearchConfig: Pacer pointer differs between calls; want same singleton (got %p vs %p)", got1.Pacer, got2.Pacer)
	}

	// The wired pacer must be exactly the singleton we set — not a copy.
	if got1.Pacer != scraperPacer {
		t.Errorf("directSearchConfig: Pacer is not the package-level scraperPacer singleton (got %p, want %p)", got1.Pacer, scraperPacer)
	}
}
