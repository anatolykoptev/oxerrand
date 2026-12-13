package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func TestResolveAutoDepth(t *testing.T) {
	tests := []struct {
		query string
		depth string
		want  string
	}{
		{"сколько стоит биткоин", "", "fast"},     // QtFact, no explicit depth → fast
		{"сколько стоит биткоин", "deep", "deep"}, // QtFact, explicit depth → keep
		{"how to install docker", "", ""},         // QtHowTo, no depth → default
		{"react vs vue", "", ""},                  // QtComparison → default
		{"who is Elon Musk", "", "fast"},          // QtFact → fast
		{"best golang frameworks", "", ""},        // QtList → default
		// "what is the" hits the fact pattern first, but a comparison needs pages.
		{"what is the difference between git rebase and git merge", "", ""},
		{"what is the difference between tcp and udp", "deep", "deep"},
		// word boundaries: not comparisons, so the fact pattern still wins.
		{"what is the comparer interface in Go", "", "fast"}, // substring of "compare", not the word
		{"what is the compared value of x", "", "fast"},
		{"what is the canvas vs property of x", "", ""},
		{"what is the compare function in Go", "", "fast"}, // whole word "compare" without operands is not a comparison
		// Mutation: re-add the {0,3} operand-length limit to compareOperandsRe → this query's long operands stop matching and the default depth is lost (returns "fast").
		{"What is the performance difference when you compare the Go standard library JSON encoder with jsoniter?", "", ""},
		// Mutation: remove the compareFunctionLookupRe guard → this lookup is read as the first operand and the connector, so it stays default instead of fast.
		{"What is the compare function in Go and where is it documented?", "", "fast"},
		{"what is the outcome when you compare tcp and udp", "", ""},
		{"what is the outcome when you compare tcp with udp", "", ""},
		{"what is the outcome when you compare tcp to udp", "", ""},
		{"what is the canvas element", "", "fast"},
		{"what is the price of devs", "", "fast"}, // "vs" inside a word
		{"what is the price of X vs Y", "", ""},
		{"what is the price of X versus Y", "", ""},
		{"what is the price of X vs. Y", "", ""},
		{"what is the price of bitcoin", "", "fast"},
		{"что такое отличие rebase от merge", "", ""},
		{"курс: сравнение валют", "", ""},
	}
	for _, tt := range tests {
		got := resolveAutoDepth(tt.query, tt.depth)
		if got != tt.want {
			t.Errorf("resolveAutoDepth(%q, %q) = %q, want %q", tt.query, tt.depth, got, tt.want)
		}
	}
}

func TestBuildSourceQueries(t *testing.T) {
	const q = "characterization query"
	tests := []struct {
		name   string
		source string
		want   []engine.SearchQuery
	}{
		{
			name:   "default web",
			source: "",
			want: []engine.SearchQuery{
				{Query: q},
				{Query: q, Engines: "google"},
			},
		},
		{
			name:   "academic",
			source: "academic",
			want: []engine.SearchQuery{
				{Query: q, Categories: "science"},
				{Query: q, Engines: "arxiv"},
				{Query: q, Engines: "semantic scholar"},
				{Query: q, Engines: "pubmed"},
			},
		},
		{
			name:   "code",
			source: "code",
			want: []engine.SearchQuery{
				{Query: q, Engines: "github"},
				{Query: q, Engines: "stackoverflow"},
				{Query: q, Engines: "hackernews"},
				{Query: q},
			},
		},
		{
			name:   "reddit",
			source: "reddit",
			want:   []engine.SearchQuery{{Query: q, Engines: "reddit"}},
		},
		{
			name:   "news",
			source: "news",
			want:   []engine.SearchQuery{{Query: q, Engines: "startpage"}},
		},
		{
			name:   "twitter",
			source: "twitter",
			want:   nil,
		},
		{
			name:   "youtube",
			source: "youtube",
			want:   []engine.SearchQuery{{Query: q}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := engine.SmartSearchInput{Query: q, Source: tt.source}
			ctx, _ := prepareTestRouting(t, input)
			got := buildSourceQueries(ctx, input)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("buildSourceQueries(source=%q) = %#v, want %#v", tt.source, got, tt.want)
			}
		})
	}
}

