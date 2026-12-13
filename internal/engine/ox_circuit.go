package engine

// ox_circuit.go — per-engine 429-aware circuit breaker + request pacing
// for every ox-browser outbound call (/fetch, /read, /fetch-smart).
//
// Replaces the hand-rolled global oxCircuit (browser.go) with go-kit/breaker keyed
// per target domain, so a rate-limited engine (Brave 429) does not fast-fail a
// healthy one (DuckDuckGo/Bing). Two breaker pools per domain distinguish the
// failure class:
//   - rl (rate-limit): an upstream 429/403 means the engine is refusing us → long
//     cooldown (OX_FETCH_CIRCUIT_OPEN_SECS, default 30s).
//   - trans (transport): a timeout / network error means the service is slow →
//     short cooldown (OX_FETCH_CIRCUIT_TRANS_OPEN_SECS, default 5s).
// Both cooldowns are derived from breaker.Options, not bare constants.
//
// Fallback rule (F3): when oxExecute returns ErrOpen, fetchWithOxBrowser decides
// whether to retry via renderer /render based on the breaker CLASS:
//   - Rate-limit breaker open → NO wowa fallback. renderer's Chrome egresses from
//     the same IP, and the engine rate-limits by IP. Re-firing at Brave through
//     Chrome is the same offence from the same address; the breaker exists
//     precisely to stop it. Return the error.
//   - Transport breaker open → the fallback is legitimate (ox-browser's HTTP
//     stack is failing where Chrome may not), but it must still pace. Call
//     pacer.Wait(ctx, oxDomain(url)) before the /render POST. Same domain, same
//     spacing obligation.
//
// /fetch-smart is reached indirectly: init.go wires fetch.WithOxBrowser to a
// local guard proxy (ox_guard_proxy.go) that forwards go-engine's fallback
// POSTs through oxExecute. This closes the gap where /fetch-smart previously
// bypassed the guard entirely (finding F1). The proxy is endpoint-agnostic.
//
// Pacing uses go-kit/pacing.KeyedPacer — the canonical per-key pacing primitive
// for the go-* fleet (go-stealth/ratelimit.KeyedPacer is now a type alias to it).
// Pacing is keyed by the same domain as the breaker. The breaker gate runs BEFORE
// pacing so a request the breaker rejects returns immediately without paying the
// pace delay.
//
// What pacing does and does NOT do (finding F2): the pacer spaces OUR dispatches
// to ox-browser. The real outbound request leaves from ox-browser itself, which
// has its own per-domain limiter and may serve other fleet consumers concurrently.
// The pacer therefore reduces our contribution to ox-browser's inbound load; it
// cannot deliver "human-like pacing from the engine's perspective" — the engine's
// view of us is shaped by ox-browser's egress, not our dispatch spacing.

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"sync"
	"time"

	"github.com/anatolykoptev/go-kit/breaker"
	"github.com/anatolykoptev/go-kit/pacing"
)

// oxUpstreamStatusError carries the HTTP status ox-browser surfaced for the
// upstream target. ox-browser returns {body, status, error}; a non-200 status
// reaches us here. 429/403 classify as rate-limit (long cooldown); other non-200
// statuses classify as transport (short cooldown).
type oxUpstreamStatusError struct {
	Status int
	URL    string
}

func (e *oxUpstreamStatusError) Error() string {
	return fmt.Sprintf("ox fetch: upstream status %d (url=%s)", e.Status, e.URL)
}

// isOxRateLimitErr reports whether err is an upstream 429/403 — the engine
// actively refusing us, deserving a long cooldown.
func isOxRateLimitErr(err error) bool {
	var se *oxUpstreamStatusError
	if errors.As(err, &se) {
		return se.Status == 429 || se.Status == 403
	}
	return false
}

// oxBreakerClassRL / oxBreakerClassTrans are the breaker class labels used in
// errors, logs, and metric labels.
const (
	oxBreakerClassRL    = "rl"
	oxBreakerClassTrans = "trans"
)

