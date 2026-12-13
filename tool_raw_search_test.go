package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/anatolykoptev/go-engine/text"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// stubCollect swaps the rawCollect seam for the duration of a test and restores
// it on cleanup. The returned *capture records the args rawSearch passed, so a
// test can prove the wiring (Caller=raw, single SearXNG sub-query) — which goes
// RED if raw is reverted to its hand-rolled SearchSearXNG+SearchDirect path
// (Collect would never be called, so called stays false / Queries stays empty).
type collectCapture struct {
	called bool
	query  string
	lang   string
	opts   engine.CollectOpts
}

func stubCollect(t *testing.T, results []engine.SearxngResult, err error) *collectCapture {
	t.Helper()
	orig := rawCollect
	t.Cleanup(func() { rawCollect = orig })
	cap := &collectCapture{}
	rawCollect = func(_ context.Context, query, lang string, opts engine.CollectOpts) ([]engine.SearxngResult, error) {
		cap.called = true
		cap.query = query
		cap.lang = lang
		cap.opts = opts
		return results, err
	}
	return cap
}

// degradedCount reads the live raw_search_degraded_total{reason=...} counter from
// the engine's real Prometheus registry (reg is process-global, so tests assert a
// delta of 1, not an absolute value). This proves IncrRawSearchDegraded is wired
// on the real shipped path — RED if the metric call is dropped from rawSearch.
func degradedCount(t *testing.T, reason string) int64 {
	t.Helper()
	return engine.GetMetrics()[engine.MetricRawSearchDegraded+"{reason="+reason+"}"]
}

func TestRawSearch_EmptyQuery_Error(t *testing.T) {
	// No collect stub: empty query must short-circuit before any collection.
	orig := rawCollect
	t.Cleanup(func() { rawCollect = orig })
	rawCollect = func(context.Context, string, string, engine.CollectOpts) ([]engine.SearxngResult, error) {
		t.Fatal("rawCollect must not be called for an empty query")
		return nil, nil
	}
	if _, err := rawSearch(context.Background(), engine.RawSearchInput{Query: ""}); err == nil {
		t.Fatal("empty query must return an error")
	}
}

// TestRawSearch_HealthyZeroHit_NotDegraded is the false-422 killer: Collect
// answered with nothing and no error (nil, nil) on a live context, so the contract
// is HTTP 200 with Total=0 and Degraded=false — NOT an error. RED if raw reverts to
// returning an error on zero results.
func TestRawSearch_HealthyZeroHit_NotDegraded(t *testing.T) {
	stubCollect(t, nil, nil)
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "no matches anywhere"})
	if err != nil {
		t.Fatalf("healthy zero-hit must not error, got %v", err)
	}
	if out.Total != 0 {
		t.Fatalf("Total must be 0, got %d", out.Total)
	}
	if out.Degraded {
		t.Fatalf("healthy zero-hit must not be degraded, got Degraded=true reason=%q", out.DegradeReason)
	}
	if out.DegradeReason != "" {
		t.Fatalf("DegradeReason must be empty on a healthy zero-hit, got %q", out.DegradeReason)
	}
	if len(out.Results) != 0 {
		t.Fatalf("Results must be empty, got %d", len(out.Results))
	}
}

