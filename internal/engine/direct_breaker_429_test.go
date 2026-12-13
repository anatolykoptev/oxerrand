package engine

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sony/gobreaker/v2"

	"github.com/anatolykoptev/go-engine/search"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

func rateLimitedCount(source string) int64 {
	return reg.Value(kitmetrics.Label(metricSourceRateLimited, "source", source))
}

func wikiCall(doer *stubDoer) (search.DirectStats, bool) {
	dcfg := search.DirectConfig{Browser: doer, Wikipedia: true, PerSourceTimeout: 500 * time.Millisecond}
	_, stats := runDirectGuarded(context.Background(), dcfg, "q", "en")
	return stats, true
}

// 429 is a pace signal: three in a row must leave the breaker closed and the
// engine still admitted, and each one is counted as rate_limited.
func TestRunDirectGuarded_Three429s_LeaveBreakerClosed(t *testing.T) {
	setBreakerTestEnv(t, 500*time.Millisecond)
	directBreakers = newEngineBreakers(3, time.Hour)
	doer := &stubDoer{}
	doer.status.Store(429)

	for i := range 4 {
		stats, _ := wikiCall(doer)
		if stats.Shed != 0 {
			t.Fatalf("call %d: wikipedia was shed after 429s; a 429 must not trip the breaker", i)
		}
	}
	if got := stateOf(directBreakers, "wikipedia"); got != gobreaker.StateClosed {
		t.Fatalf("breaker state after 4 consecutive 429s = %v, want closed", got)
	}
	if got := rateLimitedCount("wikipedia"); got != 4 {
		t.Fatalf("source_rate_limited_total = %d, want 4", got)
	}
	// The vendor's own outcome is untouched: the 429 stays filed under empty, and
	// no new source_result_total value appears.
	if v := reg.Value("source_result_total{source=wikipedia,outcome=rate_limited}"); v != 0 {
		t.Fatalf("source_result_total gained a rate_limited outcome (%d)", v)
	}
}

// A 429 between failures neither resets nor adds to the failure streak.
func TestRunDirectGuarded_429DoesNotResetFailureStreak(t *testing.T) {
	setBreakerTestEnv(t, 500*time.Millisecond)
	directBreakers = newEngineBreakers(3, time.Hour)
	doer := &stubDoer{}
	for _, status := range []int32{500, 500, 429, 500} {
		doer.status.Store(status)
		wikiCall(doer)
	}
	if got := stateOf(directBreakers, "wikipedia"); got != gobreaker.StateOpen {
		t.Fatalf("breaker = %v, want open: 429 must not reset the streak of 500s", got)
	}
}

// A 429 probe in half-open releases the slot without closing the breaker.
func TestRunDirectGuarded_429Probe_DoesNotCloseBreaker(t *testing.T) {
	setBreakerTestEnv(t, 500*time.Millisecond)
	directBreakers = newEngineBreakers(1, 50*time.Millisecond)
	doer := &stubDoer{}
	doer.status.Store(500)
	wikiCall(doer)
	if got := stateOf(directBreakers, "wikipedia"); got != gobreaker.StateOpen {
		t.Fatalf("setup: breaker = %v, want open", got)
	}
	time.Sleep(80 * time.Millisecond)
	doer.status.Store(429)
	wikiCall(doer)
	if got := stateOf(directBreakers, "wikipedia"); got == gobreaker.StateClosed {
		t.Fatal("a 429 probe closed the breaker; it is no evidence the engine is healthy")
	}
}