// oxErrOpen wraps breaker.ErrOpen with the class (rl|trans) and domain so
// callers can tell WHICH breaker rejected. errors.Is(err, breaker.ErrOpen)
// still returns true via Unwrap.
type oxErrOpen struct {
	Class  string
	Domain string
}

func (e *oxErrOpen) Error() string {
	return fmt.Sprintf("breaker: open (class=%s domain=%s)", e.Class, e.Domain)
}

func (e *oxErrOpen) Unwrap() error { return breaker.ErrOpen }

// PaceSpec is a per-domain pacing spec: Min is the hard floor between consecutive
// same-domain dispatches to ox-browser, Jitter adds [0, Jitter) randomness on top.
// This spaces OUR requests to ox-browser; it does not pace the engine's view of
// us (the real outbound request leaves from ox-browser, which has its own
// per-domain limiter — finding F2).
type PaceSpec struct {
	Min    time.Duration
	Jitter time.Duration
}

// oxPacerRegistry holds one pacing.KeyedPacer per target domain, built lazily
// from the per-domain specs (and a default for unlisted domains). This is config
// plumbing over the canonical KeyedPacer primitive — not a hand-rolled pacer.
// The pacer spaces our dispatches to ox-browser; see PaceSpec doc for scope.
//
// Bounded (F3 re-review): per-host keying on /read would mint a pacer per
// article host with no eviction. The LRU cap (oxBreakerPoolCap) bounds the
// pacer map the same way the breaker pool is bounded — a bad host affects
// only itself, and the map cannot grow forever.
type oxPacerRegistry struct {
	mu        sync.Mutex
	pacers    map[string]*pacing.KeyedPacer
	keys      map[string]*list.Element // LRU ordering
	order     *list.List               // front = most recently used
	specs     map[string]PaceSpec
	defMin    time.Duration
	defJitter time.Duration
	cap       int
}

// newOxPacerRegistry builds a pacer registry. specs maps target-domain → pacing
// spec; domains not in specs use defMin/defJitter. Both zero on the default ⇒
// unlisted domains are not paced (correct for arbitrary /read pages and test
// hosts).
func newOxPacerRegistry(specs map[string]PaceSpec, defMin, defJitter time.Duration) *oxPacerRegistry {
	out := make(map[string]PaceSpec, len(specs))
	for k, v := range specs {
		out[k] = v
	}
	return &oxPacerRegistry{
		pacers:    make(map[string]*pacing.KeyedPacer),
		keys:      make(map[string]*list.Element),
		order:     list.New(),
		specs:     out,
		defMin:    defMin,
		defJitter: defJitter,
		cap:       oxBreakerPoolCap,
	}
}

// Wait blocks until a request for domain may proceed or ctx is cancelled.
// Delegates to the domain's KeyedPacer.Wait, which honours context cancellation.
func (r *oxPacerRegistry) Wait(ctx context.Context, domain string) error {
	return r.pacerFor(domain).Wait(ctx, domain)
}

func (r *oxPacerRegistry) pacerFor(domain string) *pacing.KeyedPacer {
	r.mu.Lock()
	defer r.mu.Unlock()
	if el, ok := r.keys[domain]; ok {
		r.order.MoveToFront(el)
		return r.pacers[domain]
	}
	if len(r.pacers) >= r.cap {
		if oldest := r.order.Back(); oldest != nil {
			evictKey := oldest.Value.(string)
			r.order.Remove(oldest)
			delete(r.keys, evictKey)
			delete(r.pacers, evictKey)
		}
	}
	min, jit := r.defMin, r.defJitter
	if s, ok := r.specs[domain]; ok {
		min, jit = s.Min, s.Jitter
	}
	p := pacing.NewKeyedPacer(min, jit)
	r.pacers[domain] = p
	r.keys[domain] = r.order.PushFront(domain)
	return p
}

// snapshot returns the current set of pacer keys (for tests / diagnostics).
func (r *oxPacerRegistry) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.pacers))
	for k := range r.pacers {
		out = append(out, k)
	}
	return out
}