// TestRawSearch_BlockedScrapers_Degraded_SourcesFailed verifies the gap closed by
// go-engine v1.50.0 DirectStats: when every direct scraper leg is blocked (DC-IP /
// censorship), Collect returns a non-nil error (all-blocked signal from
// DirectStats.Attempted>0 && OK==0) and rawSearch surfaces Degraded=true +
// DegradeReasonSourcesFailed — NOT the false "healthy zero-hit" (nil, nil) it
// returned before.
//
// Falsification: revert the stats.Attempted>0&&stats.OK==0 guard in pipeline_sources.go
// so Collect returns (nil, nil) for an all-blocked fan-out — stubCollect here injects
// the Collect-level error rawSearch would receive, so the Degraded=true assertion fails
// → RED. See TestCollect_AllDirectLegsBlocked_ReturnsError for the Collect-layer gate.
func TestRawSearch_BlockedScrapers_Degraded_SourcesFailed(t *testing.T) {
	initTestEngine(t)
	before := degradedCount(t, engine.DegradeReasonSourcesFailed)
	// Inject the error Collect emits when DirectStats.Attempted>0 && OK==0.
	stubCollect(t, nil, errors.New("search failed: all direct scraper legs blocked (attempted=2, failed=2, empty=0)"))
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "datacenter-ip blocked everywhere"})
	if err != nil {
		t.Fatalf("blocked fan-out must return in-band (nil error), got %v", err)
	}
	if !out.Degraded {
		t.Fatal("all-blocked fan-out must set Degraded=true")
	}
	if out.DegradeReason != engine.DegradeReasonSourcesFailed {
		t.Fatalf("DegradeReason = %q, want %q", out.DegradeReason, engine.DegradeReasonSourcesFailed)
	}
	if got := degradedCount(t, engine.DegradeReasonSourcesFailed); got != before+1 {
		t.Fatalf("raw_search_degraded_total{reason=sources_failed} = %d, want %d", got, before+1)
	}
}

// TestRawSearch_CollectError_Degraded_SourcesFailed verifies that any Collect error
// (SearXNG leg failure OR all-direct-legs-blocked via DirectStats) propagates as
// Degraded=true + DegradeReasonSourcesFailed in-band (nil error, HTTP 200) and
// bumps the raw_search_degraded_total{reason=sources_failed} counter. The stub
// injects a SearXNG-flavoured error string; the all-blocked path is covered by
// TestRawSearch_BlockedScrapers_Degraded_SourcesFailed and
// TestCollect_AllDirectLegsBlocked_ReturnsError.
func TestRawSearch_CollectError_Degraded_SourcesFailed(t *testing.T) {
	initTestEngine(t) // metric counters live on engine.reg, set by engine.Init
	before := degradedCount(t, engine.DegradeReasonSourcesFailed)
	stubCollect(t, nil, errors.New("search failed: searxng query errored"))
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "searxng-error query"})
	if err != nil {
		t.Fatalf("degraded result must be returned in-band (nil error), got %v", err)
	}
	if !out.Degraded {
		t.Fatal("a Collect error must set Degraded=true")
	}
	if out.DegradeReason != engine.DegradeReasonSourcesFailed {
		t.Fatalf("DegradeReason = %q, want %q", out.DegradeReason, engine.DegradeReasonSourcesFailed)
	}
	if out.Total != 0 {
		t.Fatalf("degraded Total must be 0, got %d", out.Total)
	}
	if got := degradedCount(t, engine.DegradeReasonSourcesFailed); got != before+1 {
		t.Fatalf("raw_search_degraded_total{reason=sources_failed} = %d, want %d (metric not wired)", got, before+1)
	}
}

// TestRawSearch_PartialResultsWithError_NotDegraded: when Collect returns partial
// results alongside a non-nil error (e.g. SearXNG leg failed but direct scrapers
// returned some hits), the results must NOT be dropped. The len(results)==0 guard
// on the sources_failed arm lets partial results fall through to result-mapping.
// RED if the guard is absent (old `case err != nil` arm triggers regardless of
// len(results), silently discarding the partial set).
func TestRawSearch_PartialResultsWithError_NotDegraded(t *testing.T) {
	stubCollect(t, []engine.SearxngResult{
		{Title: "partial hit", URL: "https://example.com/partial", Content: "some content", Score: 0.7},
	}, errors.New("searxng leg errored but scrapers returned results"))
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "partial results query"})
	if err != nil {
		t.Fatalf("partial results must be returned in-band (nil error), got %v", err)
	}
	if out.Degraded {
		t.Fatalf("partial results with error must not be degraded (len>0 guard), got Degraded=true reason=%q", out.DegradeReason)
	}
	if out.Total != 1 || len(out.Results) != 1 {
		t.Fatalf("partial result set must be mapped: Total=%d len=%d, want 1/1", out.Total, len(out.Results))
	}
}

