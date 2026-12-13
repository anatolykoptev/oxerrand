package engine

// direct_breaker.go — per-engine circuit breaker for the direct scrapers.
//
// A dead engine used to cost a full per-source timeout (6 s) on every research
// call. After N consecutive failed SearchDirect calls an engine is skipped (its
// direct leg) for a cooldown; then exactly one probe call decides whether it
// comes back. The ox escalation tier is NOT gated: it has its own admission
// (BlockCache, the ox domain breaker, the per-source budget), and a verdict taken
// from the direct requests says nothing about whether escalation works — it may
// be the engine's only working path.
//
// State machine: sony/gobreaker/v2 TwoStepCircuitBreaker. Allow() returns a
// done(err) callback bound to the breaker GENERATION, so a verdict that arrives
// after the breaker changed state (a slow call finishing during a later probe)
// is ignored instead of clearing the cooldown; an errNoVerdict outcome is
// configured as an exclusion, which releases a half-open request slot without
// counting a success or a failure. Every admitted call reports exactly once.
//
// Signal. go-engine's SearchDirect reports only aggregate DirectStats, so the
// per-engine verdict is taken from the transport: every request an engine makes
// through the BrowserDoer is tallied per call (tallyDoer). A call is
//   - SUCCESS  when at least one request got a <400 answer;
//   - FAILURE  when it had requests and none did: a transport error (incl. the
//     client's own timeout), a 4xx/5xx other than 429, or a request still
//     pending when the call had run to 3/4 of the per-source deadline (the
//     engine's OWN timeout);
//   - NO VERDICT for a 429: it is a pace signal (we asked too fast), not a dead
//     engine, so it neither trips the breaker nor counts toward closing it. It
//     is counted in source_rate_limited_total{source}, a separate series: the
//     source_result_total outcomes (and the alerts summing them) are unchanged;
//   - NO VERDICT when no request was issued, when the request was cancelled by
//     an early return before its deadline, and for EVERY engine when the
//     caller's ctx ended (cancelled client, or a parent deadline shorter than the
//     per-source one) — none of that is the engine's fault.
//
// Blind spots (they need a hook inside go-engine):
//   - a 200 response carrying a captcha / anti-bot page reads as success here;
//     those engines are already handled by go-engine's BlockCache.
//   - Yandex uses its own HTTP client, not the BrowserDoer, so no transport
//     verdict exists for it. It is an explicit exemption (exemptEngines), and a
//     test fails when an enabled vendored engine is neither guarded nor exempt.
//
// A skipped engine is counted as source_result_total{source,outcome=breaker_open}
// and in DirectStats.Shed (a deliberate shed is not an attempt, so it cannot trip
// the all-blocked ErrSourcesBlocked signal). State changes are logged once, from
// OnStateChange.
//
// Engines living outside DirectConfig (direct_extra.go: Yahoo, Keenable, and
// anything registered later) admit through the same registry. Their verdict
// comes from the leg's own outcome — the extra fan-out sees each engine's
// error directly, so it needs no transport tally. An open breaker skips the
// leg before the pacing wait, with the same breaker_open/Shed accounting.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sony/gobreaker/v2"

	"github.com/anatolykoptev/go-engine/search"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	"github.com/anatolykoptev/go-stealth"
)

const (
	engineDDG = "ddg"

	// breakerPerSourceDefault mirrors go-engine's (unexported) per-source
	// timeout default, used when SEARCH_PER_SOURCE_TIMEOUT is unset.
	breakerPerSourceDefault = 6 * time.Second

	// directBreakerFallbackOpen is the cooldown when config leaves it unset.
	directBreakerFallbackOpen = 60 * time.Second

	// Upper bounds for the env knobs (see clampDirectBreaker).
	maxDirectBreakerThreshold = 100
	maxDirectBreakerOpenSecs  = 3600

	// outcomeBreakerOpen is the source_result_total outcome for a skipped engine.
	outcomeBreakerOpen = "breaker_open"
	// outcomeNonEnglish and outcomeNoASCIILetter are the source_result_total
	// outcomes for a Marginalia language-gate skip.
	outcomeNonEnglish    = "non_english"
	outcomeNoASCIILetter = "no_ascii_letter"

	// metricSourceResult is go-engine's per-source outcome counter.
	metricSourceResult = "source_result_total"
)