// breakerPool is the minimal interface both breaker.Pool and the bounded
// variant satisfy. oxCircuit uses this so /read can use per-article-host
// keying with an LRU eviction cap (boundedBreakerPool) while /fetch and
// /fetch-smart key by SERP engine domain (a bounded ~10 set that never
// triggers eviction). go-kit's breaker.Pool has no bounded variant — no
// Delete/eviction (see pool.go) — so /read's per-host keying would leak
// without this wrapper. That is a go-kit gap worth naming.
type breakerPool interface {
	Get(key string) *breaker.Breaker
	Snapshot() map[string]*breaker.Breaker
}

// oxBreakerPoolCap bounds the number of per-host breaker pairs + pacers.
// /read article hosts are thousands over weeks; without a cap the pool leaks.
// 256 is well above the ~10 SERP-engine domains (/fetch, /fetch-smart) so
// those never trigger eviction. A bad /read host affects only itself
// (per-host keying); LRU eviction removes the least-recently-accessed host
// when the cap is exceeded, so the map cannot grow forever.
const oxBreakerPoolCap = 256

// boundedBreakerPool is a breaker.Pool with an LRU eviction cap. go-kit's
// breaker.Pool has no bounded variant (no Delete/eviction), so per-host
// keying on /read would leak without this wrapper. Get moves the key to the
// front of the LRU list; when the cap is exceeded the least-recently-accessed
// breaker is evicted. A bad host affects only itself (per-host keying) while
// the map cannot grow forever (LRU cap).
type boundedBreakerPool struct {
	mu      sync.Mutex
	factory func(key string) breaker.Options
	m       map[string]*breaker.Breaker
	order   *list.List // front = most recently used
	keys    map[string]*list.Element
	cap     int
}

func newBoundedBreakerPool(factory func(key string) breaker.Options, cap int) *boundedBreakerPool {
	return &boundedBreakerPool{
		factory: factory,
		m:       make(map[string]*breaker.Breaker),
		order:   list.New(),
		keys:    make(map[string]*list.Element),
		cap:     cap,
	}
}

func (p *boundedBreakerPool) Get(key string) *breaker.Breaker {
	p.mu.Lock()
	defer p.mu.Unlock()
	if el, ok := p.keys[key]; ok {
		p.order.MoveToFront(el)
		return p.m[key]
	}
	if len(p.m) >= p.cap {
		if oldest := p.order.Back(); oldest != nil {
			evictKey := oldest.Value.(string)
			p.order.Remove(oldest)
			delete(p.keys, evictKey)
			delete(p.m, evictKey)
		}
	}
	b := breaker.New(p.factory(key))
	p.m[key] = b
	p.keys[key] = p.order.PushFront(key)
	return b
}

func (p *boundedBreakerPool) Snapshot() map[string]*breaker.Breaker {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]*breaker.Breaker, len(p.m))
	for k, v := range p.m {
		out[k] = v
	}
	return out
}

// oxCircuit is the per-domain breaker pair + pacer guarding ox-browser calls.
type oxCircuit struct {
	rl      breakerPool // rate-limit breaker (429/403 → long cooldown)
	trans   breakerPool // transport breaker (timeout/net → short cooldown)
	pacer   *oxPacerRegistry
	enabled bool
}