// TestRawSearch_ContextDeadline_Degraded: a cancelled/expired context yields
// DegradeReasonContextDeadline, and it takes precedence over the generic
// sources-failed reason even when Collect also returns an error. Also asserts the
// raw_search_degraded_total{reason=ctx_deadline} counter fired.
func TestRawSearch_ContextDeadline_Degraded(t *testing.T) {
	initTestEngine(t) // metric counters live on engine.reg, set by engine.Init
	before := degradedCount(t, engine.DegradeReasonContextDeadline)
	stubCollect(t, nil, context.Canceled)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // ctx.Err() != nil
	out, err := rawSearch(ctx, engine.RawSearchInput{Query: "timed out query"})
	if err != nil {
		t.Fatalf("degraded result must be returned in-band (nil error), got %v", err)
	}
	if !out.Degraded {
		t.Fatal("context-deadline must set Degraded=true")
	}
	if out.DegradeReason != engine.DegradeReasonContextDeadline {
		t.Fatalf("DegradeReason = %q, want %q (ctx-deadline must win over sources_failed)",
			out.DegradeReason, engine.DegradeReasonContextDeadline)
	}
	if got := degradedCount(t, engine.DegradeReasonContextDeadline); got != before+1 {
		t.Fatalf("raw_search_degraded_total{reason=ctx_deadline} = %d, want %d (metric not wired)", got, before+1)
	}
}

// TestRawSearch_RoutesThroughCollectWithCallerRaw proves the actual fix: raw now
// calls engine.Collect with Caller=raw and a single SearXNG sub-query carrying
// the user query + time range. RED if reverted to the hand-rolled path.
func TestRawSearch_RoutesThroughCollectWithCallerRaw(t *testing.T) {
	cap := stubCollect(t, []engine.SearxngResult{{Title: "t", URL: "https://example.com", Content: "c"}}, nil)
	_, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "golang jobs", Language: "en", TimeRange: "month"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cap.called {
		t.Fatal("rawSearch must route through engine.Collect (rawCollect was never called)")
	}
	if cap.opts.Caller != engine.CallerRaw {
		t.Fatalf("Collect Caller = %v, want CallerRaw", cap.opts.Caller)
	}
	if len(cap.opts.Queries) != 1 || cap.opts.Queries[0].Query != "golang jobs" {
		t.Fatalf("Collect must receive a single SearXNG sub-query for the user query, got %+v", cap.opts.Queries)
	}
	if cap.opts.TimeRange != "month" {
		t.Fatalf("TimeRange must be forwarded, got %q", cap.opts.TimeRange)
	}
	if cap.query != "golang jobs" {
		t.Fatalf("Collect query arg = %q, want %q", cap.query, "golang jobs")
	}
}

// TestRawSearch_PopulatesResults: a healthy non-empty result set maps Title /
// normalized Description / URL / Score and sets Total to the result count.
// Description is CleanSnippet(CleanHTML(Content)) truncated to
// rawSearchDescMaxChars; for this short input that's a no-op past CleanHTML,
// so the assertion doubles as a pipeline regression guard (see
// TestRawSearch_DescriptionNormalizedAndCapped for the whitespace/cap case).
func TestRawSearch_PopulatesResults(t *testing.T) {
	stubCollect(t, []engine.SearxngResult{
		{Title: "Greenhouse board", URL: "https://boards.greenhouse.io/acme", Content: "<b>Acme</b> jobs", Score: 0.9},
		{Title: "Lever board", URL: "https://jobs.lever.co/acme", Content: "Acme careers", Score: 0.8},
	}, nil)
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "acme jobs"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Degraded {
		t.Fatalf("non-empty result set must not be degraded, reason=%q", out.DegradeReason)
	}
	if out.Total != 2 || len(out.Results) != 2 {
		t.Fatalf("Total/Results = %d/%d, want 2/2", out.Total, len(out.Results))
	}
	if out.Results[0].URL != "https://boards.greenhouse.io/acme" {
		t.Fatalf("URL not mapped, got %q", out.Results[0].URL)
	}
	wantDesc := engine.CleanSnippet(text.CleanHTML("<b>Acme</b> jobs"))
	if out.Results[0].Description != wantDesc {
		t.Fatalf("Description must be CleanSnippet(CleanHTML(Content)), got %q want %q", out.Results[0].Description, wantDesc)
	}
	if out.Results[0].Score != 0.9 {
		t.Fatalf("Score not mapped, got %v", out.Results[0].Score)
	}
}

