package engine

// Wiring, accounting and failure-mode tests for the Yahoo/Keenable legs.
//
// Falsification (mutations are FILE edits; each must turn the named test RED):
//   - pipeline_sources.go collectDirectLegs: delete the collectExtraFn goroutine
//     → TestCollect_ExtraEnginesWired_{Raw,Research} RED.
//   - pipeline_sources.go Collect: delete `resultSets = append(resultSets, l.extra...)`
//     → TestCollect_ExtraEnginesWired_* RED (engines are called, results dropped).
//   - pipeline_sources.go Collect: delete the l.extraStats.* accumulation
//     → TestCollect_ExtraLegsAllFailing_IsSourcesBlocked RED.
//   - direct_extra.go extraEngines: drop the `cfg.DirectYahoo &&` guard
//     → TestCollect_ExtraEnginesToggledOff RED.
//   - direct_extra.go runExtraEngine: remove the WithTimeout on legCtx
//     → TestRunExtraEngine_HangingDoerTimesOut RED (test hangs, bounded by its own guard).
//   - direct_extra.go newExtraClient: client deadline 60 s instead of the per-source
//     timeout → TestExtraClient_DeadlineClosesStalledRequest RED (Do never returns).

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"

	stealth "github.com/anatolykoptev/go-stealth"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-engine/metrics"
	"github.com/anatolykoptev/go-engine/search"
)

// extraFakeCall records one request a fake doer received.
type extraFakeCall struct {
	method  string
	url     string
	headers map[string]string
	body    []byte
}

// extraFakeDoer is a search.BrowserDoer answering from a function keyed on the
// request URL. A nil respond answers 200 with an empty body.
type extraFakeDoer struct {
	respond func(url string) ([]byte, int)

	mu    sync.Mutex
	calls []extraFakeCall
}

func (d *extraFakeDoer) Do(method, u string, headers map[string]string, body io.Reader) ([]byte, map[string]string, int, error) {
	var b []byte
	if body != nil {
		b, _ = io.ReadAll(body)
	}
	d.mu.Lock()
	d.calls = append(d.calls, extraFakeCall{method: method, url: u, headers: headers, body: b})
	d.mu.Unlock()
	if d.respond == nil {
		return nil, nil, http.StatusOK, nil
	}
	data, status := d.respond(u)
	return data, nil, status, nil
}

func (d *extraFakeDoer) only(t *testing.T) extraFakeCall {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.calls) != 1 {
		t.Fatalf("doer saw %d requests, want 1", len(d.calls))
	}
	return d.calls[0]
}

// hostCalls counts requests to host.
func (d *extraFakeDoer) hostCalls(host string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, c := range d.calls {
		if u, err := url.Parse(c.url); err == nil && u.Hostname() == host {
			n++
		}
	}
	return n
}

// serveFixtures answers Yahoo with the EN SERP and Keenable with the EN JSON.
func serveFixtures(t *testing.T) func(string) ([]byte, int) {
	yahoo, keen := readFixture(t, "yahoo_serp_en.html"), readFixture(t, "keenable_en.json")
	return func(u string) ([]byte, int) {
		switch {
		case strings.Contains(u, "search.yahoo.com"):
			return yahoo, http.StatusOK
		case strings.Contains(u, "api.keenable.ai"):
			return keen, http.StatusOK
		}
		return nil, http.StatusNotFound
	}
}

// setupExtra installs the fake doer and a clean engine state for one test:
// no SearXNG/ox/Brave sources, the vendored direct fan-out stubbed to "nothing
// attempted", metrics registry on, limiters and pacer off. Returns the toggles'
// owner (cfg is restored on cleanup).
func setupExtra(t *testing.T, d *extraFakeDoer, yahoo, keenable bool) {
	t.Helper()
	origCfg, origDoer, origDirect, origExtra := cfg, extraDirectDoer, collectDirectFn, collectExtraFn
	origReg, origYL, origKL, origPacer := reg, yahooLimiter, keenableLimiter, scraperPacer
	origBreakers := directBreakers
	t.Cleanup(func() {
		cfg, extraDirectDoer, collectDirectFn, collectExtraFn = origCfg, origDoer, origDirect, origExtra
		reg, yahooLimiter, keenableLimiter, scraperPacer, directBreakers = origReg, origYL, origKL, origPacer, origBreakers
	})
	cfg.SearxngURL, cfg.OxBrowserURL, cfg.DirectBraveAPI, cfg.BraveAPIKey = "", "", false, ""
	cfg.DirectYahoo, cfg.DirectKeenable = yahoo, keenable
	cfg.SearchPerSourceTimeout = 2 * time.Second
	extraDirectDoer = func() search.BrowserDoer { return d }
	collectDirectFn = func(context.Context, string, string, string) ([]SearxngResult, search.DirectStats) {
		return nil, search.DirectStats{}
	}
	collectExtraFn = searchExtraDirect
	reg = metrics.New()
	yahooLimiter, keenableLimiter, scraperPacer = nil, nil, nil
}