type smartSearchDepsCapture struct {
	expandCalled   bool
	expandVariants []string
	expandErr      error

	resolveAppendQuery   string
	resolveExtra         []engine.SearxngResult
	resolveInstruction   string
	resolveContentLimit  int
	resolveURLRewriter   func(string) string
	resolveMaxPerDomain  int
	resolveMinScore      float64
	resolveInput         engine.SmartSearchInput
	resolveInitialQueryN int

	fetchAPIResults []engine.SearxngResult
	fetchAPIInput   engine.SmartSearchInput

	youtubeResults      []engine.SearxngResult
	youtubeCalled       bool
	youtubeProcessLimit int

	pipelineOut     engine.SmartSearchOutput
	pipelineErr     error
	pipelineCalled  bool
	pipelineQuery   string
	pipelineOpts    engine.PipelineOpts
	lateExtra       []engine.SearxngResult
	lateExtraWaited bool
}

// stubSmartSearchDeps swaps every handleSmartSearch external seam and records
// what the handler passes through. The pipeline stub receives LateExtra before
// returning, both to mirror the real pipeline's supplement merge and to sync the
// test with the supplement goroutine without sleeps.
func stubSmartSearchDeps(t *testing.T) *smartSearchDepsCapture {
	t.Helper()
	origExpand := smartExpandWebSearchQueries
	origFetchAPI := smartFetchAPISources
	origFetchYouTube := smartFetchYouTubeSources
	origTranscriptsEnabled := smartYouTubeTranscriptsEnabled
	origResolve := smartResolveDomainOpts
	origPipeline := smartRunSearchPipeline
	t.Cleanup(func() {
		smartExpandWebSearchQueries = origExpand
		smartFetchAPISources = origFetchAPI
		smartFetchYouTubeSources = origFetchYouTube
		smartYouTubeTranscriptsEnabled = origTranscriptsEnabled
		smartResolveDomainOpts = origResolve
		smartRunSearchPipeline = origPipeline
	})

	cap := &smartSearchDepsCapture{}
	smartExpandWebSearchQueries = func(context.Context, string, int) ([]string, error) {
		cap.expandCalled = true
		return cap.expandVariants, cap.expandErr
	}
	smartResolveDomainOpts = func(_ context.Context, input engine.SmartSearchInput, queries *[]engine.SearchQuery) ([]engine.SearxngResult, string, int, func(string) string, int, float64) {
		cap.resolveInput = input
		cap.resolveInitialQueryN = len(*queries)
		if cap.resolveAppendQuery != "" {
			*queries = append(*queries, engine.SearchQuery{Query: cap.resolveAppendQuery})
		}
		return cap.resolveExtra, cap.resolveInstruction, cap.resolveContentLimit, cap.resolveURLRewriter, cap.resolveMaxPerDomain, cap.resolveMinScore
	}
	smartFetchAPISources = func(_ context.Context, input engine.SmartSearchInput) []engine.SearxngResult {
		cap.fetchAPIInput = input
		return cap.fetchAPIResults
	}
	smartFetchYouTubeSources = func(_ context.Context, _, _, _ string, opts *engine.YouTubeOpts) []engine.SearxngResult {
		cap.youtubeCalled = true
		if opts != nil {
			cap.youtubeProcessLimit = opts.ProcessLimit
		}
		return cap.youtubeResults
	}
	smartYouTubeTranscriptsEnabled = func() bool { return false }
	smartRunSearchPipeline = func(_ context.Context, query string, opts engine.PipelineOpts) (engine.SmartSearchOutput, error) {
		cap.pipelineCalled = true
		cap.pipelineQuery = query
		cap.pipelineOpts = opts
		if opts.LateExtra != nil {
			select {
			case cap.lateExtra = <-opts.LateExtra:
				cap.lateExtraWaited = true
			case <-time.After(2 * time.Second):
			}
		}
		return cap.pipelineOut, cap.pipelineErr
	}
	return cap
}