// Extra engines: a 429 gives no verdict and its own outcome; a block (999) still
// trips and stays "captcha".
func TestRunExtraEngine_429_NoVerdictAndSeparateCounter(t *testing.T) {
	d := &extraFakeDoer{respond: func(string) ([]byte, int) { return nil, 429 }}
	setupExtra(t, d, true, false)
	directBreakers = newEngineBreakers(3, time.Hour)

	for range 4 {
		out := runExtraEngine(context.Background(), extraEngine{label: "yahoo", run: func(ctx context.Context, d search.BrowserDoer) ([]SearxngResult, error) {
			return searchYahooDirect(ctx, d, "q", "en", "")
		}}, d)
		if out.stats.Shed != 0 {
			t.Fatal("yahoo shed after 429s: a 429 must not trip the breaker")
		}
	}
	if got := stateOf(directBreakers, "yahoo"); got != gobreaker.StateClosed {
		t.Fatalf("breaker = %v after 4x 429, want closed", got)
	}
	if got := rateLimitedCount("yahoo"); got != 4 {
		t.Fatalf("source_rate_limited_total = %d, want 4", got)
	}
	// Outcome unchanged from before: a 429 is still filed as captcha there.
	if v := reg.Value("source_result_total{source=yahoo,outcome=captcha}"); v != 4 {
		t.Fatalf("captcha outcome = %d, want 4 (unchanged)", v)
	}
	if v := reg.Value("source_result_total{source=yahoo,outcome=rate_limited}"); v != 0 {
		t.Fatalf("source_result_total gained a rate_limited outcome (%d)", v)
	}
}

func TestExtraLegVerdict_429IsNoVerdict_OtherErrorsFail(t *testing.T) {
	ctx := context.Background()
	if got := extraLegVerdict(ctx, tooManyRequests("x")); got != verdictNone {
		t.Fatalf("429 verdict = %v, want none", got)
	}
	if got := extraLegVerdict(ctx, errors.New("boom")); got != verdictFailure {
		t.Fatalf("error verdict = %v, want failure", got)
	}
}

// --- one registry -------------------------------------------------------------

var sourceLabelRe = regexp.MustCompile(`source=([a-z0-9_]+)`)

// fillAll sets every exported field of v to a non-zero value, recursing into
// structs and pointers, so that any gate of the shape `cfg.X != zero` opens:
// bools true, strings non-empty, numbers 1, slices/maps with one element, funcs
// returning zero values, pointers to filled values. A nil interface stays nil (no
// implementation can be conjured by reflection); callers set the ones they need.
func fillAll(v reflect.Value) {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fillAll(v.Field(i))
			}
		}
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillAll(v.Elem())
	case reflect.Bool:
		v.SetBool(true)
	case reflect.String:
		v.SetString("x")
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillAll(v.Index(0))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
	case reflect.Func:
		v.Set(reflect.MakeFunc(v.Type(), func([]reflect.Value) []reflect.Value {
			out := make([]reflect.Value, v.Type().NumOut())
			for i := range out {
				out[i] = reflect.Zero(v.Type().Out(i))
			}
			return out
		}))
	}
}

// vendorJobSource parses the vendored SearchDirect and returns the labels of the
// directJob literals in its job list, in order. The list is built locally inside
// the function, so reading its source is the one way to count the jobs without a
// hand-written list.
func vendorJobSource(t *testing.T) []string {
	t.Helper()
	const path = "../../vendor/github.com/anatolykoptev/go-engine/search/direct.go"
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatalf("parse vendored direct.go: %v", err)
	}
	var labels []string
	ast.Inspect(f, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if at, ok := cl.Type.(*ast.ArrayType); !ok || !isIdent(at.Elt, "directJob") {
			return true
		}
		for _, e := range cl.Elts {
			job, ok := e.(*ast.CompositeLit)
			if !ok || len(job.Elts) < 2 {
				continue
			}
			if lit, ok := job.Elts[1].(*ast.BasicLit); ok {
				labels = append(labels, strings.Trim(lit.Value, `"`))
			}
		}
		return false
	})
	return labels
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// vendorJobLabels runs the vendored SearchDirect with EVERY exported field of
// DirectConfig filled (see fillAll), so a job gated on any config field opens,
// and returns the labels of the jobs that ran: each job reports one
// source_result_total outcome under its label. A cancelled ctx ends every job at
// once, without a network call.
func vendorJobLabels(t *testing.T) []string {
	t.Helper()
	m := kitmetrics.NewRegistry()
	var dcfg search.DirectConfig
	fillAll(reflect.ValueOf(&dcfg).Elem())
	dcfg.Browser = &stubDoer{}
	dcfg.FallbackBrowser = nil
	dcfg.MojeekBrowser = nil
	dcfg.BlockCache = nil // a filled cache would skip engines
	dcfg.Pacer = nil
	dcfg.OxBrowserFetch = nil
	dcfg.OxEscalate = nil
	dcfg.TimeRange = "" // a recency filter drops wikipedia/marginalia
	dcfg.Metrics = m
	dcfg.PerSourceTimeout = time.Second
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	search.SearchDirect(ctx, dcfg, "q", "en")

	seen := map[string]bool{}
	for name := range m.Snapshot() {
		if strings.HasPrefix(name, metricSourceResult+"{") {
			if sm := sourceLabelRe.FindStringSubmatch(name); sm != nil {
				seen[sm[1]] = true
			}
		}
	}
	labels := make([]string, 0, len(seen))
	for l := range seen {
		labels = append(labels, l)
	}
	slices.Sort(labels)
	return labels
}

