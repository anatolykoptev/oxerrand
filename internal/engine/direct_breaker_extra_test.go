package engine

// direct_breaker_extra_test.go — the shared direct-source breaker covering the
// extra engines (direct_extra.go: Yahoo, Keenable, and anything registered
// later through registerExtraEngine).
//
// Falsification contract (call-site mutations; each must turn the named test
// RED):
//   F1 TestSearchExtraDirect_OpenBreakerSkipsEngine: in runExtraEngine call
//      e.run directly without the admit/verdict guard → a dead Yahoo is called
//      on every fan-out and breaker_open is never counted → RED.
//   F2 TestRegisterExtraEngine_NewEngineIsBreakerGuarded: in
//      registerExtraEngine drop the registerDirectSource call → the fake
//      engine admits unguarded and never trips → RED.
//   F3 is covered by #397's unchanged tests in direct_breaker_test.go:
//      bypassing begin/finish in runDirectGuarded turns
//      TestSearchDirectGuarded_OpensAfterNFailures_SkipsThenProbeCloses RED.
//   F4 TestEngineForURL_HandlesEveryVendoredLabel: point engineForURL at
//      a list that does not derive from the registry → a registered vendored
//      engine loses URL attribution → RED.
//   F5 TestSearchExtraDirect_CallerCancellation_NeverOpensBreaker: in
//      extraLegVerdict replace the caller-cancellation arm `case ctx.Err() !=
//      nil, errors.Is(err, context.Canceled)` with `case false:` → a dead
//      caller ctx reads as engine failure and the breaker trips → RED.

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/sony/gobreaker/v2"

	"github.com/anatolykoptev/go-engine/search"
)

// A dead extra engine trips the shared breaker like a vendored one: after the
// trip threshold the leg is skipped before any request — without waiting for
// the per-source deadline — counted as Shed + breaker_open, outside Attempted.
func TestSearchExtraDirect_OpenBreakerSkipsEngine(t *testing.T) {
	d := &extraFakeDoer{respond: func(string) ([]byte, int) { return nil, http.StatusInternalServerError }}
	setupExtra(t, d, true, false)
	cfg.SearchPerSourceTimeout = 4 * time.Second // the skip must not wait for this
	directBreakers = newEngineBreakers(3, time.Hour)

	call := func() (search.DirectStats, time.Duration) {
		t0 := time.Now()
		_, st := searchExtraDirect(context.Background(), "q", "en", "")
		return st, time.Since(t0)
	}
	for i := 0; i < 3; i++ {
		if st, _ := call(); st.Failed != 1 || st.Attempted != 1 {
			t.Fatalf("call %d: want one failed attempt, got %+v", i, st)
		}
	}
	if got := stateOf(directBreakers, engineYahoo); got != gobreaker.StateOpen {
		t.Fatalf("three failed legs must open the breaker, state=%s", got)
	}

	// Swap in a doer that never answers: any call that reaches the engine now
	// waits out the whole per-source deadline, so a fast return is only
	// possible when the leg is skipped.
	extraDirectDoer = func() search.BrowserDoer { return hungDoer(t) }
	st, took := call()
	if took > time.Second {
		t.Fatalf("a skipped leg must return immediately, took %v (per-source deadline %v)", took, cfg.SearchPerSourceTimeout)
	}
	if st.Shed != 1 || st.Attempted != 0 {
		t.Fatalf("a breaker-skipped engine must count as Shed and not Attempted, got %+v", st)
	}
	if v := reg.Value("source_result_total{source=yahoo,outcome=breaker_open}"); v != 1 {
		t.Fatalf("breaker_open skip not counted in source_result_total, got %v", v)
	}
}

// An open extra breaker probes after the cooldown like a vendored one: one
// leg is admitted and a healthy answer closes it.
func TestSearchExtraDirect_ProbeAfterCooldownClosesBreaker(t *testing.T) {
	d := &extraFakeDoer{respond: serveFixtures(t)}
	setupExtra(t, d, true, false)
	const cooldown = 80 * time.Millisecond
	directBreakers = newEngineBreakers(1, cooldown)
	openBreaker(t, directBreakers, engineYahoo, cooldown)

	if _, st := searchExtraDirect(context.Background(), "q", "en", ""); st.OK != 1 {
		t.Fatalf("the half-open probe must run the engine, got %+v", st)
	}
	if got := stateOf(directBreakers, engineYahoo); got != gobreaker.StateClosed {
		t.Fatalf("a successful probe must close the breaker, state=%s", got)
	}
	searchExtraDirect(context.Background(), "q", "en", "")
	if got := d.hostCalls("search.yahoo.com"); got != 2 {
		t.Fatalf("closed breaker: yahoo calls = %d, want 2", got)
	}
}