// TestRawSearch_DefaultLimitTwenty: with no Limit set, results cap at
// rawSearchDefaultResults (20) — a geocoding client posting
// {Query,Language} with no limit field must keep seeing up to 20 candidates,
// not be silently narrowed. RED if the default cap ever drops below 20 again.
// See pr-review-council #92 (HIGH finding on the original 20->10 default cut).
//
// Note: rawSearchMaxResults was raised to 100 (issue #182) so callers can opt
// up via Limit; the no-limit default stays 20 for backward compatibility.
func TestRawSearch_DefaultLimitTwenty(t *testing.T) {
	big := make([]engine.SearxngResult, rawSearchDefaultResults+5)
	for i := range big {
		big[i] = engine.SearxngResult{Title: "t", URL: "https://example.com/" + string(rune('a'+i%26))}
	}
	stubCollect(t, big, nil)
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "many"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Total != rawSearchDefaultResults || len(out.Results) != rawSearchDefaultResults {
		t.Fatalf("no-limit default must stay at %d, got Total=%d len=%d", rawSearchDefaultResults, out.Total, len(out.Results))
	}
	if rawSearchDefaultResults != 20 {
		t.Fatalf("rawSearchDefaultResults (%d) must stay 20 to keep no-limit callers backward-compatible", rawSearchDefaultResults)
	}
}

// TestRawSearch_LimitOptIn: an explicit Limit below the default is honored
// verbatim — a caller that wants FEWER than the default 20 (e.g.
// code-research) can opt in to a smaller result set.
func TestRawSearch_LimitOptIn(t *testing.T) {
	big := make([]engine.SearxngResult, rawSearchMaxResults+5)
	for i := range big {
		big[i] = engine.SearxngResult{Title: "t", URL: "https://example.com/" + string(rune('a'+i%26))}
	}
	stubCollect(t, big, nil)
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "many", Limit: 15})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Total != 15 || len(out.Results) != 15 {
		t.Fatalf("results must honor explicit Limit=15, got Total=%d len=%d", out.Total, len(out.Results))
	}
}

// TestRawSearch_CapsAtMax: an explicit Limit above rawSearchMaxResults is
// clamped to the hard cap — a caller cannot opt out of the ceiling.
func TestRawSearch_CapsAtMax(t *testing.T) {
	big := make([]engine.SearxngResult, rawSearchMaxResults+5)
	for i := range big {
		big[i] = engine.SearxngResult{Title: "t", URL: "https://example.com/" + string(rune('a'+i%26))}
	}
	stubCollect(t, big, nil)
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "many", Limit: rawSearchMaxResults + 100})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Total != rawSearchMaxResults || len(out.Results) != rawSearchMaxResults {
		t.Fatalf("results must cap at hard max %d, got Total=%d len=%d", rawSearchMaxResults, out.Total, len(out.Results))
	}
}

// TestRawSearch_DescriptionNormalizedAndCapped proves the reuse-first fix:
// Description now runs through CleanSnippet (whitespace/CSS-garbage collapse,
// internal/engine/output.go) in addition to CleanHTML, and is truncated to
// rawSearchDescMaxChars. Before this change Description was CleanHTML(Content)
// alone — no whitespace collapse, no length bound — so this test goes RED if
// either the CleanSnippet call or the truncation is reverted.
func TestRawSearch_DescriptionNormalizedAndCapped(t *testing.T) {
	messy := "line one\n\n\n   line   two\t\t\tline three  " + strings.Repeat("x", 300)
	stubCollect(t, []engine.SearxngResult{{Title: "t", URL: "https://example.com", Content: messy}}, nil)
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "messy"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	desc := out.Results[0].Description
	if strings.Contains(desc, "\n") || strings.Contains(desc, "\t") || strings.Contains(desc, "   ") {
		t.Fatalf("description must have whitespace collapsed by CleanSnippet, got %q", desc)
	}
	// strutil.Truncate appends a "..." placeholder after the cap, so the total
	// length is rawSearchDescMaxChars + len("...") when truncation fires.
	if n := len([]rune(desc)); n > rawSearchDescMaxChars+3 {
		t.Fatalf("description must be capped at ~%d runes (+ellipsis), got %d: %q", rawSearchDescMaxChars, n, desc)
	}
}

