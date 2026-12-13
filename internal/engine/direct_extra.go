package engine

// Direct engines that live in go-search rather than in go-engine's
// SearchDirect fan-out: Yahoo and Keenable. collectDirectLegs runs them next to
// the vendored fan-out for every query form, and Collect adds each engine's
// results as its own rank-list to the RRF fusion.
//
// The vendored fan-out gives its engines a per-source deadline, a limiter and
// pacer, outcome metrics and DirectStats accounting. This file reproduces that
// contract for the two extra engines, without copying two of its habits: a
// cancelled limiter/pacer wait is reported as "shed" (not as an empty result
// that counts as an attempt), and there is no retry, so a failing leg costs at
// most one per-source timeout.
//
// Every extra engine registers through registerExtraEngine, which is also how
// it joins the shared direct-source breaker (direct_breaker.go): the breaker
// set is derived from registration, so no per-engine list can drift.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"sync"
	"time"

	"golang.org/x/time/rate"

	kithttputil "github.com/anatolykoptev/go-kit/httputil"
	stealth "github.com/anatolykoptev/go-stealth"

	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-engine/websearch"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

const (
	// directScore is the score direct engines give their results (the value
	// the vendored scrapers use), so these results tie with theirs.
	directScore = 1.0
	// defaultExtraLegTimeout matches go-engine's default per-source timeout
	// (the bound Bing runs under) when SEARCH_PER_SOURCE_TIMEOUT is unset.
	defaultExtraLegTimeout = 6 * time.Second

	metricSourceDuration = "search_source_duration_seconds"
	outcomeOK            = "ok"
	outcomeEmpty         = "empty"
	outcomeCaptcha       = "captcha"
	outcomeFail          = "fail"
	outcomeShed          = "shed"

	// metricSourceRateLimited counts 429 answers per source. It is separate from
	// source_result_total on purpose: each engine's outcome there is unchanged
	// (the vendored fan-out files a wikipedia 429 under "empty", an extra engine
	// under "captcha") so no alert summing those outcomes changes meaning.
	metricSourceRateLimited = "source_rate_limited_total"
)

// recordRateLimited bumps the per-source 429 counter.
func recordRateLimited(source string) {
	if reg == nil {
		return
	}
	reg.Incr(kitmetrics.Label(metricSourceRateLimited, "source", source))
}

// errHTTP429 marks an engine answer of HTTP 429. Extra engines wrap it around
// their *websearch.ErrRateLimited so errors.As still matches, while the verdict
// and the outcome label can tell a pace signal from a block (403, 999).
var errHTTP429 = errors.New("http 429 too many requests")

// tooManyRequests is the error an extra engine returns for a 429.
func tooManyRequests(engine string) error {
	return fmt.Errorf("%w: %w", errHTTP429, &websearch.ErrRateLimited{Engine: engine})
}

// Per-engine limiters, set in Init (nil in unit tests: no limiting).
var (
	yahooLimiter    *rate.Limiter // Yahoo: 1 rps, burst 2 (same as Bing)
	keenableLimiter *rate.Limiter // Keenable: 1 rps, burst 2
)

// extraClient is the browser-like client dedicated to the extra engines, built
// in Init by initExtraClient. It carries a client-level request deadline equal
// to the per-source timeout: go-stealth's Do takes no context and has no
// ctx-aware variant that cancels the transfer (DoCtx only stops waiting), so
// the client deadline is the one thing that really closes a stalled request.
var extraClient *stealth.BrowserClient

// extraDirectDoer supplies the browser-like client for the extra engines.
// It is a variable so tests can inject a fake without a network.
var extraDirectDoer = defaultExtraDoer

// collectExtraFn is the seam for the extra-engine fan-out inside Collect.
// Tests override it to observe or stub the call; the default is
// searchExtraDirect.
var collectExtraFn = searchExtraDirect

// extraClientTimeoutSec is the client deadline in whole seconds: timeout rounded
// up, never below the client's 1 s granularity.
func extraClientTimeoutSec(timeout time.Duration) int {
	return max(int(math.Ceil(timeout.Seconds())), 1)
}