func fillResearchSem(t *testing.T) {
	t.Helper()
	for len(researchSem) < cap(researchSem) {
		researchSem <- struct{}{}
	}
	t.Cleanup(func() {
		for len(researchSem) > 0 {
			<-researchSem
		}
	})
}

func TestHandleSmartSearchEmptyQueryError(t *testing.T) {
	initTestEngine(t)
	fillResearchSem(t)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := handleSmartSearch(ctx, engine.SmartSearchInput{})
	if err == nil || err.Error() != "query is required" {
		t.Fatalf("empty query error = %v, want exactly %q", err, "query is required")
	}
}

func TestHandleSmartSearchEmptyQueryErrorPrecedesTagValidation(t *testing.T) {
	_, err := handleSmartSearch(context.Background(), engine.SmartSearchInput{Query: "", Tags: []string{"not-a-tag"}})
	if err == nil || err.Error() != "query is required" {
		t.Fatalf("empty query with invalid tags error = %v, want exactly %q", err, "query is required")
	}
}

func TestHandleSmartSearchCacheHitBypassesPipelineAndSemaphore(t *testing.T) {
	initTestEngine(t)
	fillResearchSem(t)
	deps := stubSmartSearchDeps(t)

	ctx := context.Background()
	input := engine.SmartSearchInput{Query: "how to characterize smart search cache"}
	want := engine.SmartSearchOutput{Query: input.Query, Answer: "cached answer"}
	key := smartCacheKeyForTest(t, input)
	engine.CacheSet(ctx, key, want)

	got, err := handleSmartSearch(ctx, input)
	if err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	if got.Answer != want.Answer || got.Query != want.Query {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if deps.pipelineCalled {
		t.Fatal("cache hit must bypass the pipeline")
	}
}

func TestHandleSmartSearchContextCancelledWhileWaitingForSemaphore(t *testing.T) {
	initTestEngine(t)
	fillResearchSem(t)
	deps := stubSmartSearchDeps(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := handleSmartSearch(ctx, engine.SmartSearchInput{Query: "uncached cancellation characterization"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if deps.pipelineCalled {
		t.Fatal("cancelled semaphore wait must not reach the pipeline")
	}
}

func TestHandleSmartSearchPipelineOptionsAndCachesResult(t *testing.T) {
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)

	ctx := context.Background()
	input := engine.SmartSearchInput{
		Query:          "how to install docker",
		Language:       "en",
		TimeRange:      "month",
		IncludeMedia:   true,
		BoardDiscovery: true,
	}
	domainExtra := []engine.SearxngResult{{Title: "domain", URL: "https://domain.example", Content: "domain extra"}}
	apiExtra := []engine.SearxngResult{{Title: "api", URL: "https://api.example", Content: "api extra"}}
	deps.resolveExtra = domainExtra
	deps.resolveInstruction = "BASE INSTRUCTION"
	deps.resolveContentLimit = 1234
	deps.resolveURLRewriter = func(url string) string { return "rewritten:" + url }
	deps.resolveMaxPerDomain = 7
	deps.resolveMinScore = 0.42
	deps.resolveAppendQuery = "domain appended query"
	deps.fetchAPIResults = apiExtra
	deps.pipelineOut = engine.SmartSearchOutput{Query: input.Query, Answer: "pipeline answer"}

	got, err := handleSmartSearch(ctx, input)
	if err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	if got.Answer != "pipeline answer" {
		t.Fatalf("answer = %q, want pipeline answer", got.Answer)
	}
	if !deps.pipelineCalled {
		t.Fatal("pipeline was not called")
	}
	if deps.pipelineQuery != input.Query {
		t.Fatalf("pipeline query = %q, want %q", deps.pipelineQuery, input.Query)
	}
	opts := deps.pipelineOpts
	wantQueries := []engine.SearchQuery{
		{Query: input.Query},
		{Query: input.Query, Engines: "google"},
		{Query: "domain appended query"},
	}
	if !reflect.DeepEqual(opts.Queries, wantQueries) {
		t.Fatalf("queries = %#v, want %#v", opts.Queries, wantQueries)
	}
	if !reflect.DeepEqual(opts.ExtraResults, domainExtra) {
		t.Fatalf("ExtraResults = %#v, want %#v", opts.ExtraResults, domainExtra)
	}
	if !deps.lateExtraWaited || !reflect.DeepEqual(deps.lateExtra, apiExtra) {
		t.Fatalf("LateExtra = %#v (received=%v), want %#v", deps.lateExtra, deps.lateExtraWaited, apiExtra)
	}
	if opts.LateExtraWait != lateExtraWait {
		t.Fatalf("LateExtraWait = %v, want %v", opts.LateExtraWait, lateExtraWait)
	}
	if opts.Language != input.Language || opts.TimeRange != input.TimeRange || opts.Depth != "" {
		t.Fatalf("language/time/depth = %q/%q/%q, want %q/%q/empty", opts.Language, opts.TimeRange, opts.Depth, input.Language, input.TimeRange)
	}
	wantInstruction := "BASE INSTRUCTION\n\n" + engine.TypeInstructions[engine.QtHowTo]
	if opts.Instruction != wantInstruction {
		t.Fatalf("instruction = %q, want %q", opts.Instruction, wantInstruction)
	}
	if opts.MinScore != 0.42 || opts.MinKeep != 3 || opts.MaxPerDomain != 7 || opts.ContentLimit != 1234 {
		t.Fatalf("limits = minScore %.2f minKeep %d maxPerDomain %d contentLimit %d", opts.MinScore, opts.MinKeep, opts.MaxPerDomain, opts.ContentLimit)
	}
	if opts.URLRewriter == nil || opts.URLRewriter("u") != "rewritten:u" {
		t.Fatal("URLRewriter was not passed through")
	}
	if !opts.IncludeMedia || !opts.BoardDiscovery {
		t.Fatalf("IncludeMedia/BoardDiscovery = %v/%v, want true/true", opts.IncludeMedia, opts.BoardDiscovery)
	}

	key := smartCacheKeyForTest(t, input)
	cached, ok := engine.CacheGet(ctx, key)
	if !ok || cached.Answer != "pipeline answer" {
		t.Fatalf("cached result = %+v, hit=%v; want pipeline answer cached", cached, ok)
	}
}

func TestHandleSmartSearchFactualQueryAutoDepthFast(t *testing.T) {
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)
	input := engine.SmartSearchInput{Query: "who is Elon Musk"}
	deps.pipelineOut = engine.SmartSearchOutput{Query: input.Query, Answer: "fact"}

	if _, err := handleSmartSearch(context.Background(), input); err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	if deps.pipelineOpts.Depth != "fast" {
		t.Fatalf("pipeline depth = %q, want fast", deps.pipelineOpts.Depth)
	}
	fastKey := smartCacheKeyForTest(t, input)
	if _, ok := engine.CacheGet(context.Background(), fastKey); !ok {
		t.Fatal("result must be cached under the auto-resolved fast depth key")
	}
}

func TestHandleSmartSearchSourceForcesMinScoreAndBuildsSourceQueries(t *testing.T) {
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)
	input := engine.SmartSearchInput{Query: "news source characterization", Source: "news"}
	deps.resolveMinScore = 0.77

	if _, err := handleSmartSearch(context.Background(), input); err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	if deps.pipelineOpts.MinScore != 0 {
		t.Fatalf("MinScore = %.2f, want 0 for explicit source", deps.pipelineOpts.MinScore)
	}
	wantQueries := []engine.SearchQuery{{Query: input.Query, Engines: "startpage"}}
	if !reflect.DeepEqual(deps.pipelineOpts.Queries, wantQueries) {
		t.Fatalf("queries = %#v, want %#v", deps.pipelineOpts.Queries, wantQueries)
	}
}

func TestHandleSmartSearchVerticalWithLanguageKeepsLanguageAndRaisesDomainCap(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)
	input := engine.SmartSearchInput{Query: "vertical characterization", Source: "example-region", Language: "en"}
	deps.resolveMaxPerDomain = 1

	if _, err := handleSmartSearch(context.Background(), input); err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	if deps.pipelineOpts.MaxPerDomain != 3 {
		t.Fatalf("MaxPerDomain = %d, want %d", deps.pipelineOpts.MaxPerDomain, 3)
	}
	if deps.pipelineOpts.Language != "en" {
		t.Fatalf("Language = %q, want explicit en preserved", deps.pipelineOpts.Language)
	}
}