// Verdict sentinels handed to done(err).
var (
	// errEngineFailed marks a failed call.
	errEngineFailed = errors.New("direct engine call failed")
	// errNoVerdict marks a call that says nothing about the engine; the breaker
	// treats it as an exclusion (IsExcluded).
	errNoVerdict = errors.New("direct engine call: no verdict")
)

// breakerDeadline is the per-source deadline the direct fan-out applies.
func breakerDeadline() time.Duration {
	if cfg.SearchPerSourceTimeout > 0 {
		return cfg.SearchPerSourceTimeout
	}
	return breakerPerSourceDefault
}

// directBreakers is nil when the breaker is disabled (threshold 0) or Init has
// not run — every method then behaves as if the breaker were absent.
var directBreakers *engineBreakers

type engineBreakers struct {
	mu        sync.Mutex
	m         map[string]*gobreaker.TwoStepCircuitBreaker[struct{}]
	threshold uint32
	open      time.Duration
}

func newEngineBreakers(threshold uint32, open time.Duration) *engineBreakers {
	return &engineBreakers{
		m:         make(map[string]*gobreaker.TwoStepCircuitBreaker[struct{}]),
		threshold: threshold,
		open:      open,
	}
}

// clampDirectBreaker validates the env-sourced knobs: a threshold <= 0 disables
// the breaker, an absurd threshold (a wrapped uint32 would never trip) or an
// absurd cooldown is clamped to its maximum with a warning.
func clampDirectBreaker(threshold, openSecs int) (uint32, time.Duration) {
	if threshold <= 0 {
		return 0, 0
	}
	if threshold > maxDirectBreakerThreshold {
		slog.Warn("DIRECT_BREAKER_THRESHOLD out of range — clamped",
			slog.Int("configured", threshold), slog.Int("max", maxDirectBreakerThreshold))
		threshold = maxDirectBreakerThreshold
	}
	open := time.Duration(openSecs) * time.Second
	switch {
	case openSecs <= 0:
		open = directBreakerFallbackOpen
	case openSecs > maxDirectBreakerOpenSecs:
		slog.Warn("DIRECT_BREAKER_OPEN_SECS out of range — clamped",
			slog.Int("configured", openSecs), slog.Int("max", maxDirectBreakerOpenSecs))
		open = time.Duration(maxDirectBreakerOpenSecs) * time.Second
	}
	return uint32(threshold), open //nolint:gosec // G115: 1..maxDirectBreakerThreshold
}

// initDirectBreakers builds directBreakers from config. Called from Init().
func initDirectBreakers() {
	directBreakers = nil
	threshold, open := clampDirectBreaker(cfg.DirectBreakerThreshold, cfg.DirectBreakerOpenSecs)
	if threshold == 0 {
		slog.Info("direct-engine breaker disabled (DIRECT_BREAKER_THRESHOLD<=0)")
		return
	}
	directBreakers = newEngineBreakers(threshold, open)
	slog.Info("direct-engine breaker enabled",
		slog.Uint64("threshold", uint64(threshold)),
		slog.Duration("cooldown", open))
}

func (e *engineBreakers) get(label string) *gobreaker.TwoStepCircuitBreaker[struct{}] {
	e.mu.Lock()
	defer e.mu.Unlock()
	if b, ok := e.m[label]; ok {
		return b
	}
	threshold := e.threshold
	b := gobreaker.NewTwoStepCircuitBreaker[struct{}](gobreaker.Settings{
		Name:        label,
		MaxRequests: 1, // one probe in half-open
		Timeout:     e.open,
		ReadyToTrip: func(c gobreaker.Counts) bool { return c.ConsecutiveFailures >= threshold },
		IsExcluded:  func(err error) bool { return errors.Is(err, errNoVerdict) },
		OnStateChange: func(name string, from, to gobreaker.State) {
			if to == gobreaker.StateOpen {
				slog.Warn("direct-engine breaker open: engine skipped until probe",
					slog.String("engine", name), slog.String("from", from.String()))
				return
			}
			slog.Info("direct-engine breaker state change",
				slog.String("engine", name), slog.String("from", from.String()), slog.String("to", to.String()))
		},
	})
	e.m[label] = b
	return b
}