// newExtraClient builds a direct (no proxy) Chrome-TLS client whose request
// deadline is timeout rounded up to whole seconds. A transfer still running at
// that deadline is closed by the client, so a leg that gave up at timeout leaves
// its goroutine for at most the rounding remainder. extra options are appended
// (Init adds the SSRF guards).
func newExtraClient(timeout time.Duration, extra ...stealth.ClientOption) (*stealth.BrowserClient, error) {
	opts := append([]stealth.ClientOption{stealth.WithTimeout(extraClientTimeoutSec(timeout)), stealth.WithFollowRedirects()}, extra...)
	c, err := stealth.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("extra direct client: %w", err)
	}
	return c, nil
}

// initExtraClient builds extraClient with the same three-tier SSRF policy the
// fetcher's direct client uses. On failure it logs and leaves extraClient nil;
// defaultExtraDoer then returns nil and the extra engines are skipped.
func initExtraClient() {
	redirectGuard, dialControl := kithttputil.SSRFGuards()
	c, err := newExtraClient(extraLegTimeout(),
		stealth.WithDialControl(dialControl),
		stealth.WithRedirectGuard(redirectGuard),
		stealth.WithRequestURLGuard(kithttputil.CheckURL),
	)
	if err != nil {
		slog.Warn("search extra: dedicated client not built; extra engines are disabled", slog.Any("error", err))
		extraClient = nil
		return
	}
	extraClient = c
}

// defaultExtraDoer returns the dedicated extra-engine client, or nil when it
// was not built (initExtraClient logs the failure). The extra engines are
// skipped in that case — the fetcher's direct client is deliberately not used:
// it carries the fetcher's FetchTimeout, not the per-source timeout the extra
// legs run under, so it would silently lose the per-source cancellation bound.
func defaultExtraDoer() search.BrowserDoer {
	if extraClient != nil {
		return extraClient
	}
	return nil
}

// extraEngine describes one extra direct engine, bound to one query.
type extraEngine struct {
	label   string
	limiter *rate.Limiter
	run     func(ctx context.Context, d search.BrowserDoer) ([]SearxngResult, error)
}

// extraEngineSpec declares one extra direct engine: how it is enabled, which
// recency filters it can honour, its rate limiter, and the search call.
// registerExtraEngine is the only way an extra engine enters the fan-out —
// registration also adds it to the breaker set, so every extra engine is
// breaker-guarded by construction.
type extraEngineSpec struct {
	id       uint64 // registration identity, assigned by registerExtraEngine: an unregister removes exactly its own spec
	label    string
	enabled  func() bool
	supports func(timeRange string) bool
	limiter  func() *rate.Limiter
	search   func(ctx context.Context, d search.BrowserDoer, query, language, timeRange string) ([]SearxngResult, error)
}

// extraRegistry holds every registered extra engine. Registering happens at
// init and in tests; readers take a snapshot under the mutex.
var (
	extraMu       sync.RWMutex
	extraRegistry []extraEngineSpec
	extraNextID   uint64
)

// registerExtraEngine declares one extra direct engine and wires it into the
// fan-out and the breaker set in one step. A duplicate label is a programming
// error and panics — registration runs from init(), where a panic is a loud
// startup failure. Returns an unregister for tests that undoes the whole
// registration (registry + breaker set) for exactly the spec it added.
func registerExtraEngine(s extraEngineSpec) func() {
	extraMu.Lock()
	if slices.ContainsFunc(extraRegistry, func(x extraEngineSpec) bool { return x.label == s.label }) {
		extraMu.Unlock()
		panic(fmt.Sprintf("registerExtraEngine: duplicate extra engine label %q", s.label))
	}
	extraNextID++
	s.id = extraNextID
	extraRegistry = append(extraRegistry, s)
	extraMu.Unlock()
	registerDirectSource(s.label)
	var once sync.Once
	return func() {
		once.Do(func() {
			extraMu.Lock()
			extraRegistry = slices.DeleteFunc(extraRegistry, func(x extraEngineSpec) bool { return x.id == s.id })
			extraMu.Unlock()
			unregisterDirectSource(s.label)
		})
	}
}