func TestHandleSmartSearchVerticalEmptyLanguageDefaultsRU(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)
	apiInput := make(chan engine.SmartSearchInput, 1)
	smartFetchAPISources = func(_ context.Context, in engine.SmartSearchInput) []engine.SearxngResult {
		apiInput <- in
		return nil
	}
	input := engine.SmartSearchInput{Query: "vertical empty language characterization", Source: "example-region"}

	if _, err := handleSmartSearch(context.Background(), input); err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	if deps.pipelineOpts.Language != "ru" {
		t.Fatalf("Language = %q, want empty vertical language defaulted to ru", deps.pipelineOpts.Language)
	}
	// The supplement goroutine must receive the finalized input too, not a
	// pre-finalize copy (the pipeline assertion above cannot see that).
	select {
	case got := <-apiInput:
		if got.Language != "ru" {
			t.Fatalf("supplement Language = %q, want ru", got.Language)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supplement goroutine never ran")
	}
}

func TestHandleSmartSearchDeepUsesCachedExpansionVariants(t *testing.T) {
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)
	ctx := context.Background()
	input := engine.SmartSearchInput{Query: "quantum computing research trends", Depth: "deep"}
	engine.ContentCacheSet(ctx, engine.CacheKey("expand", input.Query, input.Source), `["cached one","cached two"]`)

	if _, err := handleSmartSearch(ctx, input); err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	if deps.expandCalled {
		t.Fatal("cached expansion must not call the LLM expansion seam")
	}
	wantQueries := []engine.SearchQuery{
		{Query: input.Query},
		{Query: input.Query, Engines: "google"},
		{Query: "cached one"},
		{Query: "cached two"},
	}
	if !reflect.DeepEqual(deps.pipelineOpts.Queries, wantQueries) {
		t.Fatalf("queries = %#v, want %#v", deps.pipelineOpts.Queries, wantQueries)
	}
}

