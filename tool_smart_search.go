package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/anatolykoptev/go-engine/pipeline"
	"github.com/anatolykoptev/go-engine/queryclass"
	"github.com/anatolykoptev/go-engine/text"
	"github.com/anatolykoptev/go-kit/env"
	"github.com/anatolykoptev/go-kit/strutil"

	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// researchSem bounds concurrent research pipeline calls to prevent cascade
// overload of downstream services (ox-fetch, renderer, LLM proxy) when a
// client fans out multiple depth=deep queries in parallel.
//
// Without this semaphore, N parallel research calls spawn N full pipelines
// (search + fetch + LLM + CE + embed), each hitting shared infrastructure
// with no backpressure. Under burst (8-12 deep queries), fetch queues at
// ox-fetch for 15s+ per URL, the 150s tool timeout fires, and all queries
// return error=true with degraded bundles.
//
// Default 3 concurrent calls. Tunable via RESEARCH_MAX_CONCURRENT env.
// The semaphore is acquired AFTER cache check (cache hits bypass it) and
// BEFORE the pipeline starts (so the full search→LLM chain is bounded).
var researchSem = make(chan struct{}, env.Int("RESEARCH_MAX_CONCURRENT", defaultResearchMaxConcurrent))

// Test seams for handleSmartSearch. They default to the production functions;
// tests override them to pin the handler's branching without network or LLM calls.
var (
	smartExpandWebSearchQueries    = engine.ExpandWebSearchQueries
	smartFetchAPISources           = fetchAPISources
	smartFetchYouTubeSources       = fetchYouTubeSources
	smartYouTubeTranscriptsEnabled = sources.YouTubeTranscriptsEnabled
	smartResolveDomainOpts         = resolveDomainOpts
	smartRunSearchPipeline         = engine.RunSearchPipeline
)

const (
	defaultResearchMaxConcurrent = 3                // default cap for concurrent research pipeline calls (RESEARCH_MAX_CONCURRENT)
	wpDevContentLimit            = 3000             // max content chars for WP dev domain LLM calls
	ghCodeMaxPerDomain           = 5                // max results per domain for GitHub code search
	libDocsContentLimit          = 4000             // max content chars for library docs LLM calls
	lateExtraWait                = 20 * time.Second // bounds both the API/YouTube supplement fetch and the collect-stage merge window; a slow supplement is dropped, never gates the call
)

func buildSiteRestriction(repos []string) string {
	if len(repos) == 0 {
		return ""
	}
	var parts []string
	for _, r := range repos {
		parts = append(parts, "site:github.com/"+r)
	}
	return " " + strings.Join(parts, " OR ")
}

func registerSmartSearch(server *mcp.Server) {
	desc := "Web research pipeline: multi-source search → page fetch → embedding + cross-encoder rerank → extractive answer as JSON {answer, facts, sources}. " +
		"Unlike raw_web_search (a fused SERP), this reads fetched pages and returns key sentences linked to source URLs — prefer it when you need substance, not a link list. " +
		"Recurring topics resolve faster from a persistent library of cleaned source passages. " +
		"Depths: fast (~2s, snippets only), medium (~5s, fetched sources + extractive answer), default/deep (~8s, iterative follow-up queries, deepest rerank, structured answer). " +
		"Sources: web (default), academic, code, reddit, news, twitter, youtube."
	if !engine.Cfg.ResearchDisableLLM {
		desc += " Deep/default also run an LLM synthesis over the fetched sources."
	}
	desc += verticalAliasesToolDescription()
	mcp.AddTool(server, &mcp.Tool{
		Name:        "research",
		Description: desc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input engine.SmartSearchInput) (*mcp.CallToolResult, engine.ResearchOutput, error) {
		out, err := handleSmartSearch(ctx, input)
		return nil, out, err
	})
}

// resolveAutoDepth returns depth=fast for factual queries when no depth is explicitly set.
// Factual queries (price, date, "who is") don't benefit from full page fetch + LLM.
func resolveAutoDepth(query, depth string, formats ...queryclass.Format) string {
	if depth != "" {
		return depth
	}
	var format queryclass.Format
	if len(formats) > 0 {
		format = formats[0]
	} else {
		format = queryclass.DetectFormat(query)
	}
	if format == queryclass.FormatFact {
		return "fast"
	}
	// "compare function" is a noun-phrase lookup, not a comparison of two
	// operands; keep the legacy fast-path carve-out without a local comparator.
	lower := strings.ToLower(query)
	if format == queryclass.FormatComparison && strings.HasPrefix(lower, "what is ") && strings.Contains(lower, "compare function") {
		return "fast"
	}
	return depth
}