// stubRawFetchAPISources swaps the rawFetchAPISources seam for the duration of
// a test and restores it on cleanup. The returned *apiCapture records whether
// the seam was called and with what input, so a test can prove source=code
// routes through API sources while source=web does not.
type apiCapture struct {
	called bool
	input  engine.SmartSearchInput
}

func stubRawFetchAPISources(t *testing.T, results []engine.SearxngResult) *apiCapture {
	t.Helper()
	orig := rawFetchAPISources
	t.Cleanup(func() { rawFetchAPISources = orig })
	cap := &apiCapture{}
	rawFetchAPISources = func(_ context.Context, input engine.SmartSearchInput) []engine.SearxngResult {
		cap.called = true
		cap.input = input
		return results
	}
	return cap
}

// TestRawSearch_SourceCode_MergesAPIResults: source=code calls
// rawFetchAPISources and merges the API results into the SERP results before
// the limit cap. API results with higher score rank above SERP results.
// RED if the source-routing block is absent or source=code is not routed to
// the API seam, or if the sort-by-score after merge is missing.
func TestRawSearch_SourceCode_MergesAPIResults(t *testing.T) {
	stubCollect(t, []engine.SearxngResult{
		{Title: "serp hit", URL: "https://example.com/serp", Content: "serp content", Score: 0.03},
	}, nil)
	apiCap := stubRawFetchAPISources(t, []engine.SearxngResult{
		{Title: "owner/repo", URL: "https://github.com/owner/repo", Content: "A cool repo", Score: 0.5},
	})
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "react hooks", Source: sourceCode})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !apiCap.called {
		t.Fatal("source=code must call rawFetchAPISources")
	}
	if apiCap.input.Source != sourceCode {
		t.Fatalf("API seam received Source=%q, want %q", apiCap.input.Source, sourceCode)
	}
	if apiCap.input.Query != "react hooks" {
		t.Fatalf("API seam received Query=%q, want %q", apiCap.input.Query, "react hooks")
	}
	// 1 SERP + 1 API = 2 results (both under the default 20 cap).
	if out.Total != 2 {
		t.Fatalf("expected SERP+API merged to 2 results, got %d", out.Total)
	}
	// GitHub repo (score 0.5) must rank above SERP (score 0.03) after sort.
	if out.Results[0].URL != "https://github.com/owner/repo" {
		t.Fatalf("GitHub repo must be first (score 0.5 > SERP 0.03), got URL=%q", out.Results[0].URL)
	}
	if out.Results[1].URL != "https://example.com/serp" {
		t.Fatalf("SERP result must be second, got URL=%q", out.Results[1].URL)
	}
}

// TestRawSearch_SourceWeb_DoesNotCallAPI: source=web (or empty) must NOT call
// rawFetchAPISources — default behavior is SERP-only, unchanged. RED if the
// source-routing gate fails to skip API sources for web/empty.
func TestRawSearch_SourceWeb_DoesNotCallAPI(t *testing.T) {
	stubCollect(t, []engine.SearxngResult{
		{Title: "serp hit", URL: "https://example.com/serp", Content: "serp content", Score: 0.8},
	}, nil)
	apiCap := stubRawFetchAPISources(t, nil) // if called, returns nil — but must not be called
	_, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "golang tutorial", Source: sourceWeb})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if apiCap.called {
		t.Fatal("source=web must NOT call rawFetchAPISources (SERP-only default)")
	}
}

