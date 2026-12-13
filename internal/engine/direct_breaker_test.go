package engine

// direct_breaker_test.go — per-engine circuit breaker for the direct scrapers.
//
// Falsification contract (call-site mutations, all in direct_breaker.go):
//   F1 TestRunDirectGuarded_CallerCancellation_NeverOpensBreaker: in
//      runDirectGuarded pass `false` instead of `ctx.Err() != nil` to run.finish
//      → a short parent deadline reads as the engine timing out → RED.
//   F2 TestRunDirectGuarded_OwnDeadline_OpensBreaker: in tallyDoer.verdict make
//      the pending-past-deadline branch return verdictNone → a hung engine never
//      opens the breaker → RED.
//   F3 TestRunDirectGuarded_ClientTimeoutError_OpensBreaker: add
//      context.DeadlineExceeded to the reqCancelled case in tallyBrowser.Do →
//      a dead engine's own client timeout reads as "no verdict" → RED.
//   F4 TestSearchDirectGuarded_OpensAfterNFailures_SkipsThenProbeCloses: in
//      begin delete `*flag = false` → the dead engine is still called during the
//      cooldown → RED.
//   F5 same test: in verdict.report map verdictSuccess to done(errEngineFailed)
//      → the probe never closes the breaker → RED.
//   F6 TestBreaker_VerdictlessProbe_ReleasesSlotWithoutChangingState: in
//      verdict.report make the default case call done(errEngineFailed) → a
//      verdict-less probe re-opens the breaker → RED.
//   F7 TestBreaker_StressMixedVerdicts_NeverWedges: in verdict.report make the
//      default case `return` without calling done → a half-open request slot is
//      never released and the engine is skipped forever → RED.
//   F8 TestBegin_SkippedEngineKeepsOxEscalate: in begin, after `*flag = false`
//      add `c.OxEscalate = slices.DeleteFunc(slices.Clone(c.OxEscalate), func(l
//      string) bool { return l == label })` → a working escalation is disabled
//      by direct failures → RED.
//   F12 TestRunDirectGuarded_TypedNilFallback_DoesNotPanic: disable the
//      `if nilDoer(*p) { continue }` skip in wrapDoers
//      → the typed-nil fallback is wrapped and Do panics → RED.
//   F13 TestTallyBrowser_ReappliesClientIdentityUserAgent: delete the
//      `headers = identityHeaders(...)` call in tallyBrowser.Do → the default-
//      profile UA reaches a client with another TLS profile → RED.
//   F14 same test: in identityHeaders replace `return h // caller-supplied: keep`
//      with `continue` → a caller-supplied UA (Reddit OAuth) is overwritten → RED.
//   F15 TestBegin_WrapsEveryDoerFieldOfDirectConfig: in wrapDoers skip every
//      field but Browser/FallbackBrowser → MojeekBrowser stays unwrapped → RED.
//   F16 TestBegin_GatesEverySourceSwitchOfDirectConfig: in engineSwitches skip
//      fields named Marginalia/Mojeek (a hand list) → those stay on → RED.
//   F17 TestTallyBrowser_InnerPanic_RecordedAsFailureAndRepanics: delete the
//      deferred recover in tallyBrowser.Do → the request stays pending → RED.
//   F19 TestRunDirectGuarded_AllSourcesOpen_MarkedEngineStillEscalates: delete
//      the `if c.BlockCache != nil && c.BlockCache.IsBlocked(label) { continue }`
//      in begin → every source switch goes off, SearchDirect returns before
//      runOxEscalation, and the working ox results are lost → RED.
//   F18 TestRunDirectGuarded_PanicReleasesHalfOpenSlot: delete the deferred
//      recover in runDirectGuarded → the probe slot is stranded → RED.
//   F9 TestTally_Canceled_IsNotAFailure: delete the errors.Is(err,
//      context.Canceled) case in tallyBrowser.Do → counted bad → RED.
//   F10 TestClampDirectBreaker: replace the threshold clamp with `if false` →
//      1<<40 wraps to 0 → RED.
//   F11 TestTallyVerdict_PendingPastDeadlineIsFailure: change `>= deadline-
//      deadline/4` to `> deadline*2` → a hung request reads as no verdict → RED.

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sony/gobreaker/v2"

	"github.com/anatolykoptev/go-stealth"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-engine/sources"
	"github.com/anatolykoptev/go-engine/websearch"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