type smartSearchRequest struct {
	input    engine.SmartSearchInput
	cacheKey string
}

type smartSearchPlan struct {
	queries      []engine.SearchQuery
	extra        []engine.SearxngResult
	instruction  string
	contentLimit int
	urlRewriter  func(string) string
	maxPerDomain int
	minScore     float64
}

func handleSmartSearch(ctx context.Context, input engine.SmartSearchInput) (engine.ResearchOutput, error) {
	if input.Query == "" {
		return engine.ResearchOutput{}, errors.New("query is required")
	}
	ctx, routingResult, err := prepareRouting(ctx, input.Query, input.Language, input.TimeRange, input.Source, input.Tags)
	if err != nil {
		return engine.ResearchOutput{}, err
	}
	routing := routingInfoFromResult(routingResult)
	req := parseValidateSmartSearchInput(input, routingResult)
	input = req.input

	if cached, ok := engine.CacheGet(ctx, req.cacheKey); ok {
		return engine.NewResearchOutput(cached, routing), nil
	}

	release, err := acquireSmartSearchSemaphore(ctx, input.Depth)
	if err != nil {
		return engine.ResearchOutput{}, err
	}
	defer release()

	plan := planSmartSearch(ctx, input)
	finalizeSmartSearchPlan(ctx, &input, &plan)
	extraCh, cancelSuppl := startSmartSearchSupplements(ctx, input)
	defer cancelSuppl()

	out, err := runSmartSearch(ctx, input, plan, extraCh)
	result, err := assembleSmartSearchResult(ctx, req.cacheKey, out, err)
	if err != nil {
		return engine.ResearchOutput{}, err
	}
	return engine.NewResearchOutput(result, routing), nil
}

func parseValidateSmartSearchInput(input engine.SmartSearchInput, routingResult queryclass.Result) smartSearchRequest {
	input.Depth = resolveAutoDepth(input.Query, input.Depth, routingResult.Format)
	cacheParts := []string{"smart_search", input.Query, input.Language, input.TimeRange, input.Depth, input.Source}
	if tags := routingCachePart(routingResult); tags != "" {
		cacheParts = append(cacheParts, tags)
	}
	return smartSearchRequest{
		input:    input,
		cacheKey: engine.CacheKey(cacheParts...),
	}
}