func urlsOf(rs []SearxngResult) map[string]bool {
	m := make(map[string]bool, len(rs))
	for _, r := range rs {
		m[r.URL] = true
	}
	return m
}

const (
	wiredYahooURL    = "https://www.geeksforgeeks.org/git/git-difference-between-merging-and-rebasing/"
	wiredKeenableURL = "https://builtin.com/software-engineering-perspectives/git-rebase-vs-merge"
)

func testCollectExtraWired(t *testing.T, caller CallerKind) {
	d := &extraFakeDoer{respond: serveFixtures(t)}
	setupExtra(t, d, true, true)

	got, err := Collect(context.Background(), "git rebase vs git merge", "en", CollectOpts{Caller: caller})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if n := d.hostCalls("search.yahoo.com"); n != 1 {
		t.Errorf("Yahoo called %d times, want 1", n)
	}
	if n := d.hostCalls("api.keenable.ai"); n != 1 {
		t.Errorf("Keenable called %d times, want 1", n)
	}
	urls := urlsOf(got)
	if !urls[wiredYahooURL] {
		t.Errorf("Yahoo result %s missing from the fused output", wiredYahooURL)
	}
	if !urls[wiredKeenableURL] {
		t.Errorf("Keenable result %s missing from the fused output", wiredKeenableURL)
	}
	if v := reg.Value("source_result_total{source=yahoo,outcome=ok}"); v != 1 {
		t.Errorf("source_result_total yahoo ok = %d, want 1", v)
	}
	if v := reg.Value("source_result_total{source=keenable,outcome=ok}"); v != 1 {
		t.Errorf("source_result_total keenable ok = %d, want 1", v)
	}
}

// Both production callers of Collect: raw_web_search (CallerRaw) and the
// research pipeline (CallerResearch).
func TestCollect_ExtraEnginesWired_Raw(t *testing.T)      { testCollectExtraWired(t, CallerRaw) }
func TestCollect_ExtraEnginesWired_Research(t *testing.T) { testCollectExtraWired(t, CallerResearch) }