// TestRawSearch_SourceEmpty_DoesNotCallAPI: empty source (default) must NOT
// call rawFetchAPISources — same as source=web.
func TestRawSearch_SourceEmpty_DoesNotCallAPI(t *testing.T) {
	stubCollect(t, []engine.SearxngResult{
		{Title: "serp hit", URL: "https://example.com/serp", Content: "serp content", Score: 0.8},
	}, nil)
	apiCap := stubRawFetchAPISources(t, nil)
	_, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "golang tutorial"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if apiCap.called {
		t.Fatal("empty source must NOT call rawFetchAPISources (SERP-only default)")
	}
}

// TestRawSearch_LimitUpTo100: an explicit Limit=100 is honored (the new hard
// cap from issue #182), returning 100 results when SERP has enough. RED if the
// cap is reverted to 20 or the limit is not forwarded.
func TestRawSearch_LimitUpTo100(t *testing.T) {
	big := make([]engine.SearxngResult, rawSearchMaxResults+5)
	for i := range big {
		big[i] = engine.SearxngResult{Title: "t", URL: "https://example.com/" + string(rune('a'+i%26))}
	}
	stubCollect(t, big, nil)
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "broad", Limit: 100})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Total != rawSearchMaxResults || len(out.Results) != rawSearchMaxResults {
		t.Fatalf("Limit=100 must return up to %d results, got Total=%d len=%d", rawSearchMaxResults, out.Total, len(out.Results))
	}
	if rawSearchMaxResults != 100 {
		t.Fatalf("rawSearchMaxResults = %d, want 100 (issue #182 raised the cap)", rawSearchMaxResults)
	}
}

// TestRawSearch_APISourceRescuesBlockedSERP: when SERP is blocked (error) but
// API source=code returns results, the output must NOT be flagged degraded —
// there are real results. RED if the err-clearing on API merge is absent.
func TestRawSearch_APISourceRescuesBlockedSERP(t *testing.T) {
	stubCollect(t, nil, errors.New("all scrapers blocked"))
	stubRawFetchAPISources(t, []engine.SearxngResult{
		{Title: "owner/repo", URL: "https://github.com/owner/repo", Content: "A cool repo", Score: 0.0},
	})
	out, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "react hooks", Source: sourceCode})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Degraded {
		t.Fatalf("API-rescued result must not be degraded, reason=%q", out.DegradeReason)
	}
	if out.Total != 1 {
		t.Fatalf("expected 1 API result (SERP blocked), got %d", out.Total)
	}
}

// TestRawSearch_VerticalLanguageAndTwoQueries pins the vertical
// pre-processing behaviour. Although the production comment mentions the
// configured default language, normLang has already mapped empty input to
// "all" by the time the branch runs; this characterization test intentionally
// pins that shipped behaviour rather than the comment. Collection also gets
// the broad regional query plus the site-restricted query in that order.
func TestRawSearch_VerticalLanguageAndTwoQueries(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	cap := stubCollect(t, nil, nil)
	stubRawFetchAPISources(t, nil)
	_, err := rawSearch(context.Background(), engine.RawSearchInput{Query: "concert", Source: "example-region"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cap.lang != "all" {
		t.Fatalf("vertical empty language currently stays normLang-all, got %q", cap.lang)
	}
	if len(cap.opts.Queries) != 2 {
		t.Fatalf("vertical must build two collect queries, got %+v", cap.opts.Queries)
	}
	if cap.opts.Queries[0].Query != "Regional concert" {
		t.Fatalf("first vertical query = %q", cap.opts.Queries[0].Query)
	}
	wantSiteQuery := "concert site:news.example.test OR site:events.example.test"
	if cap.opts.Queries[1].Query != wantSiteQuery {
		t.Fatalf("second vertical query = %q, want %q", cap.opts.Queries[1].Query, wantSiteQuery)
	}
	if !cap.opts.Queries[1].DirectForm {
		t.Fatalf("site-restricted query must carry DirectForm, got %+v", cap.opts.Queries[1])
	}
}