func setBreakerTestEnv(t *testing.T, budget time.Duration) {
	t.Helper()
	origCfg, origReg, origB := cfg, reg, directBreakers
	t.Cleanup(func() { cfg, reg, directBreakers = origCfg, origReg, origB })
	reg = kitmetrics.NewRegistry()
	cfg.SearchPerSourceTimeout = budget
}

// stubDoer fails (or answers) every request and counts them.
type stubDoer struct {
	calls  atomic.Int32
	status atomic.Int32
	err    error
}

func (s *stubDoer) Do(string, string, map[string]string, io.Reader) ([]byte, map[string]string, int, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, nil, 0, s.err
	}
	return []byte("<html></html>"), nil, int(s.status.Load()), nil
}

// blockDoer never answers until the test ends.
type blockDoer struct{ release chan struct{} }

func (d *blockDoer) Do(string, string, map[string]string, io.Reader) ([]byte, map[string]string, int, error) {
	<-d.release
	return nil, nil, 0, errors.New("released")
}

func hungDoer(t *testing.T) *blockDoer {
	t.Helper()
	d := &blockDoer{release: make(chan struct{})}
	t.Cleanup(func() { close(d.release) })
	return d
}

func stateOf(e *engineBreakers, label string) gobreaker.State { return e.get(label).State() }

func TestSearchDirectGuarded_OpensAfterNFailures_SkipsThenProbeCloses(t *testing.T) {
	setBreakerTestEnv(t, 500*time.Millisecond)
	const cooldown = 200 * time.Millisecond
	directBreakers = newEngineBreakers(3, cooldown)

	doer := &stubDoer{err: errors.New("dial tcp: i/o timeout")}
	call := func() search.DirectStats {
		dcfg := search.DirectConfig{Browser: doer, DDG: true, PerSourceTimeout: 500 * time.Millisecond}
		_, stats := runDirectGuarded(context.Background(), dcfg, "q", "en")
		return stats
	}

	for i := 0; i < 3; i++ {
		if st := call(); st.Failed != 1 || st.Shed != 0 {
			t.Fatalf("call %d: want ddg Failed=1 Shed=0, got %+v", i, st)
		}
	}
	before := doer.calls.Load()
	st := call()
	if got := doer.calls.Load(); got != before {
		t.Fatalf("breaker open: the dead engine was called %d more time(s) during the cooldown", got-before)
	}
	if st.Shed != 1 || st.Attempted != 0 {
		t.Fatalf("a skipped engine must count as Shed and not as Attempted; got %+v", st)
	}
	if got := reg.Value(kitmetrics.Label("source_result_total", "source", "ddg", "outcome", "breaker_open")); got != 1 {
		t.Fatalf("breaker_open skip not counted in source_result_total: %v", reg.Snapshot())
	}

	// After the cooldown exactly one probe goes through; a healthy answer closes it.
	time.Sleep(cooldown + 100*time.Millisecond)
	doer.err = nil
	doer.status.Store(http.StatusOK)
	before = doer.calls.Load()
	call()
	if doer.calls.Load() == before {
		t.Fatal("the half-open probe never reached the engine")
	}
	before = doer.calls.Load()
	call()
	if doer.calls.Load() == before {
		t.Fatal("a successful probe must close the breaker, but the engine is still skipped")
	}
}

// A parent ctx that ends before the per-source deadline (client cancelled, or a
// short caller budget) is not the engine's fault: the breaker must stay closed.
func TestRunDirectGuarded_CallerCancellation_NeverOpensBreaker(t *testing.T) {
	setBreakerTestEnv(t, 100*time.Millisecond)
	directBreakers = newEngineBreakers(3, time.Hour)
	doer := hungDoer(t)
	for i := 0; i < 6; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond) // parent ends first
		runDirectGuarded(ctx, search.DirectConfig{Browser: doer, DDG: true, PerSourceTimeout: 500 * time.Millisecond}, "q", "en")
		cancel()
	}
	if got := stateOf(directBreakers, "ddg"); got != gobreaker.StateClosed {
		t.Fatalf("caller deadlines/cancellations opened the breaker on a healthy engine, state=%s", got)
	}
}