func TestHandleSmartSearchDeepInvalidCachedExpansionSkipsLLM(t *testing.T) {
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)
	ctx := context.Background()
	input := engine.SmartSearchInput{Query: "quantum invalid expansion cache", Depth: "deep"}
	engine.ContentCacheSet(ctx, engine.CacheKey("expand", input.Query, input.Source), `{not-json`)
	deps.expandVariants = []string{"must not be used"}

	if _, err := handleSmartSearch(ctx, input); err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	if deps.expandCalled {
		t.Fatal("an expansion cache hit must not call the LLM even when the cached JSON is invalid")
	}
	wantQueries := []engine.SearchQuery{
		{Query: input.Query},
		{Query: input.Query, Engines: "google"},
	}
	if !reflect.DeepEqual(deps.pipelineOpts.Queries, wantQueries) {
		t.Fatalf("queries = %#v, want %#v", deps.pipelineOpts.Queries, wantQueries)
	}
}

func TestHandleSmartSearchDeepExpansionRewriteAndNonEnglishOrdering(t *testing.T) {
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)
	ctx := context.Background()
	input := engine.SmartSearchInput{Query: "как настроить go language", Depth: "deep"}
	deps.expandVariants = []string{"llm variant"}

	if _, err := handleSmartSearch(ctx, input); err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	if !deps.expandCalled {
		t.Fatal("deep cache miss must call the LLM expansion seam")
	}
	wantQueries := []engine.SearchQuery{
		{Query: input.Query},
		{Query: input.Query, Engines: "google"},
		{Query: "llm variant"},
		{Query: "как настроить golang"},
		{Query: input.Query},
	}
	if !reflect.DeepEqual(deps.pipelineOpts.Queries, wantQueries) {
		t.Fatalf("queries = %#v, want %#v", deps.pipelineOpts.Queries, wantQueries)
	}
	cached, ok := engine.ContentCacheGet(ctx, engine.CacheKey("expand", input.Query, input.Source))
	if !ok || cached != `["llm variant"]` {
		t.Fatalf("expansion cache = %q hit=%v, want JSON variants cached", cached, ok)
	}
}