func init() {
	registerExtraEngine(extraEngineSpec{
		label:    engineYahoo,
		enabled:  func() bool { return cfg.DirectYahoo },
		supports: yahooSupportsTimeRange,
		limiter:  func() *rate.Limiter { return yahooLimiter },
		search:   searchYahooDirect,
	})
	registerExtraEngine(extraEngineSpec{
		label:    engineKeenable,
		enabled:  func() bool { return cfg.DirectKeenable },
		supports: func(timeRange string) bool { return timeRange == "" },
		limiter:  func() *rate.Limiter { return keenableLimiter },
		search: func(ctx context.Context, d search.BrowserDoer, query, _, _ string) ([]SearxngResult, error) {
			return searchKeenableDirect(ctx, d, query)
		},
	})
}

// extraEngines returns the registered engines enabled for this query. Engines
// that cannot honour the requested recency filter are left out, as the
// vendored fan-out does for Wikipedia and Marginalia.
func extraEngines(query, language, timeRange string) []extraEngine {
	extraMu.RLock()
	specs := slices.Clone(extraRegistry)
	extraMu.RUnlock()
	var engines []extraEngine
	for _, s := range specs {
		if !s.enabled() || !s.supports(timeRange) {
			continue
		}
		s := s
		engines = append(engines, extraEngine{
			label:   s.label,
			limiter: s.limiter(),
			run: func(ctx context.Context, d search.BrowserDoer) ([]SearxngResult, error) {
				return s.search(ctx, d, query, language, timeRange)
			},
		})
	}
	return engines
}

// extraOutcome is one engine's result of a fan-out.
type extraOutcome struct {
	results []SearxngResult
	stats   search.DirectStats
}

// searchExtraDirect runs the enabled extra engines concurrently and returns one
// rank-list per engine that produced results, plus the combined stats. Stats
// follow the DirectStats contract: Attempted == OK + Empty + Failed, and a
// rationed leg is Shed, outside Attempted.
func searchExtraDirect(ctx context.Context, query, language, timeRange string) ([][]SearxngResult, search.DirectStats) {
	engines := extraEngines(query, language, timeRange)
	if len(engines) == 0 {
		return nil, search.DirectStats{}
	}
	doer := extraDirectDoer()
	if isNilDoer(doer) {
		labels := make([]string, len(engines))
		for i, e := range engines {
			labels[i] = e.label
		}
		slog.Warn("search extra: dedicated extra client not built, skipping engines", slog.Any("engines", labels))
		return nil, search.DirectStats{}
	}
	outs := make([]extraOutcome, len(engines))
	var wg sync.WaitGroup
	for i, e := range engines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outs[i] = runExtraEngine(ctx, e, doer)
		}()
	}
	wg.Wait()

	var sets [][]SearxngResult
	var total search.DirectStats
	for _, o := range outs {
		if len(o.results) > 0 {
			sets = append(sets, o.results)
		}
		total.Attempted += o.stats.Attempted
		total.OK += o.stats.OK
		total.Empty += o.stats.Empty
		total.Failed += o.stats.Failed
		total.Shed += o.stats.Shed
	}
	return sets, total
}