// The engine's OWN per-source deadline expiring while the caller is live IS a failure.
func TestRunDirectGuarded_OwnDeadline_OpensBreaker(t *testing.T) {
	setBreakerTestEnv(t, 100*time.Millisecond)
	directBreakers = newEngineBreakers(3, time.Hour)
	doer := hungDoer(t)
	for i := 0; i < 3; i++ {
		runDirectGuarded(context.Background(),
			search.DirectConfig{Browser: doer, DDG: true, PerSourceTimeout: 100 * time.Millisecond}, "q", "en")
	}
	if got := stateOf(directBreakers, "ddg"); got != gobreaker.StateOpen {
		t.Fatalf("a hung engine timing out under its own per-source deadline must open the breaker, state=%s", got)
	}
}

// A dead engine whose client returns its own deadline error (the doer takes no
// ctx, so this is the transport's timeout) is a failure, not a cancellation.
func TestRunDirectGuarded_ClientTimeoutError_OpensBreaker(t *testing.T) {
	setBreakerTestEnv(t, 500*time.Millisecond)
	directBreakers = newEngineBreakers(3, time.Hour)
	doer := &stubDoer{err: context.DeadlineExceeded}
	for i := 0; i < 3; i++ {
		runDirectGuarded(context.Background(),
			search.DirectConfig{Browser: doer, DDG: true, PerSourceTimeout: 500 * time.Millisecond}, "q", "en")
	}
	if got := stateOf(directBreakers, "ddg"); got != gobreaker.StateOpen {
		t.Fatalf("an engine failing with its own client timeout must open the breaker, state=%s", got)
	}
}

func TestTally_Canceled_IsNotAFailure(t *testing.T) {
	tl := newTallyDoer()
	d := tl.wrap(&stubDoer{err: context.Canceled}, "")
	for i := 0; i < 3; i++ {
		_, _, _, _ = d.Do("GET", "https://html.duckduckgo.com/html/", nil, nil)
	}
	if got := tl.verdict("ddg", time.Second); got != verdictNone {
		t.Fatalf("a request ended by cancellation must carry no verdict; got %v", got)
	}
}

// openBreaker trips label (threshold 1) and waits out the cooldown, leaving the
// next admit as the half-open probe.
func openBreaker(t *testing.T, e *engineBreakers, label string, cooldown time.Duration) {
	t.Helper()
	done, ok := e.admit(label)
	if !ok {
		t.Fatal("closed breaker must admit")
	}
	verdictFailure.report(done)
	if _, ok := e.admit(label); ok {
		t.Fatal("open breaker must not admit")
	}
	time.Sleep(cooldown + 40*time.Millisecond)
}

// A verdict-less half-open call releases its slot without closing or re-opening
// the breaker, and a stale verdict from an older generation cannot touch the
// cooldown of the current one.
func TestBreaker_VerdictlessProbe_ReleasesSlotWithoutChangingState(t *testing.T) {
	const cooldown = 100 * time.Millisecond
	e := newEngineBreakers(1, cooldown)

	// A slow call admitted while closed, still in flight when the breaker trips.
	staleDone, ok := e.admit("ddg")
	if !ok {
		t.Fatal("closed breaker must admit")
	}
	openBreaker(t, e, "ddg", cooldown) // trips via a second call, waits out the cooldown

	probe1, ok := e.admit("ddg")
	if !ok {
		t.Fatal("after the cooldown one probe must be admitted")
	}
	if _, ok := e.admit("ddg"); ok {
		t.Fatal("only one probe may be in flight")
	}
	verdictNone.report(probe1) // probe returned early without a request
	if got := stateOf(e, "ddg"); got != gobreaker.StateHalfOpen {
		t.Fatalf("a verdict-less probe must leave the breaker half-open, state=%s", got)
	}
	probe2, ok := e.admit("ddg")
	if !ok {
		t.Fatal("a verdict-less probe left the half-open slot taken: the engine is unprobeable forever")
	}

	// The failing probe re-opens it; then the stale call returns verdict-less and
	// another stale call reports success. Neither may clear the new cooldown.
	verdictFailure.report(probe2)
	verdictNone.report(staleDone)
	if got := stateOf(e, "ddg"); got != gobreaker.StateOpen {
		t.Fatalf("a stale verdict-less return cleared the cooldown of a failing probe, state=%s", got)
	}
	if _, ok := e.admit("ddg"); ok {
		t.Fatal("the engine must stay skipped for the full new cooldown")
	}
}