// Registration is the only thing a new extra engine needs for the breaker to
// cover it — no edit to any list.
func TestRegisterExtraEngine_NewEngineIsBreakerGuarded(t *testing.T) {
	d := &extraFakeDoer{}
	setupExtra(t, d, false, false)
	directBreakers = newEngineBreakers(2, time.Hour)

	var calls atomic.Int32
	unregister := registerExtraEngine(extraEngineSpec{
		label:    "fake409",
		enabled:  func() bool { return true },
		supports: func(string) bool { return true },
		limiter:  func() *rate.Limiter { return nil },
		search: func(context.Context, search.BrowserDoer, string, string, string) ([]SearxngResult, error) {
			calls.Add(1)
			return nil, errors.New("fake engine down")
		},
	})
	t.Cleanup(unregister)

	for i := 0; i < 2; i++ {
		if _, st := searchExtraDirect(context.Background(), "q", "en", ""); st.Failed != 1 {
			t.Fatalf("call %d: want one failed attempt, got %+v", i, st)
		}
	}
	if got := stateOf(directBreakers, "fake409"); got != gobreaker.StateOpen {
		t.Fatalf("a registered engine's failures must trip its breaker, state=%s", got)
	}
	_, st := searchExtraDirect(context.Background(), "q", "en", "")
	if got := calls.Load(); got != 2 {
		t.Fatalf("breaker open: the dead engine ran %d times, want 2 (it must be skipped)", got)
	}
	if st.Shed != 1 {
		t.Fatalf("a skipped engine must count as Shed, got %+v", st)
	}
	if v := reg.Value("source_result_total{source=fake409,outcome=breaker_open}"); v != 1 {
		t.Fatalf("the fake engine's skip must count like any other, got %v", v)
	}
}

// engineForURL walks the vendored label set itself: this checks that every
// label it iterates is handled — matched when it appears as a host token or
// covered by a hostAliases entry. It says nothing about whether an engine's
// real host actually carries its label. Ground truth: the registry's vendored
// half (engineSwitches over DirectConfig), not a list in this file.
func TestEngineForURL_HandlesEveryVendoredLabel(t *testing.T) {
	for label := range engineSwitches(&search.DirectConfig{}) {
		probe := "https://www." + label + ".test/x"
		if got := engineForURL(probe); got == label {
			continue
		}
		if _, aliased := hostAliases[label]; aliased {
			continue
		}
		t.Errorf("registered engine %q is not attributable: engineForURL(%q) = %q and no hostAliases entry — its failures can never reach the breaker",
			label, probe, engineForURL(probe))
	}
}

// A caller ctx that ends before the leg does — already cancelled, or a caller
// budget shorter than the per-source timeout — or a cancellation reaching the
// engine is never the engine's fault: the leg is abandoned with no verdict, so
// the breaker must stay closed and a live call must still reach the engine.
// The extra-path mirror of TestRunDirectGuarded_CallerCancellation_*.
func TestSearchExtraDirect_CallerCancellation_NeverOpensBreaker(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  func(t *testing.T) context.Context
		hang bool // engine blocks in Do on the hung doer; otherwise returns context.Canceled itself
	}{
		{"parent already cancelled", func(t *testing.T) context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}, true},
		{"parent deadline shorter than per-source", func(t *testing.T) context.Context {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			t.Cleanup(cancel)
			return ctx
		}, true},
		{"cancellation reaching the engine", func(t *testing.T) context.Context {
			return context.Background()
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupExtra(t, &extraFakeDoer{}, false, false)
			cfg.SearchPerSourceTimeout = 150 * time.Millisecond
			directBreakers = newEngineBreakers(3, time.Hour)

			var calls atomic.Int32
			label, run := "fakecallerhang", func(_ context.Context, d search.BrowserDoer, _, _, _ string) ([]SearxngResult, error) {
				calls.Add(1)
				_, _, _, err := d.Do(http.MethodGet, "https://fakecaller.test/search", nil, nil)
				return nil, err
			}
			if !tc.hang {
				label = "fakecaller"
				run = func(context.Context, search.BrowserDoer, string, string, string) ([]SearxngResult, error) {
					calls.Add(1)
					return nil, context.Canceled
				}
			}
			t.Cleanup(registerExtraEngine(extraEngineSpec{
				label:    label,
				enabled:  func() bool { return true },
				supports: func(string) bool { return true },
				limiter:  func() *rate.Limiter { return nil },
				search:   run,
			}))
			hung := hungDoer(t)
			extraDirectDoer = func() search.BrowserDoer { return hung }

			const legs = 6 // past the trip threshold of 3
			for i := 0; i < legs; i++ {
				_, st := searchExtraDirect(tc.ctx(t), "q", "en", "")
				if st.Attempted != 1 {
					t.Fatalf("call %d: the leg was skipped although a dead caller ctx carries no verdict — the breaker must stay closed, got %+v", i, st)
				}
			}
			if got := stateOf(directBreakers, label); got != gobreaker.StateClosed {
				t.Fatalf("caller-cancelled legs opened the engine's breaker, state=%s — the caller's ctx ending is not the engine's fault", got)
			}

			// A live ctx still reaches the engine: the cancelled legs left no verdict.
			before := calls.Load()
			if _, st := searchExtraDirect(context.Background(), "q", "en", ""); st.Attempted != 1 {
				t.Fatalf("a live call after caller-cancelled legs must reach the engine, got %+v", st)
			}
			deadline := time.Now().Add(time.Second)
			for calls.Load() == before && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if calls.Load() == before {
				t.Fatal("the live leg never reached the engine")
			}
		})
	}
}
