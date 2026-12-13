package engine

// Comparison-query retrieval (eval case git-rebase-merge scored 0/3 in five
// cache-free prod runs). Prod Bing answered the verbatim query "what is the
// difference between git rebase and git merge" with dictionary "difference"
// pages; Collect sent exactly that one string to every direct scraper.
//
// Falsification contract:
//   - TestCollect_ComparisonQuery_ReplacesTemplateWithOneVSForm: in
//     pipeline_sources.go Collect, change `opts.Caller == CallerResearch` to
//     `false` -> the direct leg receives the verbatim template query -> RED.
//   - same test, query_comparison.go ComparisonSearchForms: make the final
//     `return []string{fwd}` return []string{fwd, y + " vs " + x} -> a second
//     direct call per engine -> exact-set assertion fails -> RED.
//   - TestCollect_BareVSQuery_SearchedVerbatim: add a bare-vs pattern back to
//     comparisonPatterns (`^\s*(.+?)\s+(?:vs\.?|versus)\s+(.+?)[\s?.!]*$`) ->
//     "TCP vs. UDP" is rewritten to "TCP vs UDP" -> RED (and the bare-vs rows of
//     TestComparisonSearchForms).
//   - TestCollect_ComparisonForms_FuseAcrossLegs: in Collect, merge the legs'
//     direct results into one list instead of one list per form -> the shared
//     URL loses its cross-list RRF boost -> RED.
//   - TestComparisonSearchForms: edit the first comparisonPatterns regex
//     (drop `between`) -> the "what is the difference between ..." row returns
//     nil -> RED.

import (
	"context"
	"reflect"
	"sort"
	"sync"
	"testing"

	"github.com/anatolykoptev/go-engine/search"
)

func TestComparisonSearchForms(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{"eval case", "what is the difference between git rebase and git merge",
			[]string{"git rebase vs git merge"}},
		{"bare difference", "difference between TCP and UDP", []string{"TCP vs UDP"}},
		{"differences plural + qmark", "What are the main differences between REST and GraphQL?",
			[]string{"REST vs GraphQL"}},
		{"articles dropped", "what is the difference between a process and a thread",
			[]string{"process vs thread"}},
		{"ampersand", "difference between salt & pepper", []string{"salt vs pepper"}},
		{"compare", "compare Postgres and MySQL", []string{"Postgres vs MySQL"}},
		{"compare with", "compare Postgres with MySQL", []string{"Postgres vs MySQL"}},
		{"how does differ", "how does python list differ from python tuple",
			[]string{"python list vs python tuple"}},
		{"ru difference keeps original", "в чем разница между TCP и UDP",
			[]string{"в чем разница между TCP и UDP", "TCP vs UDP"}},
		{"ru without v chem", "разница между git rebase и git merge",
			[]string{"разница между git rebase и git merge", "git rebase vs git merge"}},
		{"ru chem otlichaetsya", "чем отличается Postgres от MySQL?",
			[]string{"чем отличается Postgres от MySQL?", "Postgres vs MySQL"}},
		{"ru compare", "сравни Python и Go", []string{"сравни Python и Go", "Python vs Go"}},
		// Negatives: searched verbatim.
		{"bare vs", "git rebase vs git merge", nil},
		{"bare vs movie", "Kramer vs Kramer", nil},
		{"bare vs with tail", "Rust vs Go interview questions", nil},
		{"bare versus", "Redis versus Memcached", nil},
		{"plain query", "git rebase tutorial", nil},
		{"fact query", "what is the capital of France", nil},
		{"identical sides", "difference between cats and Cats", nil},
		{"sentence tail swallowed by right side", "difference between git merge and git rebase when working in a team", nil},
		{"empty", "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComparisonSearchForms(tc.query)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ComparisonSearchForms(%q) = %q, want %q", tc.query, got, tc.want)
			}
		})
	}
}

// recordingDirectFn replaces collectDirectFn with a stub that records every
// query it receives. canned maps a query to the URLs it returns, in rank order;
// a query not in canned returns one URL derived from the query.
func recordingDirectFn(t *testing.T, canned map[string][]string) func() []string {
	t.Helper()
	orig := collectDirectFn
	t.Cleanup(func() { collectDirectFn = orig })
	var mu sync.Mutex
	var seen []string
	collectDirectFn = func(_ context.Context, q, _, _ string) ([]SearxngResult, search.DirectStats) {
		mu.Lock()
		seen = append(seen, q)
		mu.Unlock()
		urls, ok := canned[q]
		if !ok {
			urls = []string{"https://example.com/" + q}
		}
		out := make([]SearxngResult, 0, len(urls))
		for _, u := range urls {
			out = append(out, SearxngResult{URL: u, Title: u, Score: 0.9})
		}
		return out, search.DirectStats{Attempted: 1, OK: 1}
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), seen...)
		sort.Strings(out)
		return out
	}
}

func isolateCollectCfg(t *testing.T) {
	t.Helper()
	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })
	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""
}