// newOxCircuit builds the breaker pools and pacer. rlOpen is the rate-limit
// cooldown, transOpen the transport cooldown, threshold the consecutive-fail trip
// count. Both cooldowns are derived from breaker.Options. OnTrip/OnRecover hooks
// are wired in both factories to emit slog.Warn + counters (F2 telemetry).
func newOxCircuit(rlOpen, transOpen time.Duration, threshold uint32, pacer *oxPacerRegistry, enabled bool) *oxCircuit {
	rlFactory := func(domain string) breaker.Options {
		r := reg // capture at factory call time (Get), not at goroutine fire time
		return breaker.Options{
			Name:          "ox-rl:" + domain,
			FailThreshold: threshold,
			OpenDuration:  rlOpen,
			OnTrip: func(string) {
				slog.Warn("ox-fetch circuit tripped",
					slog.String("class", oxBreakerClassRL),
					slog.String("domain", domain),
					slog.Duration("cooldown", rlOpen))
				r.Incr(fmt.Sprintf("%s{class=%s,domain=%s}",
					MetricOxCircuitTrips, oxBreakerClassRL, domain))
			},
			OnRecover: func(string) {
				slog.Info("ox-fetch circuit recovered",
					slog.String("class", oxBreakerClassRL),
					slog.String("domain", domain))
				r.Incr(fmt.Sprintf("%s{class=%s,domain=%s}",
					MetricOxCircuitRecovers, oxBreakerClassRL, domain))
			},
		}
	}
	transFactory := func(domain string) breaker.Options {
		r := reg // capture at factory call time (Get), not at goroutine fire time
		return breaker.Options{
			Name:          "ox-trans:" + domain,
			FailThreshold: threshold,
			OpenDuration:  transOpen,
			OnTrip: func(string) {
				slog.Warn("ox-fetch circuit tripped",
					slog.String("class", oxBreakerClassTrans),
					slog.String("domain", domain),
					slog.Duration("cooldown", transOpen))
				r.Incr(fmt.Sprintf("%s{class=%s,domain=%s}",
					MetricOxCircuitTrips, oxBreakerClassTrans, domain))
			},
			OnRecover: func(string) {
				slog.Info("ox-fetch circuit recovered",
					slog.String("class", oxBreakerClassTrans),
					slog.String("domain", domain))
				r.Incr(fmt.Sprintf("%s{class=%s,domain=%s}",
					MetricOxCircuitRecovers, oxBreakerClassTrans, domain))
			},
		}
	}
	return &oxCircuit{
		rl:      newBoundedBreakerPool(rlFactory, oxBreakerPoolCap),
		trans:   newBoundedBreakerPool(transFactory, oxBreakerPoolCap),
		pacer:   pacer,
		enabled: enabled,
	}
}

// oxCirc is constructed in Init() from config. nil (or enabled=false) ⇒ oxExecute
// falls through to the raw transport (tests that do not call Init rely on this).
var oxCirc *oxCircuit

// oxDomain returns the host of targetURL — the breaker/pacer key. Keying by the
// target host (the engine being fetched) means Brave 429ing opens Brave's breaker
// only, not DuckDuckGo's. Falls back to the raw string on parse failure.
func oxDomain(targetURL string) string {
	if u, err := url.Parse(targetURL); err == nil && u.Host != "" {
		return u.Host
	}
	return targetURL
}

// oxExecute runs fn through the per-domain breaker pair + pacer. It is the single
// guard every ox-browser caller goes through. Returns an *oxErrOpen (wrapping
// breaker.ErrOpen) carrying the class + domain when either breaker is open
// (fast-fail, no pacing, fn not invoked). Returns ctx.Err() when the context is
// cancelled mid-pace (no breaker slot consumed).
//
// Ordering: breaker gate (State — may transition open→half-open but does NOT
// consume a probe slot) → pace → Allow+Record around fn.
// The breaker gate runs BEFORE pacing so a rejected request does not wait the
// pace delay. Allow/Record are paired exactly once on each breaker (panic-safe).
func oxExecute(ctx context.Context, targetURL string, fn func() (string, error)) (string, error) {
	if oxCirc == nil || !oxCirc.enabled {
		return fn()
	}
	domain := oxDomain(targetURL)
	bRL := oxCirc.rl.Get(domain)
	bT := oxCirc.trans.Get(domain)

	// Pre-gate: fast-fail when either breaker is Open. State() may transition
	// open→half-open (it calls maybeTransitionToHalfOpen) but does NOT consume a
	// half-open probe slot, so a fast-fail here pays no pacing.
	rlOpen := bRL.State() == breaker.StateOpen
	tOpen := bT.State() == breaker.StateOpen
	if rlOpen || tOpen {
		class := oxBreakerClassTrans
		if rlOpen {
			class = oxBreakerClassRL
		}
		incrOxCircuitRejected(class)
		return "", &oxErrOpen{Class: class, Domain: domain}
	}

	// Pace AFTER the breaker gate.
	if err := oxCirc.pacer.Wait(ctx, domain); err != nil {
		return "", err
	}

	// Re-check after pacing: state may have changed. Allow on both, paired with
	// exactly one Record each. Handle the partial-allow race (one opened between
	// the gate and here) by recording a no-op success on the allowed one to
	// release any half-open probe slot without penalizing it for a call we never
	// made.
	allowRL := bRL.Allow()
	allowT := bT.Allow()
	if !allowRL || !allowT {
		if allowRL {
			bRL.Record(true)
		}
		if allowT {
			bT.Record(true)
		}
		class := oxBreakerClassTrans
		if !allowRL {
			class = oxBreakerClassRL
		}
		incrOxCircuitRejected(class)
		return "", &oxErrOpen{Class: class, Domain: domain}
	}

	return oxRunAndRecord(bRL, bT, fn)
}