// admit asks the breaker for one call. A non-nil done MUST be called exactly
// once with the call's verdict; a nil done with ok=true means "no breaker".
// A label outside the registry runs unguarded (fail-open): an oversight must
// never silently disable a working engine.
func (e *engineBreakers) admit(label string) (done func(error), ok bool) {
	if e == nil || !directSourceRegistered(label) {
		return func(error) {}, true
	}
	done, err := e.get(label).Allow()
	if err != nil {
		return nil, false
	}
	return done, true
}

// verdict is the outcome of one engine call as seen by the breaker.
type verdict int

const (
	verdictNone verdict = iota
	verdictSuccess
	verdictFailure
)

// report turns a verdict into the done() argument.
func (v verdict) report(done func(error)) {
	switch v {
	case verdictSuccess:
		done(nil)
	case verdictFailure:
		done(errEngineFailed)
	default:
		done(errNoVerdict)
	}
}

// engineLabels is the set of vendored engines the breaker covers, DERIVED
// from search.DirectConfig: every exported bool field is a source switch and
// its lower-cased name is the engine label. A source added to go-engine is
// covered with no list edit here. Engines outside DirectConfig (Yahoo,
// Keenable) join the breaker set through registerDirectSource instead.
var engineLabels = sortedKeys(engineSwitches(&search.DirectConfig{}))

// exemptEngines lists vendored engines that run in SearchDirect's job list but
// cannot be guarded, with the reason. They are gated by a non-bool config field
// (so engineLabels cannot see them) and report no request through the BrowserDoer
// (so the tally cannot give a verdict). TestEveryDirectJobIsGuardedOrExempt takes
// its ground truth from the vendor's own job list and fails when an enabled
// engine is in neither set, or an entry here is stale.
var exemptEngines = map[string]string{
	"yandex": "own HTTP client, no BrowserDoer request to tally; capped by YANDEX_MONTHLY_LIMIT",
}

// registeredExtraSources names the direct engines declared outside
// search.DirectConfig via registerExtraEngine (direct_extra.go). With
// engineLabels it forms the whole breaker set: admit guards exactly the
// sources that registered, so coverage follows registration rather than a
// parallel hand-written list.
var (
	sourcesMu              sync.RWMutex
	registeredExtraSources = map[string]struct{}{}
)

// registerDirectSource adds label to the breaker-guarded set. Idempotent.
func registerDirectSource(label string) {
	sourcesMu.Lock()
	defer sourcesMu.Unlock()
	registeredExtraSources[label] = struct{}{}
}

// unregisterDirectSource removes label from the breaker-guarded set: the
// inverse of registerDirectSource, called by an extra engine's unregister.
func unregisterDirectSource(label string) {
	sourcesMu.Lock()
	defer sourcesMu.Unlock()
	delete(registeredExtraSources, label)
}

// directSourceRegistered reports whether label is a breaker-guarded direct
// source: a vendored engine label or a registered extra engine.
func directSourceRegistered(label string) bool {
	if slices.Contains(engineLabels, label) {
		return true
	}
	sourcesMu.RLock()
	defer sourcesMu.RUnlock()
	_, ok := registeredExtraSources[label]
	return ok
}

func sortedKeys(m map[string]*bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// hostAliases names the engines whose request host does not carry the engine
// label as a dot-delimited token (api.yep.com, www.bing.com, search.yahoo.com,
// en.wikipedia.org, api.marginalia.nu ... all do). A source whose host carries
// neither is unattributable, which fails open: it never trips.
var hostAliases = map[string]string{engineDDG: "duckduckgo"}

// engineForURL attributes a request to an engine label by matching the label
// against the dot-delimited tokens of the host.
func engineForURL(rawURL string) string {
	host := rawURL
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host = host[:i]
	}
	tokens := strings.Split(strings.ToLower(host), ".")
	for _, label := range engineLabels {
		if slices.Contains(tokens, label) {
			return label
		}
		if alias, ok := hostAliases[label]; ok && slices.Contains(tokens, alias) {
			return label
		}
	}
	return ""
}

// directRun is the per-call state of the breaker around one SearchDirect call.
type directRun struct {
	dones   map[string]func(error) // admitted engines -> their done callback
	tally   *tallyDoer
	skipped []string
}