// The research pipeline must not send the "difference between" template
// verbatim to the direct scrapers: it sends the single entity-only form, so the
// per-engine call count stays what it was. Driven through pipelineState.collect,
// the call site handleSmartSearch reaches via RunSearchPipeline, with the query
// in Queries[0] exactly as handleSmartSearch builds it.
func TestCollect_ComparisonQuery_ReplacesTemplateWithOneVSForm(t *testing.T) {
	isolateCollectCfg(t)
	seen := recordingDirectFn(t, nil)

	const q = "what is the difference between git rebase and git merge"
	s := newPipelineState(PipelineOpts{Queries: []SearchQuery{{Query: q}}})
	empty, blocked, err := s.collect(context.Background(), q)
	if err != nil || empty || blocked {
		t.Fatalf("collect: empty=%v blocked=%v err=%v", empty, blocked, err)
	}
	want := []string{"git rebase vs git merge"}
	if got := seen(); !reflect.DeepEqual(got, want) {
		t.Fatalf("direct legs received %q, want exactly %q (one call per engine, template not searched)", got, want)
	}
}

// A Russian comparison keeps the original (Russian-language sources) next to
// the "X vs Y" form: two calls per engine, never more.
func TestCollect_RussianComparison_OriginalPlusVSForm(t *testing.T) {
	isolateCollectCfg(t)
	seen := recordingDirectFn(t, nil)

	const q = "в чем разница между git rebase и git merge"
	s := newPipelineState(PipelineOpts{Queries: []SearchQuery{{Query: q}}})
	if _, _, err := s.collect(context.Background(), q); err != nil {
		t.Fatalf("collect: %v", err)
	}
	want := []string{"git rebase vs git merge", q}
	sort.Strings(want)
	if got := seen(); !reflect.DeepEqual(got, want) {
		t.Fatalf("direct legs received %q, want %q", got, want)
	}
}

// The forms' result lists are fused as separate RRF rank-lists: a URL returned
// by both forms appears once and outranks URLs returned by one form only.
func TestCollect_ComparisonForms_FuseAcrossLegs(t *testing.T) {
	isolateCollectCfg(t)
	const q = "в чем разница между TCP и UDP"
	const (
		shared = "https://example.com/shared"
		onlyA  = "https://example.com/only-original"
		onlyB  = "https://example.com/only-vs"
	)
	recordingDirectFn(t, map[string][]string{
		q:            {shared, onlyA}, // shared rank 1 in the original's list
		"TCP vs UDP": {onlyB, shared}, // shared rank 2 in the vs list; onlyB rank 1
	})

	s := newPipelineState(PipelineOpts{Queries: []SearchQuery{{Query: q}}})
	if _, _, err := s.collect(context.Background(), q); err != nil {
		t.Fatalf("collect: %v", err)
	}
	pos := map[string]int{}
	count := map[string]int{}
	for i, r := range s.merged {
		count[r.URL]++
		if _, ok := pos[r.URL]; !ok {
			pos[r.URL] = i
		}
	}
	if count[shared] != 1 {
		t.Fatalf("shared URL appears %d times in s.merged, want 1: %v", count[shared], s.merged)
	}
	for _, other := range []string{onlyA, onlyB} {
		p, ok := pos[other]
		if !ok {
			t.Fatalf("%s missing from fused pool: %v", other, s.merged)
		}
		if pos[shared] >= p {
			t.Errorf("URL returned by both forms ranks %d, not above single-form URL %s at %d (no cross-list RRF boost)", pos[shared], other, p)
		}
	}
}

// A query already written "X vs Y" is searched verbatim: swapping its sides
// would turn "Kramer vs Kramer" or "Rust vs Go interview questions" into an
// unrelated query.
func TestCollect_BareVSQuery_SearchedVerbatim(t *testing.T) {
	isolateCollectCfg(t)
	// "TCP vs. UDP" would be normalised to "TCP vs UDP" by any bare-vs rewrite, so
	// the verbatim assertion can tell a rewrite from a pass-through.
	for _, q := range []string{"Rust vs Go interview questions", "TCP vs. UDP"} {
		seen := recordingDirectFn(t, nil)
		if _, err := Collect(context.Background(), q, "all", CollectOpts{
			Queries: []SearchQuery{{Query: q}},
			Caller:  CallerResearch,
		}); err != nil {
			t.Fatalf("Collect(%q): %v", q, err)
		}
		if got := seen(); !reflect.DeepEqual(got, []string{q}) {
			t.Fatalf("bare vs query %q must be searched verbatim, direct legs received %q", q, got)
		}
	}
}

// raw_web_search returns what the caller typed: the rewrite is research-only.
func TestCollect_RawCaller_SearchesVerbatim(t *testing.T) {
	isolateCollectCfg(t)
	seen := recordingDirectFn(t, nil)

	const q = "what is the difference between git rebase and git merge"
	if _, err := Collect(context.Background(), q, "all", CollectOpts{
		Queries: []SearchQuery{{Query: q}},
		Caller:  CallerRaw,
	}); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := seen(); !reflect.DeepEqual(got, []string{q}) {
		t.Fatalf("raw caller must search verbatim, direct legs received %q", got)
	}
}

// A non-comparison research query is searched exactly once, unchanged.
func TestCollect_PlainQuery_SingleDirectCall(t *testing.T) {
	isolateCollectCfg(t)
	seen := recordingDirectFn(t, nil)

	const q = "git rebase interactive squash commits"
	if _, err := Collect(context.Background(), q, "all", CollectOpts{
		Queries: []SearchQuery{{Query: q}},
		Caller:  CallerResearch,
	}); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := seen(); !reflect.DeepEqual(got, []string{q}) {
		t.Fatalf("plain query must be searched once verbatim, direct legs received %q", got)
	}
}