// isNilDoer reports whether d is nil or an interface holding a nil pointer.
func isNilDoer(d search.BrowserDoer) bool {
	if d == nil {
		return true
	}
	v := reflect.ValueOf(d)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// extraLegTimeout is the per-engine deadline: the configured per-source
// timeout, so the extra engines run under the same bound as Bing.
func extraLegTimeout() time.Duration {
	if cfg.SearchPerSourceTimeout > 0 {
		return cfg.SearchPerSourceTimeout
	}
	return defaultExtraLegTimeout
}

// runExtraEngine paces, runs and classifies one engine behind the shared
// direct-source breaker. An open breaker skips the engine before any pacing
// wait or request instead of costing a full per-source deadline; the skip is
// counted like a skipped vendored engine (breaker_open outcome, Shed, outside
// Attempted) and, like there, logged only as a state change by OnStateChange.
// An admitted leg reports exactly one verdict from its own outcome
// (extraLegVerdict); a leg with no verdict releases its slot through the
// errNoVerdict exclusion.
//
// BrowserDoer.Do takes no context, so the call runs in a goroutine and the
// leg returns when the deadline fires; the request itself is closed by the
// client-level deadline of extraClient (same duration), not by legCtx.
// resultCh is buffered so the goroutine can always finish.
func runExtraEngine(ctx context.Context, e extraEngine, d search.BrowserDoer) extraOutcome {
	done, admitted := directBreakers.admit(e.label)
	if !admitted {
		recordExtraOutcome(e.label, outcomeBreakerOpen)
		return extraOutcome{stats: search.DirectStats{Shed: 1}}
	}
	v := verdictNone
	defer func() { v.report(done) }()

	legCtx, cancel := context.WithTimeout(ctx, extraLegTimeout())
	defer cancel()

	if err := waitExtraPacing(legCtx, e); err != nil {
		// Rationed before any request was issued: deliberate shed, not an attempt.
		recordExtraOutcome(e.label, outcomeShed)
		slog.Info("search source shed (pacing wait ended)", slog.String("source", e.label), slog.Any("error", err))
		return extraOutcome{stats: search.DirectStats{Shed: 1}}
	}

	start := time.Now()
	type legResult struct {
		res []SearxngResult
		err error
	}
	resultCh := make(chan legResult, 1)
	go func() {
		res, err := e.run(legCtx, d)
		resultCh <- legResult{res, err}
	}()
	var res []SearxngResult
	var err error
	select {
	case r := <-resultCh:
		res, err = r.res, r.err
	case <-legCtx.Done():
		err = context.Cause(legCtx)
	}
	observeExtraDuration(e.label, time.Since(start))
	v = extraLegVerdict(ctx, err)
	return classifyExtra(e.label, res, err)
}

// extraLegVerdict folds a leg's outcome into the breaker's verdict, mirroring
// the vendored tally's rules at leg granularity: the caller's ctx ending — or
// a cancellation reaching the engine — is never the engine's fault; the leg's
// own deadline expiring or the engine returning an error is a failure, except
// a 429, which is a pace signal and gives no verdict; a
// returned page, even an empty one, is a success.
func extraLegVerdict(ctx context.Context, err error) verdict {
	switch {
	case ctx.Err() != nil, errors.Is(err, context.Canceled):
		return verdictNone
	case errors.Is(err, errHTTP429):
		return verdictNone // pace signal: neither trips the breaker nor closes it
	case err != nil:
		return verdictFailure
	default:
		return verdictSuccess
	}
}

// waitExtraPacing waits on the engine's limiter and the shared per-engine
// pacer. Either failing (context ended before a slot) means no request is sent.
func waitExtraPacing(ctx context.Context, e extraEngine) error {
	if e.limiter != nil {
		if err := e.limiter.Wait(ctx); err != nil {
			return err
		}
	}
	if scraperPacer != nil {
		return scraperPacer.Wait(ctx, e.label)
	}
	return nil
}

// classifyExtra records the metric and log line for a finished leg and returns
// its stats, mirroring the vendored collectResults accounting.
func classifyExtra(label string, res []SearxngResult, err error) extraOutcome {
	out := extraOutcome{stats: search.DirectStats{Attempted: 1}}
	var rl *websearch.ErrRateLimited
	if errors.Is(err, errHTTP429) {
		recordRateLimited(label)
	}
	switch {
	case errors.As(err, &rl):
		out.stats.Failed = 1
		recordExtraOutcome(label, outcomeCaptcha)
		slog.Warn("search source captcha/rate-limited", slog.String("source", label))
	case err != nil:
		out.stats.Failed = 1
		recordExtraOutcome(label, outcomeFail)
		slog.Warn("search source failed", slog.String("source", label), slog.Any("error", err))
	case len(res) == 0:
		out.stats.Empty = 1
		recordExtraOutcome(label, outcomeEmpty)
		slog.Info("search source empty", slog.String("source", label))
	default:
		out.stats.OK = 1
		out.results = res
		recordExtraOutcome(label, outcomeOK)
		slog.Info("search source results", slog.String("source", label), slog.Int("count", len(res)))
	}
	return out
}

// recordExtraOutcome bumps the same per-source outcome counter the vendored
// fan-out uses, so Yahoo and Keenable appear in source_result_total.
func recordExtraOutcome(source, outcome string) {
	recordSourceResult(source, outcome)
}

// observeExtraDuration records the per-source latency histogram.
func observeExtraDuration(source string, d time.Duration) {
	if reg == nil {
		return
	}
	reg.ObserveSeconds(kitmetrics.Label(metricSourceDuration, "source", source), d)
}