// oxRunAndRecord invokes fn and records the outcome on both breakers, classifying
// the error so 429/403 trips the rate-limit breaker (long cooldown) while
// transport/other errors trip the transport breaker (short cooldown). Panic-safe:
// a panicking fn records a failure on both and re-panics, preserving the
// half-open probe-slot pairing invariant.
func oxRunAndRecord(bRL, bT *breaker.Breaker, fn func() (string, error)) (result string, err error) {
	defer func() {
		if r := recover(); r != nil {
			bRL.Record(false)
			bT.Record(false)
			panic(r)
		}
	}()
	result, err = fn()
	switch {
	case err == nil:
		bRL.Record(true)
		bT.Record(true)
	case isOxRateLimitErr(err):
		// Engine refused us (429/403) — transport reached it fine.
		bRL.Record(false)
		bT.Record(true)
	default:
		// Transport timeout / network / other non-rate-limit failure.
		bRL.Record(true)
		bT.Record(false)
	}
	return result, err
}

// Historical hardcoded defaults for OX_FETCH_CIRCUIT_THRESHOLD and
// OX_FETCH_CIRCUIT_OPEN_SECS — the values that were used BEFORE this branch
// wired them. An operator who set these env vars while they were inert now
// gets a breaker that actually honours them, which silently changes meaning
// across a deploy (finding F8: this has already caused an incident in this
// fleet). Warn at startup when either resolves to something other than its
// historical default.
const (
	histOxFetchCircuitThreshold     = 5
	histOxFetchCircuitOpenSecs      = 30
	histOxFetchCircuitTransOpenSecs = 5
)