func TestCollect_ExtraEnginesToggledOff(t *testing.T) {
	for _, tc := range []struct {
		name            string
		yahoo, keenable bool
	}{{"yahoo off", false, true}, {"keenable off", true, false}, {"both off", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			d := &extraFakeDoer{respond: serveFixtures(t)}
			setupExtra(t, d, tc.yahoo, tc.keenable)
			// Seed one unrelated result so Collect has output without the extras.
			got, err := Collect(context.Background(), "git rebase vs git merge", "en", CollectOpts{
				Caller:       CallerRaw,
				ExtraResults: []SearxngResult{{URL: "https://example.com/seed", Title: "seed"}},
			})
			if err != nil {
				t.Fatalf("Collect: %v", err)
			}
			if got, want := d.hostCalls("search.yahoo.com"), btoi(tc.yahoo); got != want {
				t.Errorf("Yahoo calls = %d, want %d", got, want)
			}
			if got, want := d.hostCalls("api.keenable.ai"), btoi(tc.keenable); got != want {
				t.Errorf("Keenable calls = %d, want %d", got, want)
			}
			urls := urlsOf(got)
			if urls[wiredYahooURL] != tc.yahoo || urls[wiredKeenableURL] != tc.keenable {
				t.Errorf("results yahoo=%v keenable=%v, want %v/%v", urls[wiredYahooURL], urls[wiredKeenableURL], tc.yahoo, tc.keenable)
			}
		})
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// A comparison query in research mode runs two query forms; each engine is
// asked once per form.
func TestCollect_ExtraEnginesRunPerQueryForm(t *testing.T) {
	d := &extraFakeDoer{respond: serveFixtures(t)}
	setupExtra(t, d, true, true)
	q := "difference between rust and go"
	if len(ComparisonSearchForms(q)) < 2 {
		t.Skip("query does not expand to two forms")
	}
	if _, err := Collect(context.Background(), q, "en", CollectOpts{Caller: CallerResearch}); err != nil {
		t.Fatal(err)
	}
	forms := len(ComparisonSearchForms(q))
	if n := d.hostCalls("search.yahoo.com"); n != forms {
		t.Errorf("Yahoo called %d times for %d forms", n, forms)
	}
}

// When both extra engines fail and nothing else answers, the fan-out is
// "all blocked": ErrSourcesBlocked, which keys on the combined DirectStats.
func TestCollect_ExtraLegsAllFailing_IsSourcesBlocked(t *testing.T) {
	d := &extraFakeDoer{respond: func(string) ([]byte, int) { return []byte("boom"), http.StatusInternalServerError }}
	setupExtra(t, d, true, true)

	_, err := Collect(context.Background(), "anything", "en", CollectOpts{Caller: CallerRaw})
	if !errors.Is(err, ErrSourcesBlocked) {
		t.Fatalf("err = %v, want ErrSourcesBlocked (extra legs' failures must count in the stats)", err)
	}
	if v := reg.Value("source_result_total{source=yahoo,outcome=fail}"); v != 1 {
		t.Errorf("yahoo fail counter = %d, want 1", v)
	}
	if v := reg.Value("source_result_total{source=keenable,outcome=fail}"); v != 1 {
		t.Errorf("keenable fail counter = %d, want 1", v)
	}
}

func TestSearchExtraDirect_StatsInvariant(t *testing.T) {
	// Yahoo answers a results page, Keenable answers 500.
	d := &extraFakeDoer{respond: func(u string) ([]byte, int) {
		if strings.Contains(u, "search.yahoo.com") {
			return readFixture(t, "yahoo_serp_en.html"), http.StatusOK
		}
		return nil, http.StatusInternalServerError
	}}
	setupExtra(t, d, true, true)

	sets, st := searchExtraDirect(context.Background(), "q", "en", "")
	if len(sets) != 1 {
		t.Errorf("rank-lists = %d, want 1 (only Yahoo produced results)", len(sets))
	}
	if st.Attempted != 2 || st.OK != 1 || st.Failed != 1 || st.Empty != 0 || st.Shed != 0 {
		t.Errorf("stats = %+v, want attempted 2 = ok 1 + failed 1", st)
	}
	if st.Attempted != st.OK+st.Empty+st.Failed {
		t.Errorf("invariant Attempted == OK+Empty+Failed broken: %+v", st)
	}
}

func TestSearchExtraDirect_EmptyPageCountsEmpty(t *testing.T) {
	d := &extraFakeDoer{respond: func(string) ([]byte, int) {
		return []byte(`<html><body><div id="results"><div id="web"></div></div></body></html>`), http.StatusOK
	}}
	setupExtra(t, d, true, false)
	_, st := searchExtraDirect(context.Background(), "q", "en", "")
	if st.Attempted != 1 || st.Empty != 1 || st.OK != 0 || st.Failed != 0 {
		t.Errorf("stats = %+v, want one empty attempt", st)
	}
}

func TestSearchExtraDirect_TimeRangeSkipsUnsupportedEngines(t *testing.T) {
	d := &extraFakeDoer{respond: serveFixtures(t)}
	setupExtra(t, d, true, true)

	searchExtraDirect(context.Background(), "q", "en", "week")
	if d.hostCalls("search.yahoo.com") != 1 || d.hostCalls("api.keenable.ai") != 0 {
		t.Errorf("week: yahoo=%d keenable=%d, want 1/0 (Keenable has no recency filter)",
			d.hostCalls("search.yahoo.com"), d.hostCalls("api.keenable.ai"))
	}
	searchExtraDirect(context.Background(), "q", "en", "year")
	if d.hostCalls("search.yahoo.com") != 1 || d.hostCalls("api.keenable.ai") != 0 {
		t.Errorf("year: Yahoo has no year bucket and must be skipped; yahoo=%d keenable=%d",
			d.hostCalls("search.yahoo.com"), d.hostCalls("api.keenable.ai"))
	}
}

// A doer that never answers must not hold the leg past the per-source timeout.
func TestRunExtraEngine_HangingDoerTimesOut(t *testing.T) {
	d := &extraFakeDoer{}
	setupExtra(t, d, true, false)
	cfg.SearchPerSourceTimeout = 80 * time.Millisecond
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	hang := extraEngine{label: "yahoo", run: func(ctx context.Context, _ search.BrowserDoer) ([]SearxngResult, error) {
		<-release
		return nil, nil
	}}

	done := make(chan extraOutcome, 1)
	go func() { done <- runExtraEngine(context.Background(), hang, d) }()
	select {
	case out := <-done:
		if out.stats.Failed != 1 || out.stats.Attempted != 1 {
			t.Errorf("stats = %+v, want one failed attempt", out.stats)
		}
		if v := reg.Value("source_result_total{source=yahoo,outcome=fail}"); v != 1 {
			t.Errorf("fail counter = %d, want 1", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("leg did not return after the per-source timeout")
	}
}

// A limiter that cannot grant a slot before the deadline sheds the leg: no
// request, not an attempt, counted as shed (go-engine's runBing would have
// returned nil,nil here and read as an empty attempt).
func TestRunExtraEngine_LimiterExhaustedIsShedNotAttempt(t *testing.T) {
	d := &extraFakeDoer{respond: serveFixtures(t)}
	setupExtra(t, d, true, false)
	cfg.SearchPerSourceTimeout = 100 * time.Millisecond
	lim := rate.NewLimiter(rate.Every(time.Hour), 1)
	lim.Allow() // drain the burst
	e := extraEngine{label: "yahoo", limiter: lim, run: func(ctx context.Context, d search.BrowserDoer) ([]SearxngResult, error) {
		return searchYahooDirect(ctx, d, "q", "en", "")
	}}

	out := runExtraEngine(context.Background(), e, d)
	if out.stats.Shed != 1 || out.stats.Attempted != 0 {
		t.Errorf("stats = %+v, want Shed 1, Attempted 0", out.stats)
	}
	if len(d.calls) != 0 {
		t.Errorf("a shed leg issued %d requests", len(d.calls))
	}
	if v := reg.Value("source_result_total{source=yahoo,outcome=shed}"); v != 1 {
		t.Errorf("shed counter = %d, want 1", v)
	}
}

// A typed-nil client must not reach Do (the 2026-05-16 panic class).
func TestSearchExtraDirect_TypedNilDoerSkipped(t *testing.T) {
	d := &extraFakeDoer{}
	setupExtra(t, d, true, true)
	var nilClient *stealth.BrowserClient
	extraDirectDoer = func() search.BrowserDoer { return nilClient }

	sets, st := searchExtraDirect(context.Background(), "q", "en", "")
	if len(sets) != 0 || st != (search.DirectStats{}) {
		t.Errorf("got %v, %+v; want nothing attempted", sets, st)
	}
}

// Captcha-class errors are counted under their own outcome.
func TestClassifyExtra_RateLimitedIsCaptchaOutcome(t *testing.T) {
	d := &extraFakeDoer{respond: func(string) ([]byte, int) { return nil, yahooBlockedStatus }}
	setupExtra(t, d, true, false)
	_, st := searchExtraDirect(context.Background(), "q", "en", "")
	if st.Failed != 1 {
		t.Errorf("stats = %+v", st)
	}
	if v := reg.Value("source_result_total{source=yahoo,outcome=captcha}"); v != 1 {
		t.Errorf("captcha counter = %d, want 1", v)
	}
}

var _ = bytes.NewReader

// TestExtraClient_DeadlineClosesStalledRequest proves the request itself is
// closed at the deadline, not merely abandoned by the leg: a real extra client
// talks to a server that never answers; after the leg returns, the in-flight
// Do must return too (counter back to zero) and the server must see the
// connection go away. go-stealth's Do takes no context, so this is the client
// deadline doing the work.
func TestExtraClient_DeadlineClosesStalledRequest(t *testing.T) {
	var serverConnClosed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // returns when the client closes the connection
		serverConnClosed.Store(true)
	}))
	t.Cleanup(srv.Close)

	client, err := newExtraClient(time.Second, stealth.WithoutSSRFGuard()) // the test server is on loopback
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	setupExtra(t, &extraFakeDoer{}, true, false)
	cfg.SearchPerSourceTimeout = time.Second
	var inflight atomic.Int64
	stall := extraEngine{label: "yahoo", run: func(_ context.Context, d search.BrowserDoer) ([]SearxngResult, error) {
		inflight.Add(1)
		defer inflight.Add(-1)
		_, _, _, err := d.Do(http.MethodGet, srv.URL, nil, nil)
		return nil, err
	}}

	out := runExtraEngine(context.Background(), stall, client)
	if out.stats.Failed != 1 {
		t.Fatalf("stats = %+v, want one failed attempt", out.stats)
	}
	deadline := time.Now().Add(4 * time.Second)
	for inflight.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := inflight.Load(); n != 0 {
		t.Errorf("%d request goroutine(s) still blocked in Do after the leg returned: the client deadline did not close the request", n)
	}
	for !serverConnClosed.Load() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !serverConnClosed.Load() {
		t.Error("server never saw the connection close")
	}
}