// Many goroutines admit and report random verdicts (verdict-less included) on a
// breaker that keeps flapping. After the dust settles the engine must still be
// probeable: no half-open slot is ever leaked.
func TestBreaker_StressMixedVerdicts_NeverWedges(t *testing.T) {
	e := newEngineBreakers(2, 5*time.Millisecond)
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				done, ok := e.admit("ddg")
				if !ok {
					time.Sleep(time.Millisecond)
					continue
				}
				if rand.IntN(4) == 0 {
					time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond) // overlap other generations
				}
				verdict(rand.IntN(3)).report(done)
			}
		}()
	}
	wg.Wait()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if done, ok := e.admit("ddg"); ok {
			verdictSuccess.report(done)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("breaker wedged: no probe admitted 2s after the load stopped, state=%s", stateOf(e, "ddg"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The breaker judges only the direct requests; ox escalation may be the engine's
// only working path (a recovered escalation keeps its BlockCache mark), so a
// skipped engine must stay in the escalation allowlist.
func TestBegin_SkippedEngineKeepsOxEscalate(t *testing.T) {
	setBreakerTestEnv(t, time.Second)
	e := newEngineBreakers(1, time.Hour)
	done, _ := e.admit("ddg")
	verdictFailure.report(done)

	c := search.DirectConfig{Browser: &stubDoer{}, DDG: true, OxEscalate: []string{"ddg", "brave"}}
	run := e.begin(&c)

	if c.DDG {
		t.Fatal("an open breaker must switch the direct engine off")
	}
	if !slices.Equal(c.OxEscalate, []string{"ddg", "brave"}) {
		t.Fatalf("direct failures must not disable a working ox escalation; got %v", c.OxEscalate)
	}
	if run.finish(false, time.Second) != 1 {
		t.Fatal("finish must report the skip")
	}
}

// With no proxy pool the fallback arrives as a typed-nil *stealth.BrowserClient.
// The wrapper must not turn it into a non-nil doer: go-engine's dual browser
// would then call Do on a nil client after a primary 503 and panic.
func TestRunDirectGuarded_TypedNilFallback_DoesNotPanic(t *testing.T) {
	setBreakerTestEnv(t, 500*time.Millisecond)
	directBreakers = newEngineBreakers(3, time.Hour)
	var noPool *stealth.BrowserClient // typed nil
	primary := &stubDoer{}
	primary.status.Store(http.StatusServiceUnavailable)
	dcfg := search.DirectConfig{Browser: primary, FallbackBrowser: noPool, DDG: true, PerSourceTimeout: 500 * time.Millisecond}

	_, stats := runDirectGuarded(context.Background(), dcfg, "q", "en")

	if stats.Failed != 1 {
		t.Fatalf("a 503 with no fallback is an engine failure, not a panic; got %+v", stats)
	}
}

// Without a fallback the vendor passes our wrapper to ChromeHeadersFor, which can
// no longer see the stealth client; the wrapper must re-apply the client's own
// User-Agent so identity and TLS profile stay a matched pair.
func TestTallyBrowser_ReappliesClientIdentityUserAgent(t *testing.T) {
	client, err := stealth.NewClient()
	if err != nil {
		t.Fatalf("stealth.NewClient: %v", err)
	}
	want := client.Identity().UserAgent
	if got := identityUserAgent(client); got != want || want == "" {
		t.Fatalf("identityUserAgent = %q, want the client's %q", got, want)
	}
	vendorDefault := stealth.UserAgentForProfile(stealth.ProfileChrome131)

	do := func(h map[string]string) map[string]string {
		rec := &headerRecorder{}
		_, _, _, _ = newTallyDoer().wrap(rec, want).Do("GET", "https://www.bing.com/search", h, nil)
		return rec.got
	}

	// The vendor's default-profile UA is replaced by the client's own identity.
	orig := map[string]string{"user-agent": vendorDefault, "accept": "x"}
	if got := do(orig); got["user-agent"] != want || got["accept"] != "x" {
		t.Fatalf("outgoing headers = %v, want user-agent %q and the rest intact", got, want)
	}
	if orig["user-agent"] != vendorDefault {
		t.Fatal("the caller's header map was mutated")
	}
	// A request with no UA gets the identity UA.
	if got := do(map[string]string{"accept": "x"}); got["user-agent"] != want {
		t.Fatalf("a request without a UA must get the client identity; got %v", got)
	}
	// A UA the caller chose on purpose (Reddit OAuth's RedditUserAgent) survives.
	const redditUA = "go-search/1.0 by registered-app"
	if got := do(map[string]string{"User-Agent": redditUA}); got["User-Agent"] != redditUA || got["user-agent"] != "" {
		t.Fatalf("a caller-supplied User-Agent was overwritten: %v", got)
	}
	if got := identityUserAgent(&stubDoer{}); got != "" {
		t.Fatalf("a non-stealth doer has no identity, got %q", got)
	}
}

type headerRecorder struct{ got map[string]string }

func (h *headerRecorder) Do(_, _ string, headers map[string]string, _ io.Reader) ([]byte, map[string]string, int, error) {
	h.got = headers
	return nil, nil, http.StatusOK, nil
}

// headersStubDoer is a stubDoer that also describes its browser identity. It
// records the options it is called with and echoes them into the header set,
// so a test can prove the options survived the round trip.
type headersStubDoer struct {
	stubDoer
	gotOpts stealth.HeaderOptions
}

func (s *headersStubDoer) RequestHeaders(opts stealth.HeaderOptions) (stealth.RequestHeaders, error) {
	s.gotOpts = opts
	mode := "navigate"
	if opts.Mode == stealth.FetchCORS {
		mode = "cors"
	}
	return stealth.RequestHeaders{Values: map[string]string{
		"user-agent":     "UA-of-the-wrapped-client",
		"sec-fetch-mode": mode,
		"sec-fetch-site": string(opts.Site),
	}}, nil
}

// asTallyBrowser reports the *tallyBrowser embedded in either wrapper variant
// (plain or the RequestHeaders-forwarding one).
func asTallyBrowser(d search.BrowserDoer) (*tallyBrowser, bool) {
	if tb, ok := d.(*tallyBrowser); ok {
		return tb, true
	}
	if th, ok := d.(*tallyHeadersBrowser); ok {
		return th.tallyBrowser, true
	}
	return nil, false
}

// Mutation (call-site, direct_breaker.go): make tallyDoer.wrap always return
// the tallyHeadersBrowser variant → the plain-wrapper assertion in
// TestTallyBrowser_ForwardsRequestHeaders goes RED.
func TestTallyBrowser_ForwardsRequestHeaders(t *testing.T) {
	want := stealth.RequestHeaders{Values: map[string]string{
		"user-agent":     "UA-of-the-wrapped-client",
		"sec-fetch-mode": "navigate",
		"sec-fetch-site": "",
	}}

	wrapper := newTallyDoer().wrap(&headersStubDoer{}, "")
	src, ok := wrapper.(requestHeadersSource)
	if !ok {
		t.Fatal("tallyBrowser does not implement requestHeadersSource")
	}
	got, err := src.RequestHeaders(stealth.HeaderOptions{})
	if err != nil {
		t.Fatalf("RequestHeaders: %v", err)
	}
	if !reflect.DeepEqual(got.Values, want.Values) {
		t.Fatalf("RequestHeaders = %v, want the wrapped client's %v", got.Values, want.Values)
	}

	// A plain wrapper does not expose RequestHeaders at all: go-engine resolves
	// the default identity itself for a doer that does not describe itself.
	plain := newTallyDoer().wrap(&stubDoer{}, "")
	if _, ok := plain.(requestHeadersSource); ok {
		t.Fatal("the plain wrapper must not satisfy requestHeadersSource; the default identity belongs to go-engine")
	}
	def, err := stealth.DefaultIdentity().RequestHeaders(stealth.HeaderOptions{Mode: stealth.FetchCORS, Site: stealth.FetchSiteCrossSite})
	if err != nil {
		t.Fatalf("default identity RequestHeaders: %v", err)
	}
	got2 := websearch.ChromeFetchHeadersFor(plain, stealth.FetchSiteCrossSite)
	if !reflect.DeepEqual(got2, def.Values) {
		t.Fatalf("plain wrapper headers = %v, want the default identity's %v", got2, def.Values)
	}
}

// The wrapper is what go-engine's websearch helpers see: they call it through
// chromehdr.Source with the fetch options of the request being built. A
// non-default sec-fetch-site and the CORS mode must reach the inner doer
// unchanged and show up in the headers the helper returns. Zero-option calls
// alone cannot catch a wrapper that discards opts (issue #498).
//
// Mutation (call-site, direct_breaker.go): make tallyBrowser.RequestHeaders
// forward stealth.HeaderOptions{} instead of opts → every assertion goes RED.
func TestTallyBrowser_ForwardsHeaderOptions(t *testing.T) {
	inner := &headersStubDoer{}
	wrapper := newTallyDoer().wrap(inner, "")

	got := websearch.ChromeFetchHeadersFor(wrapper, stealth.FetchSiteCrossSite)

	if inner.gotOpts.Mode != stealth.FetchCORS {
		t.Errorf("the inner doer saw mode %v, want FetchCORS: the wrapper rewrote the options", inner.gotOpts.Mode)
	}
	if inner.gotOpts.Site != stealth.FetchSiteCrossSite {
		t.Errorf("the inner doer saw site %q, want %q: the wrapper rewrote the options", inner.gotOpts.Site, stealth.FetchSiteCrossSite)
	}
	if got["sec-fetch-mode"] != "cors" {
		t.Errorf("returned headers sec-fetch-mode = %q, want cors", got["sec-fetch-mode"])
	}
	if got["sec-fetch-site"] != string(stealth.FetchSiteCrossSite) {
		t.Errorf("returned headers sec-fetch-site = %q, want %q", got["sec-fetch-site"], stealth.FetchSiteCrossSite)
	}
	if got["user-agent"] != "UA-of-the-wrapped-client" {
		t.Errorf("returned headers user-agent = %q, want the wrapped client's", got["user-agent"])
	}
}

func TestTallyVerdict_PendingPastDeadlineIsFailure(t *testing.T) {
	now := time.Now()
	tl := newTallyDoer()
	tl.now = func() time.Time { return now }
	tl.per["hung"] = &engineTally{pending: []time.Time{now.Add(-5900 * time.Millisecond)}}
	tl.per["cancelled"] = &engineTally{pending: []time.Time{now.Add(-800 * time.Millisecond)}}
	tl.per["mixed"] = &engineTally{ok: 1, bad: 2}

	if got := tl.verdict("hung", 6*time.Second); got != verdictFailure {
		t.Fatalf("a request pending ~the whole deadline is a timeout failure; got %v", got)
	}
	if got := tl.verdict("cancelled", 6*time.Second); got != verdictNone {
		t.Fatalf("a young pending request was cancelled early: no verdict; got %v", got)
	}
	if got := tl.verdict("mixed", 6*time.Second); got != verdictSuccess {
		t.Fatalf("one good response among retries is a success; got %v", got)
	}
}

func TestClampDirectBreaker(t *testing.T) {
	if th, _ := clampDirectBreaker(1<<40, 60); th != maxDirectBreakerThreshold {
		t.Fatalf("an absurd threshold must clamp to %d, got %d", maxDirectBreakerThreshold, th)
	}
	if th, _ := clampDirectBreaker(-5, 60); th != 0 {
		t.Fatalf("threshold <= 0 disables the breaker, got %d", th)
	}
	if _, open := clampDirectBreaker(3, 1<<40); open != maxDirectBreakerOpenSecs*time.Second {
		t.Fatalf("an absurd cooldown must clamp, got %v", open)
	}
	if _, open := clampDirectBreaker(3, 0); open != directBreakerFallbackOpen {
		t.Fatalf("an unset cooldown falls back to the default, got %v", open)
	}
}

// --- coverage derived from search.DirectConfig, not from a list ----------------

var doerIface = reflect.TypeOf((*search.BrowserDoer)(nil)).Elem()

// Every doer field the config carries (Browser, FallbackBrowser, MojeekBrowser
// and any added later, e.g. by a rebase onto #391) must come out wrapped, or its
// engine's failures would never reach the breaker. The oracle is an independent
// reflection over DirectConfig, not the doerFields helper under test.
func TestBegin_WrapsEveryDoerFieldOfDirectConfig(t *testing.T) {
	setBreakerTestEnv(t, time.Second)
	var c search.DirectConfig
	v := reflect.ValueOf(&c).Elem()
	var names []string
	for i, rt := 0, v.Type(); i < rt.NumField(); i++ {
		f := rt.Field(i)
		if !f.IsExported() || !f.Type.Implements(doerIface) {
			continue
		}
		if f.Type.Kind() != reflect.Interface {
			t.Fatalf("DirectConfig.%s is a concrete doer type; the breaker only wraps interface-typed doer fields", f.Name)
		}
		v.Field(i).Set(reflect.ValueOf(&stubDoer{}))
		names = append(names, f.Name)
	}
	if len(names) < 3 {
		t.Fatalf("reflection found only %v; expected at least Browser, FallbackBrowser, MojeekBrowser", names)
	}

	newEngineBreakers(3, time.Hour).begin(&c)

	for _, name := range names {
		if _, wrapped := asTallyBrowser(v.FieldByName(name).Interface().(search.BrowserDoer)); !wrapped {
			t.Errorf("DirectConfig.%s carries a doer that begin did not wrap: its engine can never trip the breaker", name)
		}
	}
}

// Every source switch of DirectConfig (Marginalia and Mojeek included) is gated
// when its engine's breaker is open.
func TestBegin_GatesEverySourceSwitchOfDirectConfig(t *testing.T) {
	setBreakerTestEnv(t, time.Second)
	var c search.DirectConfig
	v := reflect.ValueOf(&c).Elem()
	e := newEngineBreakers(1, time.Hour)
	var n int
	for i, rt := 0, v.Type(); i < rt.NumField(); i++ {
		f := rt.Field(i)
		if f.IsExported() && f.Type.Kind() == reflect.Bool {
			v.Field(i).SetBool(true)
			done, ok := e.admit(strings.ToLower(f.Name))
			if !ok {
				t.Fatalf("engine %s must start admitted", f.Name)
			}
			verdictFailure.report(done)
			n++
		}
	}
	if n < 9 {
		t.Fatalf("reflection found only %d source switches; expected at least the 9 known", n)
	}

	run := e.begin(&c)

	for i, rt := 0, v.Type(); i < rt.NumField(); i++ {
		if f := rt.Field(i); f.IsExported() && f.Type.Kind() == reflect.Bool && v.Field(i).Bool() {
			t.Errorf("source switch %s stayed on although its breaker is open", f.Name)
		}
	}
	if got := run.finish(false, time.Second); got != n {
		t.Fatalf("finish reported %d skips, want %d", got, n)
	}
}

func TestEngineForURL_AttributesEverySource(t *testing.T) {
	for url, want := range map[string]string{
		"https://html.duckduckgo.com/html/":             "ddg",
		"https://links.duckduckgo.com/d.js?q=x":         "ddg",
		"https://www.startpage.com/sp/search":           "startpage",
		"https://search.brave.com/search?q=x":           "brave",
		"https://www.reddit.com/search.json?q=x":        "reddit",
		"https://www.bing.com/search?q=x":               "bing",
		"https://api.yep.com/fs/2/search":               "yep",
		"https://en.wikipedia.org/w/api.php":            "wikipedia",
		"https://api.marginalia.nu/public/search/x":     "marginalia",
		"https://www.mojeek.com/search?q=x":             "mojeek",
		"https://search.yahoo.com/search?p=x":           "", // #391's Yahoo: picked up once DirectConfig.Yahoo exists
		"https://example.com/bing.com/duckduckgo.com/x": "",
		"https://notbing.com/search":                    "",
	} {
		if got := engineForURL(url); got != want {
			t.Errorf("engineForURL(%q) = %q, want %q", url, got, want)
		}
	}
}

// A source added to DirectConfig is attributed with no list edit: its label is
// the lower-cased field name, matched against the request host's tokens.
func TestEngineForURL_PicksUpNewConfigFieldWithoutListEdit(t *testing.T) {
	orig := engineLabels
	t.Cleanup(func() { engineLabels = orig })
	engineLabels = append(slices.Clone(orig), "yahoo", "keenable") // what DirectConfig.Yahoo / .Keenable would yield
	slices.Sort(engineLabels)
	if got := engineForURL("https://search.yahoo.com/search?p=x"); got != "yahoo" {
		t.Fatalf("a new source must be attributed by its field name, got %q", got)
	}
	if got := engineForURL("https://api.keenable.ai/v1/search"); got != "keenable" {
		t.Fatalf("a new source must be attributed by its field name, got %q", got)
	}
}

// --- panic safety ----------------------------------------------------------------

type panicDoer struct{}

func (panicDoer) Do(string, string, map[string]string, io.Reader) ([]byte, map[string]string, int, error) {
	panic("doer exploded")
}

func TestTallyBrowser_InnerPanic_RecordedAsFailureAndRepanics(t *testing.T) {
	tl := newTallyDoer()
	d := tl.wrap(panicDoer{}, "")
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("the panic must propagate to the caller")
			}
		}()
		_, _, _, _ = d.Do("GET", "https://html.duckduckgo.com/html/", nil, nil)
	}()
	if got := tl.verdict("ddg", time.Hour); got != verdictFailure {
		t.Fatalf("a doer that panicked is a failed request, not a pending one; got %v", got)
	}
}