// engineSwitches reaches each engine's enable flag: every exported bool field of
// the config, keyed by its lower-cased name.
func engineSwitches(c *search.DirectConfig) map[string]*bool {
	out := make(map[string]*bool)
	v := reflect.ValueOf(c).Elem()
	for i, t := 0, v.Type(); i < t.NumField(); i++ {
		if f := t.Field(i); f.IsExported() && f.Type.Kind() == reflect.Bool {
			if flag, ok := v.Field(i).Addr().Interface().(*bool); ok {
				out[strings.ToLower(f.Name)] = flag
			}
		}
	}
	return out
}

// Doer fields the wrapping rules treat specially (see wrapDoers).
const (
	doerPrimary  = "Browser"
	doerFallback = "FallbackBrowser"
)

var browserDoerType = reflect.TypeOf((*search.BrowserDoer)(nil)).Elem()

// doerFields reaches every BrowserDoer field of the config (Browser,
// FallbackBrowser, MojeekBrowser, and any added later), keyed by field name.
func doerFields(c *search.DirectConfig) map[string]*search.BrowserDoer {
	out := make(map[string]*search.BrowserDoer)
	v := reflect.ValueOf(c).Elem()
	for i, t := 0, v.Type(); i < t.NumField(); i++ {
		if f := t.Field(i); f.IsExported() && f.Type == browserDoerType {
			if p, ok := v.Field(i).Addr().Interface().(*search.BrowserDoer); ok {
				out[f.Name] = p
			}
		}
	}
	return out
}

// begin gates every enabled engine of c (a per-call copy) and wraps every doer
// the config carries to tally per-engine outcomes. Returns nil when the breaker
// is off.
func (e *engineBreakers) begin(c *search.DirectConfig) *directRun {
	if e == nil {
		return nil
	}
	r := &directRun{dones: make(map[string]func(error)), tally: newTallyDoer()}
	for label, flag := range engineSwitches(c) {
		if !*flag {
			continue
		}
		// An engine the BlockCache marks is never called directly (the vendor
		// skips it) and its working path is ox escalation. Leave it entirely
		// alone: switching its flag off could leave no source on, and then
		// SearchDirect returns before runOxEscalation, discarding that path.
		if c.BlockCache != nil && c.BlockCache.IsBlocked(label) {
			continue
		}
		done, ok := e.admit(label)
		if !ok {
			*flag = false
			r.skipped = append(r.skipped, label)
			continue
		}
		r.dones[label] = done
	}
	r.wrapDoers(c)
	return r
}

// wrapDoers wraps every non-nil doer field. The wrapper must stay invisible to
// go-engine's browser plumbing:
//   - a typed-nil doer (no proxy pool) is NOT wrapped: wrapped, it would defeat
//     newDualBrowser's nil guard and the fallback would call Do on a nil
//     *stealth.BrowserClient;
//   - a doer the vendor hands straight to ChromeHeadersFor (every one except the
//     fallback, and the primary when a fallback exists, where the vendor passes
//     its dual wrapper) would no longer be seen as a *stealth.BrowserClient and
//     would get the default-profile User-Agent over its own TLS profile, so the
//     wrapper re-applies the client's identity User-Agent (see identityHeaders).
func (r *directRun) wrapDoers(c *search.DirectConfig) {
	fields := doerFields(c)
	fb := fields[doerFallback]
	hasFallback := fb != nil && !nilDoer(*fb)
	for name, p := range fields {
		if nilDoer(*p) {
			continue // left exactly as it came: the vendor's own nil guards see it
		}
		ua := ""
		if name != doerFallback && (name != doerPrimary || !hasFallback) {
			ua = identityUserAgent(*p)
		}
		*p = r.tally.wrap(*p, ua)
	}
}