func TestExtraClientTimeoutSec_Rounding(t *testing.T) {
	for _, tc := range []struct {
		in   time.Duration
		want int
	}{{80 * time.Millisecond, 1}, {time.Second, 1}, {1500 * time.Millisecond, 2}, {6 * time.Second, 6}} {
		if got := extraClientTimeoutSec(tc.in); got != tc.want {
			t.Errorf("extraClientTimeoutSec(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// Mutation: direct_extra.go registerExtraEngine, remove the sync.Once so the closure runs on every call -> the second registration loses its breaker and this test fails.
func TestRegisterExtraEngine_UnregisterIsIdempotent(t *testing.T) {
	d := &extraFakeDoer{}
	setupExtra(t, d, false, false)
	const label = "fake412"
	spec := func() extraEngineSpec {
		return extraEngineSpec{
			label:    label,
			enabled:  func() bool { return true },
			supports: func(string) bool { return true },
			limiter:  func() *rate.Limiter { return nil },
			search: func(context.Context, search.BrowserDoer, string, string, string) ([]SearxngResult, error) {
				return nil, nil
			},
		}
	}
	first := registerExtraEngine(spec())
	first() // removes the first registration (registry + breaker set)
	second := registerExtraEngine(spec())
	t.Cleanup(second)

	first() // must be a no-op: the second registration must stay untouched

	extraMu.RLock()
	inRegistry := false
	for _, x := range extraRegistry {
		if x.label == label {
			inRegistry = true
		}
	}
	extraMu.RUnlock()
	if !inRegistry {
		t.Fatalf("second registration of %q vanished from the registry", label)
	}
	if !directSourceRegistered(label) {
		t.Fatalf("second registration of %q lost its breaker entry", label)
	}
}

// TestDefaultExtraDoer_FailsClosedWithoutDedicatedClient proves the extra
// engines are skipped when the dedicated extra client was not built — not run
// on the fetcher's direct client, which carries the fetcher's FetchTimeout
// (15 s) instead of the per-source timeout (SEARCH_PER_SOURCE_TIMEOUT).
func TestDefaultExtraDoer_FailsClosedWithoutDedicatedClient(t *testing.T) {
	origExtra, origDirect := extraClient, fetcherDirect
	t.Cleanup(func() { extraClient, fetcherDirect = origExtra, origDirect })

	extraClient = nil
	// A non-nil fetcher with a usable direct client, so the pre-fix fallback
	// would return it and this test would fail.
	fetcherDirect = fetch.New(
		fetch.WithTimeout(5*time.Second),
		fetch.WithDirectFirst(true),
	)

	if d := defaultExtraDoer(); !isNilDoer(d) {
		t.Errorf("defaultExtraDoer() = %v, want nil — extra engines must be skipped when the dedicated client is not built", d)
	}
}

func TestCollectRegionalDirectForm(t *testing.T) {
	setupExtra(t, nil, false, false)
	var mu sync.Mutex
	seen := make(map[string]int)
	collectDirectFn = func(_ context.Context, query, _, _ string) ([]SearxngResult, search.DirectStats) {
		mu.Lock()
		seen[query]++
		mu.Unlock()
		return nil, search.DirectStats{}
	}

	prefix := "Regional concert"
	restricted := "concert site:news.example.test OR site:events.example.test"
	if _, err := Collect(context.Background(), prefix, "en", CollectOpts{
		Queries: []SearchQuery{
			{Query: prefix},
			{Query: restricted, DirectForm: true},
		},
		Caller: CallerRaw,
	}); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	if len(seen) != 2 || seen[prefix] != 1 || seen[restricted] != 1 {
		t.Fatalf("direct legs received %#v, want %q and %q exactly once each", seen, prefix, restricted)
	}
}