func TestHandleSmartSearchDeepAppendsDomainVariants(t *testing.T) {
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)
	input := engine.SmartSearchInput{Query: "best library for websocket in golang", Depth: "deep"}
	deps.expandVariants = []string{"llm variant"}

	if _, err := handleSmartSearch(context.Background(), input); err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	wantQueries := []engine.SearchQuery{
		{Query: input.Query},
		{Query: input.Query, Engines: "google"},
		{Query: "llm variant"},
		{Query: input.Query + " github repository library"},
		{Query: input.Query + " open source alternative"},
		{Query: "library for websocket in golang"},
	}
	if !reflect.DeepEqual(deps.pipelineOpts.Queries, wantQueries) {
		t.Fatalf("queries = %#v, want %#v", deps.pipelineOpts.Queries, wantQueries)
	}
}

func TestHandleSmartSearchDeepAddsOneYouTubeSupplement(t *testing.T) {
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)
	smartYouTubeTranscriptsEnabled = func() bool { return true }

	input := engine.SmartSearchInput{Query: "quantum computing research trends", Depth: "deep"}
	api := []engine.SearxngResult{{Title: "api", URL: "https://api.example", Content: "api"}}
	yt1 := engine.SearxngResult{Title: "yt1", URL: "https://youtube.example/1", Content: "one"}
	yt2 := engine.SearxngResult{Title: "yt2", URL: "https://youtube.example/2", Content: "two"}
	deps.fetchAPIResults = api
	deps.youtubeResults = []engine.SearxngResult{yt1, yt2}

	if _, err := handleSmartSearch(context.Background(), input); err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	if !deps.youtubeCalled {
		t.Fatal("deep non-youtube research with transcripts enabled must call the YouTube supplement")
	}
	if deps.youtubeProcessLimit != 1 {
		t.Fatalf("YouTube ProcessLimit = %d, want 1", deps.youtubeProcessLimit)
	}
	wantLate := append(append([]engine.SearxngResult{}, api...), yt1)
	if !reflect.DeepEqual(deps.lateExtra, wantLate) {
		t.Fatalf("LateExtra = %#v, want %#v", deps.lateExtra, wantLate)
	}
}

func TestHandleSmartSearchPipelineErrorReturnsErrorAndDoesNotCache(t *testing.T) {
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)
	pipelineErr := errors.New("pipeline exploded")
	deps.pipelineErr = pipelineErr
	input := engine.SmartSearchInput{Query: "pipeline error characterization"}

	got, err := handleSmartSearch(context.Background(), input)
	if !errors.Is(err, pipelineErr) {
		t.Fatalf("error = %v, want pipeline error", err)
	}
	if !reflect.DeepEqual(got, engine.ResearchOutput{}) {
		t.Fatalf("output = %+v, want zero output on pipeline error", got)
	}
	key := smartCacheKeyForTest(t, input)
	if _, ok := engine.CacheGet(context.Background(), key); ok {
		t.Fatal("pipeline error must not write the result cache")
	}
}

func TestHandleSmartSearchLLMSkippedOutputIsNotCached(t *testing.T) {
	initTestEngine(t)
	deps := stubSmartSearchDeps(t)
	input := engine.SmartSearchInput{Query: "llm skipped characterization"}
	deps.pipelineOut = engine.SmartSearchOutput{Query: input.Query, Answer: "degraded", LLMSkipped: true}

	got, err := handleSmartSearch(context.Background(), input)
	if err != nil {
		t.Fatalf("handleSmartSearch: %v", err)
	}
	if !got.LLMSkipped || got.Answer != "degraded" {
		t.Fatalf("output = %+v, want degraded LLMSkipped output", got)
	}
	key := smartCacheKeyForTest(t, input)
	if _, ok := engine.CacheGet(context.Background(), key); ok {
		t.Fatal("LLMSkipped output must not be cached")
	}
}