// nilDoer reports a nil interface or one holding a typed-nil pointer.
func nilDoer(d search.BrowserDoer) bool {
	if d == nil {
		return true
	}
	rv := reflect.ValueOf(d)
	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

// identityUserAgent is the User-Agent paired with d's TLS profile, or "" when d
// is not a stealth client.
func identityUserAgent(d search.BrowserDoer) string {
	if bc, ok := d.(*stealth.BrowserClient); ok && bc != nil {
		return bc.Identity().UserAgent
	}
	return ""
}

func recordSourceResult(source, outcome string) {
	if reg == nil {
		return
	}
	reg.Incr(kitmetrics.Label(metricSourceResult, "source", source, "outcome", outcome))
}

// finish reports one verdict per admitted engine and returns the skip count
// (also counted per engine in source_result_total). callerGone means the
// caller's own ctx ended: whatever the requests did then is not the engine's
// verdict.
//
// With the breaker off (DIRECT_BREAKER_THRESHOLD=0) begin returns nil and
// finish never runs: the tally is never installed, so a vendored engine's 429
// is NOT counted in source_rate_limited_total in that mode — the series only
// covers vendored engines while the breaker is on. (The extra engines, Yahoo
// and Keenable, count their own 429s in classifyExtra regardless.)
func (r *directRun) finish(callerGone bool, deadline time.Duration) int {
	if r == nil {
		return 0
	}
	for label, done := range r.dones {
		v := verdictNone
		if !callerGone {
			v = r.tally.verdict(label, deadline)
		}
		v.report(done)
		if r.tally.rateLimited(label) {
			recordRateLimited(label)
		}
	}
	for _, label := range r.skipped {
		recordSourceResult(label, outcomeBreakerOpen)
	}
	return len(r.skipped)
}

// searchDirectFn is the seam for the vendor fan-out (tests inject a panic).
var searchDirectFn = search.SearchDirect

// runDirectGuarded is search.SearchDirect behind the per-engine breaker. A panic
// on this goroutine (a recovering caller such as net/http keeps the process
// alive) must not strand the admitted calls: their half-open slots are released
// with no verdict, then the panic continues.
func runDirectGuarded(ctx context.Context, dcfg search.DirectConfig, query, language string) ([]SearxngResult, search.DirectStats) {
	run := directBreakers.begin(&dcfg)
	defer func() {
		if r := recover(); r != nil {
			run.finish(true, breakerDeadline())
			panic(r)
		}
	}()
	res, stats := searchDirectFn(ctx, dcfg, query, language)
	stats.Shed += run.finish(ctx.Err() != nil, breakerDeadline())
	return res, stats
}

// --- per-call request tally --------------------------------------------------

type engineTally struct {
	ok, bad int
	limited int         // 429 answers: a pace signal, no verdict
	pending []time.Time // start times of requests that have not returned
}

// tallyDoer counts, per engine, how a call's requests ended. One tallyDoer
// serves one SearchDirect call.
type tallyDoer struct {
	mu  sync.Mutex
	per map[string]*engineTally
	now func() time.Time
}

func newTallyDoer() *tallyDoer {
	return &tallyDoer{per: make(map[string]*engineTally), now: time.Now}
}

func (t *tallyDoer) wrap(inner search.BrowserDoer, userAgent string) search.BrowserDoer {
	tb := &tallyBrowser{inner: inner, t: t, userAgent: userAgent}
	// A doer that describes its own browser gets the variant that forwards
	// RequestHeaders; a plain wrapper leaves the identity decision to go-engine.
	if _, ok := inner.(requestHeadersSource); ok && !nilDoer(inner) {
		return &tallyHeadersBrowser{tb}
	}
	return tb
}

func (t *tallyDoer) begin(label string) time.Time {
	start := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.per[label]
	if e == nil {
		e = &engineTally{}
		t.per[label] = e
	}
	e.pending = append(e.pending, start)
	return start
}

// Request outcomes. A request that ended on context.Canceled was cancelled by
// someone else: it says nothing about the engine. A DeadlineExceeded is the
// client's own timeout (the doer takes no ctx) and counts as a failure.
const (
	reqOK = iota
	reqBad
	reqCancelled
	reqRateLimited // HTTP 429: neither a success nor a failure of the engine
)

func (t *tallyDoer) end(label string, start time.Time, outcome int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.per[label]
	if i := slices.Index(e.pending, start); i >= 0 {
		e.pending = slices.Delete(e.pending, i, i+1)
	}
	switch outcome {
	case reqOK:
		e.ok++
	case reqBad:
		e.bad++
	case reqRateLimited:
		e.limited++
	}
}

// rateLimited reports whether label's call ended on 429 answers only: nothing
// succeeded and nothing failed. The vendored fan-out files such a call under
// outcome=empty (SearchWikipediaDirect returns nil, nil on 429); finish counts it
// in source_rate_limited_total, because the vendor files it under outcome=empty
// and that outcome must keep its meaning.
func (t *tallyDoer) rateLimited(label string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.per[label]
	return e != nil && e.limited > 0 && e.ok == 0 && e.bad == 0
}

// verdict folds a call's tally into the breaker's view of the engine.
func (t *tallyDoer) verdict(label string, deadline time.Duration) verdict {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.per[label]
	switch {
	case e == nil:
		return verdictNone
	case e.ok > 0:
		return verdictSuccess
	case e.bad > 0:
		return verdictFailure
	case e.limited > 0:
		return verdictNone // 429 answers only: a pace signal, not an engine verdict
	}
	// Only unanswered requests: a failure iff one was still pending when the
	// call had run (nearly) to the per-source deadline — a quarter is allowed
	// for the pacing wait before the request started. A younger one was
	// cancelled by an early return: no verdict.
	now := t.now()
	for _, start := range e.pending {
		if now.Sub(start) >= deadline-deadline/4 {
			return verdictFailure
		}
	}
	return verdictNone
}

type tallyBrowser struct {
	inner     search.BrowserDoer
	t         *tallyDoer
	userAgent string // when set, replaces the request's user-agent (see begin)
}

// Do forwards the request and tallies its outcome. A panic inside the inner
// doer is recorded as a failed request and re-raised, so the tally never keeps a
// request pending that the caller will not see finish.
func (b *tallyBrowser) Do(method, url string, headers map[string]string, body io.Reader) ([]byte, map[string]string, int, error) {
	if b.userAgent != "" {
		headers = identityHeaders(headers, b.userAgent)
	}
	label := engineForURL(url)
	if label == "" {
		return b.inner.Do(method, url, headers, body)
	}
	start := b.t.begin(label)
	outcome := reqBad
	defer func() {
		if r := recover(); r != nil {
			b.t.end(label, start, reqBad)
			panic(r)
		}
	}()
	data, hdr, status, err := b.inner.Do(method, url, headers, body)
	switch {
	case errors.Is(err, context.Canceled):
		outcome = reqCancelled
	case err == nil && status == http.StatusTooManyRequests:
		outcome = reqRateLimited
	case err == nil && status < http.StatusBadRequest:
		outcome = reqOK
	}
	b.t.end(label, start, outcome)
	return data, hdr, status, err
}

// requestHeadersSource mirrors the vendored go-engine's chromehdr.Source
// interface (an internal package, so it cannot be imported): a doer that can
// describe the browser it presents.
type requestHeadersSource interface {
	RequestHeaders(opts stealth.HeaderOptions) (stealth.RequestHeaders, error)
}

// tallyHeadersBrowser is the wrapper variant for an inner doer that describes
// its own browser identity. RequestHeaders exists only here: a plain
// *tallyBrowser does not satisfy requestHeadersSource, so go-engine resolves
// the default identity itself instead of the wrapper duplicating that policy.
type tallyHeadersBrowser struct{ *tallyBrowser }

// RequestHeaders forwards to the wrapped client's own identity, so go-engine
// builds request headers that agree with the client's TLS handshake instead of
// the default identity.
func (b *tallyHeadersBrowser) RequestHeaders(opts stealth.HeaderOptions) (stealth.RequestHeaders, error) {
	src, ok := b.inner.(requestHeadersSource)
	if !ok {
		return stealth.RequestHeaders{}, errors.New("tallyHeadersBrowser: inner doer does not describe itself")
	}
	return src.RequestHeaders(opts)
}

// identityHeaders returns h with the client's identity User-Agent in place of
// the vendor's default-profile one. A User-Agent the caller chose on purpose
// (Reddit OAuth sends its registered RedditUserAgent) is left alone: only an
// absent UA or exactly the default-profile one is replaced. h is not mutated.
func identityHeaders(h map[string]string, ua string) map[string]string {
	def := stealth.UserAgentForProfile(stealth.ProfileChrome131)
	out := make(map[string]string, len(h)+1)
	for k, v := range h {
		if strings.EqualFold(k, "user-agent") {
			if v != def {
				return h // caller-supplied: keep
			}
			continue
		}
		out[k] = v
	}
	out["user-agent"] = ua
	return out
}