func acquireSmartSearchSemaphore(ctx context.Context, depth string) (func(), error) {
	// Acquire research semaphore — bounds concurrent pipeline executions to
	// prevent cascade overload of downstream services under parallel deep
	// query bursts. Cache hits bypass the semaphore (no pipeline work).
	// On ctx cancellation while waiting, return immediately without burning
	// a slot.
	select {
	case researchSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	slog.Info("research: semaphore acquired",
		slog.Int("concurrent_cap", cap(researchSem)),
		slog.String("depth", depth),
	)
	return func() { <-researchSem }, nil
}

func planSmartSearch(ctx context.Context, input engine.SmartSearchInput) smartSearchPlan {
	queries := buildSourceQueries(ctx, input)

	// For deep mode, expand query into variants for broader coverage.
	if input.Depth == "deep" {
		queries = expandSmartSearchDeepQueries(ctx, input, queries)
	}

	extra, instruction, contentLimit, urlRewriter, maxPerDomain, minScore := smartResolveDomainOpts(ctx, input, &queries)
	return smartSearchPlan{
		queries:      queries,
		extra:        extra,
		instruction:  instruction,
		contentLimit: contentLimit,
		urlRewriter:  urlRewriter,
		maxPerDomain: maxPerDomain,
		minScore:     minScore,
	}
}

func expandSmartSearchDeepQueries(ctx context.Context, input engine.SmartSearchInput, queries []engine.SearchQuery) []engine.SearchQuery {
	// LLM expand with caching.
	cacheParts := []string{"expand", input.Query, input.Source}
	if result, ok := queryclass.FromContext(ctx); ok {
		if tags := routingCachePart(result); tags != "" {
			cacheParts = append(cacheParts, tags)
		}
	}
	expandCacheKey := engine.CacheKey(cacheParts...)
	if cached, ok := engine.ContentCacheGet(ctx, expandCacheKey); ok {
		queries = appendCachedSmartSearchVariants(queries, cached)
	} else if !engine.Cfg.ResearchDisableLLM {
		queries = expandAndCacheSmartSearchVariants(ctx, queries, input.Query, expandCacheKey)
	}
	return appendDeterministicSmartSearchVariants(ctx, queries, input.Query)
}

func appendCachedSmartSearchVariants(queries []engine.SearchQuery, cached string) []engine.SearchQuery {
	var cachedVariants []string
	if json.Unmarshal([]byte(cached), &cachedVariants) != nil {
		return queries
	}
	for _, v := range cachedVariants {
		queries = append(queries, engine.SearchQuery{Query: v})
	}
	slog.Info("query expanded (cached)", slog.Any("variants", cachedVariants))
	return queries
}

func expandAndCacheSmartSearchVariants(ctx context.Context, queries []engine.SearchQuery, query, cacheKey string) []engine.SearchQuery {
	variants, err := smartExpandWebSearchQueries(ctx, query, 2)
	if err != nil || len(variants) == 0 {
		return queries
	}
	slog.Info("query expanded", slog.Any("variants", variants))
	for _, v := range variants {
		queries = append(queries, engine.SearchQuery{Query: v})
	}
	if data, err := json.Marshal(variants); err == nil {
		engine.ContentCacheSet(ctx, cacheKey, string(data))
	}
	return queries
}

func legacyDomainVariantRows(query string) []routeProfile {
	var key string
	switch text.DetectQueryDomain(query) {
	case engine.QdWordPress:
		key = "code.wordpress"
	case engine.QdClaudeCode:
		key = "code.claude"
	case engine.QdGitHubRepo:
		key = "code.repo"
	case engine.QdLibDocs:
		key = "code.libdocs"
	default:
		return nil
	}
	for _, row := range routingTable {
		if row.key == key {
			return []routeProfile{row}
		}
	}
	return nil
}

func appendDeterministicSmartSearchVariants(ctx context.Context, queries []engine.SearchQuery, query string) []engine.SearchQuery {
	// Domain-specific deterministic variants (free, no LLM).
	var rows []routeProfile
	if result, ok := queryclass.FromContext(ctx); ok && !routingModeLegacy() {
		rows = selectedRouteProfiles(result, query, "")
	} else {
		rows = legacyDomainVariantRows(query)
	}
	for _, v := range routeVariantQueries(rows, query) {
		queries = append(queries, engine.SearchQuery{Query: v})
	}

	// Deterministic rewrite as an additional query variant.
	if rewritten := engine.RewriteQueryDeterministic(query); rewritten != query {
		queries = append(queries, engine.SearchQuery{Query: rewritten})
	}

	// If original query is non-English, also search with original text.
	if strutil.DetectLang(query) != strutil.LangEN {
		queries = append(queries, engine.SearchQuery{Query: query})
	}
	return queries
}

func startSmartSearchSupplements(ctx context.Context, input engine.SmartSearchInput) (<-chan []engine.SearxngResult, context.CancelFunc) {
	// API/YouTube supplements are best-effort: they run concurrently with the
	// whole pipeline and merge into the fusion only if delivered within
	// lateExtraWait. A slow yt-dlp transcript fetch must never gate the call —
	// previously <-apiCh blocked RunSearchPipeline until every supplement
	// finished, letting a ~2min youtube fetch consume the entire ctx budget
	// and error the request.
	extraCh := make(chan []engine.SearxngResult, 1)
	supplCtx, cancelSuppl := context.WithTimeout(ctx, lateExtraWait)
	go collectSmartSearchSupplements(supplCtx, input, extraCh)
	return extraCh, cancelSuppl
}

func collectSmartSearchSupplements(ctx context.Context, input engine.SmartSearchInput, extraCh chan<- []engine.SearxngResult) {
	results := smartFetchAPISources(ctx, input)
	// In deep mode, supplement with YouTube transcripts — a single
	// transcript (ProcessLimit 1), matching the one best chunk kept below.
	if input.Depth == "deep" && strings.ToLower(input.Source) != sourceYouTube && smartYouTubeTranscriptsEnabled() {
		ytResults := smartFetchYouTubeSources(ctx, input.Query, input.Language, input.TimeRange, &engine.YouTubeOpts{ProcessLimit: 1})
		if len(ytResults) > 1 {
			ytResults = ytResults[:1]
		}
		if len(ytResults) > 0 {
			results = append(results, ytResults...)
			slog.Info("research: youtube supplement added", slog.Int("results", len(ytResults)))
		}
	}
	extraCh <- results
}

func finalizeSmartSearchPlan(ctx context.Context, input *engine.SmartSearchInput, plan *smartSearchPlan) {
	if input.Source != "" || len(input.Tags) > 0 {
		plan.minScore = 0
	}
	if result, ok := queryclass.FromContext(ctx); ok && !routingModeLegacy() {
		for _, row := range selectedRouteProfiles(result, input.Query, input.Source) {
			if row.finalize != nil && routeAsserted(result, row) {
				row.finalize(input, plan)
			}
		}
	} else if v, ok := verticalByAlias(input.Source); ok {
		finalizeVerticalRoute(v, input, plan)
	}

	if plan.instruction != "" {
		format := queryclass.DetectFormat(input.Query)
		if result, ok := queryclass.FromContext(ctx); ok {
			format = result.Format
		}
		if fmtHint, ok := engine.TypeInstructions[queryTypeForFormat(format)]; ok {
			plan.instruction += "\n\n" + fmtHint
		}
	}
}

func runSmartSearch(ctx context.Context, input engine.SmartSearchInput, plan smartSearchPlan, extraCh <-chan []engine.SearxngResult) (engine.SmartSearchOutput, error) {
	return smartRunSearchPipeline(ctx, input.Query, engine.PipelineOpts{
		Queries:        plan.queries,
		ExtraResults:   plan.extra,
		LateExtra:      extraCh,
		LateExtraWait:  lateExtraWait,
		Language:       input.Language,
		TimeRange:      input.TimeRange,
		Instruction:    plan.instruction,
		Depth:          input.Depth,
		MinScore:       plan.minScore,
		MinKeep:        3,
		MaxPerDomain:   plan.maxPerDomain,
		ContentLimit:   plan.contentLimit,
		URLRewriter:    plan.urlRewriter,
		IncludeMedia:   input.IncludeMedia,
		BoardDiscovery: input.BoardDiscovery,
	})
}

func assembleSmartSearchResult(ctx context.Context, cacheKey string, out engine.SmartSearchOutput, err error) (engine.SmartSearchOutput, error) {
	if err != nil {
		return engine.SmartSearchOutput{}, err
	}
	result := pipeline.FormatOutput(out, pipeline.DefaultOutputOpts)
	// Skip cache write on degraded (LLM-skipped) output so the next request
	// retries the LLM chain instead of serving a cached embedding-answer
	// forever after a transient LLM proxy outage.
	if !result.LLMSkipped {
		engine.CacheSet(ctx, cacheKey, result)
	}
	return result, nil
}

func legacyBuildSourceQueries(input engine.SmartSearchInput) []engine.SearchQuery {
	switch strings.ToLower(input.Source) {
	case sourceAcademic:
		return academicSourceQueries(input.Query)
	case sourceCode:
		return codeSourceQueries(input.Query)
	case sourceReddit:
		return redditSourceQueries(input.Query)
	case sourceNews:
		return newsSourceQueries(input.Query)
	case sourceTwitter:
		return nil
	case sourceYouTube:
		return youtubeSourceQueries(input.Query)
	}
	if v, ok := verticalByAlias(input.Source); ok {
		return verticalSourceQueries(v, input.Query)
	}
	return defaultWebSourceQueries(input.Query)
}

func defaultWebSourceQueries(query string) []engine.SearchQuery {
	return []engine.SearchQuery{
		{Query: query},
		{Query: query, Engines: engineGoogle},
	}
}

func buildSourceQueries(ctx context.Context, input engine.SmartSearchInput) []engine.SearchQuery {
	result, ok := queryclass.FromContext(ctx)
	if !ok || routingModeLegacy() {
		return legacyBuildSourceQueries(input)
	}
	rows := selectedRouteProfiles(result, input.Query, input.Source)
	if len(rows) == 0 {
		return defaultWebSourceQueries(input.Query)
	}
	if !routingHasAssertedTags(result) {
		out := defaultWebSourceQueries(input.Query)
		for _, row := range rows {
			if row.smartQueries != nil {
				out = appendUniqueSearchQueries(out, row.smartQueries(input.Query)...)
			}
		}
		return out
	}
	var out []engine.SearchQuery
	matched := false
	for _, row := range rows {
		if row.smartQueries == nil {
			continue
		}
		matched = true
		out = append(out, row.smartQueries(input.Query)...)
	}
	if !matched {
		return defaultWebSourceQueries(input.Query)
	}
	return out
}