// Every engine the vendor builds a job for must be breaker-guarded or an
// explicit, reasoned exemption — and an exemption must still be a real job. The
// probe opens every gate of DirectConfig by reflection, and its job count is
// checked against the vendored job list itself.
func TestEveryDirectJobIsGuardedOrExempt(t *testing.T) {
	labels := vendorJobLabels(t)
	src := vendorJobSource(t)
	if len(src) < 10 {
		t.Fatalf("parsed only %d jobs from the vendored source %v: the parser lost the list", len(src), src)
	}
	slices.Sort(src)
	if !slices.Equal(labels, src) {
		t.Fatalf("the probe ran jobs %v but the vendored list has %v: a job's gate stayed closed (or the list changed shape)", labels, src)
	}
	for _, l := range labels {
		_, exempt := exemptEngines[l]
		if !directSourceRegistered(l) && !exempt {
			t.Errorf("vendored engine %q is enabled but neither breaker-guarded nor in exemptEngines", l)
		}
		if directSourceRegistered(l) && exempt {
			t.Errorf("engine %q is both guarded and exempt", l)
		}
	}
	for l, why := range exemptEngines {
		if !slices.Contains(labels, l) {
			t.Errorf("exemptEngines[%q] (%s) is not a vendored job any more: stale exemption", l, why)
		}
		if why == "" {
			t.Errorf("exemptEngines[%q] needs a reason", l)
		}
	}
}

// alwaysAcquire is a MarginaliaBudgetGate that never exhausts, so the probe
// below does not spend the vendored package-level default budget shared across
// the test process.
type alwaysAcquire struct{}

func (alwaysAcquire) Acquire() bool { return true }

// directSourceRegistered only means a label matches a config switch: it says
// nothing about whether the breaker tally can see the engine's requests. A
// vendored engine that is bool-gated but routes through its own HTTP client,
// or whose request host lacks its label token (engineForURL), would pass as
// guarded yet never receive a verdict. This probe runs the vendored fan-out
// NON-cancelled with every source switch on and every doer a failing stub: an
// engine the tally can see racks up a failure and — at threshold 1 — opens its
// breaker; one the tally cannot see stays closed.
func TestEveryGuardedLabelIsTallyVisible(t *testing.T) {
	setBreakerTestEnv(t, 500*time.Millisecond)
	directBreakers = newEngineBreakers(1, time.Hour)

	stub := &stubDoer{err: errors.New("dial tcp: i/o timeout")}
	var dcfg search.DirectConfig
	v := reflect.ValueOf(&dcfg).Elem()
	for i, rt := 0, v.Type(); i < rt.NumField(); i++ {
		if f := rt.Field(i); f.IsExported() && f.Type.Kind() == reflect.Bool {
			v.Field(i).SetBool(true)
		}
	}
	dcfg.Browser = stub
	// MarginaliaDoer must be set here: left nil, runMarginalia falls back to
	// the vendored SSRF-guarded client and the probe would place a real
	// network call.
	dcfg.MarginaliaDoer = stub
	dcfg.MarginaliaBudget = alwaysAcquire{}
	dcfg.PerSourceTimeout = 500 * time.Millisecond

	runDirectGuarded(context.Background(), dcfg, "q", "en")

	for _, label := range engineLabels {
		if _, exempt := exemptEngines[label]; exempt {
			continue
		}
		if got := stateOf(directBreakers, label); got != gobreaker.StateOpen {
			t.Errorf("engine %q: breaker %v after a failed non-cancelled run, want open — the tally cannot see its requests (an own HTTP client, or a request host without the label token engineForURL matches on)", label, got)
		}
	}
}