// A panic on the calling goroutine, recovered further up (net/http does), must
// not strand a half-open probe slot.
func TestRunDirectGuarded_PanicReleasesHalfOpenSlot(t *testing.T) {
	setBreakerTestEnv(t, time.Second)
	const cooldown = 60 * time.Millisecond
	e := newEngineBreakers(1, cooldown)
	directBreakers = e
	done, _ := e.admit("ddg")
	verdictFailure.report(done)
	time.Sleep(cooldown + 40*time.Millisecond)

	origFn := searchDirectFn
	t.Cleanup(func() { searchDirectFn = origFn })
	searchDirectFn = func(context.Context, search.DirectConfig, string, string) ([]sources.Result, search.DirectStats) {
		panic("vendor fan-out exploded")
	}
	func() {
		defer func() { _ = recover() }()
		runDirectGuarded(context.Background(), search.DirectConfig{Browser: &stubDoer{}, DDG: true}, "q", "en")
	}()

	if _, ok := e.admit("ddg"); !ok {
		t.Fatal("a panic stranded the half-open probe slot: the engine is unprobeable forever")
	}
}

// go-engine's SearchDirect returns before runOxEscalation when no source switch
// is left on. An engine the BlockCache marks for escalation is never called
// directly anyway (the vendor skips it), so the breaker must leave it alone:
// otherwise opening every direct breaker would throw away a working ox path.
func TestRunDirectGuarded_AllSourcesOpen_MarkedEngineStillEscalates(t *testing.T) {
	setBreakerTestEnv(t, time.Second)
	e := newEngineBreakers(1, time.Hour)
	directBreakers = e
	for _, label := range []string{"ddg", "bing"} {
		done, _ := e.admit(label)
		verdictFailure.report(done) // both direct breakers open
	}
	blocked := fetch.NewDirectBlockCache(time.Hour, 8)
	blocked.Mark("ddg") // captcha-marked: escalation is its working path

	const serp = `<html><body><div class="result"><a class="result__a" href="https://example.org/a">Example hit</a>
<div class="result__snippet">snippet</div></div></body></html>`
	var oxCalls atomic.Int32
	direct := &stubDoer{}
	dcfg := search.DirectConfig{
		Browser: direct, DDG: true, Bing: true, PerSourceTimeout: 500 * time.Millisecond,
		BlockCache: blocked, OxEscalate: []string{"ddg"}, OxRenderDeadline: time.Second,
		OxBrowserFetch: func(context.Context, string) (string, error) { oxCalls.Add(1); return serp, nil },
	}

	res, _ := runDirectGuarded(context.Background(), dcfg, "q", "en")

	if oxCalls.Load() == 0 || len(res) == 0 {
		t.Fatalf("a marked engine's working ox escalation was lost behind open breakers (ox calls=%d, results=%d)", oxCalls.Load(), len(res))
	}
	if direct.calls.Load() != 0 {
		t.Fatalf("no direct request may be issued: both breakers are open and ddg is blocked; got %d", direct.calls.Load())
	}
}