// initOxCircuit constructs the package-level oxCirc from engine config. Called
// from Init(). Honours OX_FETCH_CIRCUIT_ENABLED (kill-switch), the (previously
// documented but unwired) OX_FETCH_CIRCUIT_THRESHOLD / OX_FETCH_CIRCUIT_OPEN_SECS,
// the new OX_FETCH_CIRCUIT_TRANS_OPEN_SECS, and the per-domain pacing config.
//
// F8: OX_FETCH_CIRCUIT_THRESHOLD and OX_FETCH_CIRCUIT_OPEN_SECS were documented
// but hardcoded (5, 30s) before this branch. An operator who set THRESHOLD=1
// while it was inert now gets a breaker that trips after one failure. Emit a
// startup warning when either resolves to something other than its historical
// hardcoded default, naming the old and new effective values.
func initOxCircuit() {
	if !cfg.OxFetchCircuitEnabled {
		oxCirc = &oxCircuit{enabled: false}
		slog.Info("ox-fetch circuit disabled via OX_FETCH_CIRCUIT_ENABLED=false")
		return
	}
	// G115: OxFetchCircuitThreshold is env-sourced, so a negative or absurd
	// value would WRAP into a huge uint32 — a breaker that never trips, which
	// is silent by construction. Clamp to the documented default instead and
	// say so.
	rawThreshold := cfg.OxFetchCircuitThreshold
	if rawThreshold < 0 || int64(rawThreshold) > math.MaxUint32 {
		slog.Warn("ox-fetch circuit: OX_FETCH_CIRCUIT_THRESHOLD out of range — using default",
			slog.Int("configured", rawThreshold),
			slog.Uint64("default", uint64(histOxFetchCircuitThreshold)))
		rawThreshold = 0
	}
	threshold := uint32(rawThreshold)
	if threshold == 0 {
		threshold = histOxFetchCircuitThreshold
	}
	rlOpen := time.Duration(cfg.OxFetchCircuitOpenSecs) * time.Second
	if rlOpen <= 0 {
		rlOpen = time.Duration(histOxFetchCircuitOpenSecs) * time.Second
	}
	transOpen := time.Duration(cfg.OxFetchCircuitTransOpenSecs) * time.Second
	if transOpen <= 0 {
		transOpen = time.Duration(histOxFetchCircuitTransOpenSecs) * time.Second
	}

	// F8: warn when a previously-inert env var now takes effect with a
	// non-default value — the meaning silently changed across this deploy.
	if cfg.OxFetchCircuitThreshold != 0 && cfg.OxFetchCircuitThreshold != histOxFetchCircuitThreshold {
		slog.Warn("ox-fetch circuit: OX_FETCH_CIRCUIT_THRESHOLD was inert (hardcoded 5) "+
			"and is now honoured — effective value changed",
			slog.Int("old_hardcoded", histOxFetchCircuitThreshold),
			slog.Int("new_effective", cfg.OxFetchCircuitThreshold))
	}
	if cfg.OxFetchCircuitOpenSecs != 0 && cfg.OxFetchCircuitOpenSecs != histOxFetchCircuitOpenSecs {
		slog.Warn("ox-fetch circuit: OX_FETCH_CIRCUIT_OPEN_SECS was inert (hardcoded 30s) "+
			"and is now honoured — effective value changed",
			slog.Int("old_hardcoded_secs", histOxFetchCircuitOpenSecs),
			slog.Int("new_effective_secs", cfg.OxFetchCircuitOpenSecs))
	}

	pacer := newOxPacerRegistry(cfg.OxFetchPaceDomains,
		time.Duration(cfg.OxFetchPaceDefaultMinMs)*time.Millisecond,
		time.Duration(cfg.OxFetchPaceDefaultJitterMs)*time.Millisecond)
	oxCirc = newOxCircuit(rlOpen, transOpen, threshold, pacer, true)
	slog.Info("ox-fetch circuit enabled (per-domain keyed)",
		slog.Uint64("threshold", uint64(threshold)),
		slog.Duration("rl_cooldown", rlOpen),
		slog.Duration("trans_cooldown", transOpen),
		slog.Int("paced_domains", len(cfg.OxFetchPaceDomains)),
	)
}

// incrOxCircuitRejected increments the ox_circuit_rejected_total counter for
// the given class. Called at both ErrOpen return points in oxExecute.
func incrOxCircuitRejected(class string) {
	reg.Incr(fmt.Sprintf("%s{class=%s}", MetricOxCircuitRejected, class))
}

// OxCircuitStateLines returns per-domain breaker state as text metric lines for
// FormatMetrics. Each line: ox_circuit_open{class=...,domain=...} 0|1. Returns
// nil when the circuit is disabled or nil (F2 telemetry — an operator can answer
// "which domain is open right now").
func OxCircuitStateLines() []string {
	if oxCirc == nil || !oxCirc.enabled {
		return nil
	}
	var lines []string
	for _, bs := range []struct {
		class string
		pool  breakerPool
	}{
		{oxBreakerClassRL, oxCirc.rl},
		{oxBreakerClassTrans, oxCirc.trans},
	} {
		for domain, b := range bs.pool.Snapshot() {
			open := 0
			if b.State() == breaker.StateOpen {
				open = 1
			}
			lines = append(lines, fmt.Sprintf(
				"ox_circuit_open{class=%s,domain=%s} %d", bs.class, domain, open))
		}
	}
	return lines
}
