package main

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"

	"github.com/anatolykoptev/go-engine/queryclass"
	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-engine/text"
	"github.com/anatolykoptev/go-kit/strutil"
	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// rawSearchDefaultResults intentionally matches the prior hard cap (20):
	// a geocoding client posts {Query, Language} with no limit field, so silently narrowing the no-limit
	// default would halve its candidate set with no error and no detectable
	// signal. Per pr-review-council #92 (HIGH finding). Callers that want
	// fewer results opt in via the Limit field; callers that want more opt up
	// to rawSearchMaxResults (100).
	rawSearchDefaultResults = 20
	rawSearchMaxResults     = 100  // hard cap regardless of requested limit
	rawSearchDescMaxChars   = 250  // per-result description cap (runes)
	rawSnippetDedupSim      = 0.85 // BoW cosine threshold for near-duplicate snippets (same as research)

	// Source values shared with research (tool_smart_sources.go /
	// tool_smart_search.go). Centralized here so goconst does not flag the
	// string literals repeated across the package.
	sourceCode    = "code"
	sourceWeb     = "web"
	sourceYouTube = "youtube"
)

const rawSearchDescription = "Raw web search. Returns unprocessed, RRF-fused results with scores in JSON. " +
	"Broad-web sources: SearXNG (if configured) + direct scrapers (Bing, Yep, Yandex; DDG/Startpage/Brave/Reddit when enabled) + " +
	"stealth-render fallback when OX_BROWSER_ESCALATE=true. " +
	"Optional source param merges API sources (academic=arXiv, code=GitHub+GitLab+StackOverflow+Context7+crates.io+npm+Packagist+pkg.go.dev+RubyGems+NuGet+Hex.pm, twitter, youtube) into SERP results. " +
	"For source=code, returns repository and package-registry links (not code fragments). " +
	"No LLM, no rerank. " +
	"A zero-hit response with healthy sources is a normal success (total=0, degraded=false); " +
	"degraded=true flags an untrusted result (request deadline expired, all scraper legs blocked by censorship/DC-IP, or a configured source leg errored). " +
	"Use research for an extractive answer with per-fact source citations."

// rawCollect is the source-collection seam for raw_web_search. It defaults to
// engine.Collect (parallel SearXNG + direct scrapers + ox-browser, RRF-fused);
// tests override it to drive rawSearch without network. Caller=raw guarantees the
// pipeline never reaches the e5-large reranker / LLM (collect ≠ rerank).
var rawCollect = engine.Collect

// rawFetchAPISources is the API-source seam for raw_web_search's optional source
// routing. Tests override it to drive rawSearch with source=code/academic/etc.
// without network. Returns []SearxngResult (may be empty — source=web or no hits).
//
// For source=code, raw uses SearchGitHubRepos (repository links) instead of
// SearchGitHubCode (file-level code fragments) — an agent using raw wants repo
// links to explore, not code snippets. Other sources (academic, twitter, youtube)
// reuse the same functions as research.
var rawFetchAPISources = fetchRawAPISources

// fetchRawAPISources routes API-source fetching for raw_web_search. For most
// sources it delegates to fetchAPISources (shared with research); for source=code
// it builds its own mix using SearchGitHubRepos instead of SearchGitHubCode,
// plus package registries (crates.io, npm, Packagist, pkg.go.dev, RubyGems,
// NuGet, Hex.pm) and GitLab projects — all fetched in parallel via errgroup for ~2s
// total wall time instead of ~10-20s sequential.
// Deployment-configured vertical aliases use their configured API and render
// legs through the same shared fanout as research.
func fetchRawAPISources(ctx context.Context, input engine.SmartSearchInput) []engine.SearxngResult {
	result, ok := queryclass.FromContext(ctx)
	if ok && !routingModeLegacy() {
		var out []engine.SearxngResult
		for _, row := range selectedRouteProfiles(result, input.Query, input.Source) {
			if row.rawAPI != nil {
				out = append(out, row.rawAPI(ctx, input)...)
			}
		}
		return out
	}

	switch strings.ToLower(input.Source) {
	case sourceCode:
		// source=code for raw: parallel fan-out across all code sources.
		// Each source writes to its own slot; errors are logged but do not
		// cancel the group (one failed source should not kill the others).
		return fetchRawCodeAPISources(ctx, input)
	}
	// academic, twitter, youtube — identical to research; no GitHub divergence.
	return legacyFetchAPISources(ctx, input)
}

// rawCodeSourceTasks is the source=code fan-out for raw: the GitHub leg
// searches repositories (links to explore), not code fragments.
func rawCodeSourceTasks(ctx context.Context, query string) []searxngSourceTask {
	return sharedCodeSourceTasks(ctx, query, "raw_web_search", func() []engine.SearxngResult {
		ghRepos, err := sources.SearchGitHubRepos(ctx, query, "stars")
		if err != nil {
			slog.Warn("raw_web_search: github repo search error", slog.Any("error", err))
			return nil
		}
		return ghRepos
	})
}

// rawSearch runs the raw_web_search retrieval and maps the result set to
// RawSearchOutput. Extracted from the MCP handler closure so the degraded-vs-
// healthy contract is unit-testable against the real shipped code path.
//
// Contract:
//   - healthy zero-hit (sources answered, no matches) → Total=0, Degraded=false, nil error (kills the false-422)
//   - all broad-web legs failed/blocked, or ctx expired → Degraded=true + DegradeReason, nil error (HTTP 200)
//   - empty query → error
func rawSearch(ctx context.Context, input engine.RawSearchInput) (engine.RawSearchOutput, error) {
	if input.Query == "" {
		return engine.RawSearchOutput{}, errors.New("query is required")
	}
	ctx, routingResult, err := prepareRouting(ctx, input.Query, input.Language, input.TimeRange, input.Source, input.Tags)
	if err != nil {
		return engine.RawSearchOutput{}, err
	}
	routing := routingInfoFromResult(routingResult)
	lang := normLang(input.Language)
	src := strings.ToLower(input.Source)

	// A configured vertical route restricts SERP to its domains (same as
	// research), merges its API/render results, and carries a default language.
	// Unlike finalizeVerticalRoute (research), the raw path applies the default
	// only when normLang left the language empty. normLang maps empty input to
	// "all", so a raw call without a language keeps "all"; pinned by
	// TestRawSearch_VerticalLanguageAndTwoQueries.
	if v, asserted := rawVerticalAsserted(ctx, input); asserted && lang == "" && v.language != "" {
		lang = v.language
	}

	queries := rawSearchQueries(ctx, input)

	// Route through the shared collection seam (the same retrieval the research
	// pipeline uses) with Caller=raw. This gives raw the ox-browser leg + RRF
	// fusion it lacked, while the CallerRaw tag keeps it off the rerank/LLM path.
	results, err := rawCollect(ctx, input.Query, lang, engine.CollectOpts{
		Queries:   queries,
		TimeRange: input.TimeRange,
		Caller:    engine.CallerRaw,
	})

	// Optional API-source routing (issue #181): see mergeRawAPISources.
	if rawAPIRoutingEnabled(ctx, input, src) {
		results, err = mergeRawAPISources(ctx, input, src, results, err)
	}

	output := engine.RawSearchOutput{
		Query:   input.Query,
		Routing: routing,
		Results: make([]engine.RawResultItem, 0),
	}

	// In-band degradation (HTTP stays 200; Degraded is the signal). Two causes the
	// collection seam can observe, ctx first (it takes precedence over a generic
	// source error):
	//   - ctx expired/cancelled before any source returned → ctx_deadline
	//   - Collect returned a hard error → sources_failed. Covers two paths:
	//       • all direct scraper legs blocked (DirectStats.Attempted>0 && OK==0),
	//         the DC-IP / censorship degraded mode (go-engine v1.50.0 DirectStats)
	//       • a configured SearXNG leg failed and nothing came back
	//
	// A healthy zero-hit (err==nil, ctx live, len==0) is NOT degraded — it returns
	// 200 with Total=0.
	switch {
	case len(results) == 0 && ctx.Err() != nil:
		output.Degraded = true
		output.DegradeReason = engine.DegradeReasonContextDeadline
	case len(results) == 0 && err != nil:
		output.Degraded = true
		output.DegradeReason = engine.DegradeReasonSourcesFailed
	}
	if output.Degraded {
		engine.IncrRawSearchDegraded(output.DegradeReason)
		slog.Warn("raw_web_search degraded",
			slog.String("reason", output.DegradeReason),
			slog.String("query", input.Query),
		)
		return output, nil
	}

	// Apply domain filters. Non-content media/social domains are filtered unless
	// the caller explicitly opts in via IncludeMedia. Adult/NSFW/unsafe domains
	// are always filtered via RawSearchDomainFilter.
	if !input.IncludeMedia {
		results = engine.FilterByDomain(results, engine.Cfg.ResearchDomainFilter)
	}
	results = engine.FilterByDomain(results, engine.Cfg.RawSearchDomainFilter)
	// For the code route, drop encyclopedia/reference domains (Wikipedia, etc.)
	// that SERP returns for ambiguous terms like "serde", "hook", "react" —
	// they are never useful when the user explicitly asked for code sources.
	if rawCodeRouteSelected(ctx, input) {
		results = engine.FilterByDomain(results, codeSourceDomainFilter)
	}

	results = capRawResults(results, input.Limit)
	output.Total = len(results)
	output.Results = rawResultItems(results)
	return output, nil
}

// rawSearchQueries builds the SearXNG sub-queries. Most rows keep the single
// default query; a configured vertical row adds its prefix and site-restricted forms.
func rawSearchQueries(ctx context.Context, input engine.RawSearchInput) []engine.SearchQuery {
	result, ok := queryclass.FromContext(ctx)
	if !ok || routingModeLegacy() {
		if v, ok := verticalByAlias(input.Source); ok {
			return verticalSourceQueries(v, input.Query)
		}
		return []engine.SearchQuery{{Query: input.Query}}
	}

	rows := selectedRouteProfiles(result, input.Query, input.Source)
	if !routingHasAssertedTags(result) {
		out := []engine.SearchQuery{{Query: input.Query}}
		for _, row := range rows {
			if row.rawQueries != nil {
				out = appendUniqueSearchQueries(out, row.rawQueries(input.Query)...)
			}
		}
		return out
	}

	var out []engine.SearchQuery
	matched := false
	for _, row := range rows {
		if row.rawQueries == nil {
			continue
		}
		matched = true
		out = append(out, row.rawQueries(input.Query)...)
	}
	if matched {
		return out
	}
	return []engine.SearchQuery{{Query: input.Query}}
}

// rawVerticalAsserted reports whether the caller asked for a configured
// vertical route (explicit tag or source alias). An inferred vertical tag only
// adds legs; it must not default the language.
func rawVerticalAsserted(ctx context.Context, input engine.RawSearchInput) (vertical, bool) {
	result, ok := queryclass.FromContext(ctx)
	if !ok || routingModeLegacy() {
		return verticalByAlias(input.Source)
	}
	for _, row := range selectedRouteProfiles(result, input.Query, input.Source) {
		if row.vertical != nil && routeAsserted(result, row) {
			return *row.vertical, true
		}
	}
	return vertical{}, false
}

func rawRouteProfiles(ctx context.Context, input engine.RawSearchInput) []routeProfile {
	result, ok := queryclass.FromContext(ctx)
	if !ok || routingModeLegacy() {
		return nil
	}
	return selectedRouteProfiles(result, input.Query, input.Source)
}

func rawAPIRoutingEnabled(ctx context.Context, input engine.RawSearchInput, src string) bool {
	rows := rawRouteProfiles(ctx, input)
	if rows == nil {
		return src != "" && src != sourceWeb
	}
	for _, row := range rows {
		if row.rawAPI != nil {
			return true
		}
	}
	return false
}

func rawCodeRouteSelected(ctx context.Context, input engine.RawSearchInput) bool {
	rows := rawRouteProfiles(ctx, input)
	if rows == nil {
		return strings.EqualFold(input.Source, sourceCode)
	}
	for _, row := range rows {
		if row.key == sourceCode {
			return true
		}
	}
	return false
}

// mergeRawAPISources merges the same API sources research uses (arXiv, GitHub,
// SO, Context7, Twitter, YouTube) into the SERP results, then dedups and
// re-sorts. API sources are fast HTTP calls (1-2s); no LLM, no fetch, no
// rerank — raw contract preserved. Merged BEFORE the degraded check so a
// blocked SERP + working API source is NOT flagged degraded (there are real
// results). Returns serpErr cleared when the API delivered usable results.
func mergeRawAPISources(ctx context.Context, input engine.RawSearchInput, src string, results []engine.SearxngResult, serpErr error) ([]engine.SearxngResult, error) {
	apiResults := rawFetchAPISources(ctx, engine.SmartSearchInput{
		Query:     input.Query,
		Tags:      input.Tags,
		Source:    input.Source,
		Language:  input.Language,
		TimeRange: input.TimeRange,
	})
	if len(apiResults) == 0 {
		return results, serpErr
	}
	results = append(results, apiResults...)
	// Dedup by URL: when API sources and SERP return the same page
	// (e.g. a GitHub repo URL appears in both GitHub search and SERP),
	// keep only the highest-scored copy. Without this, the same URL
	// can appear twice in the output, wasting result slots.
	results = dedupByURL(results)
	// Snippet dedup: removes near-duplicate results by BoW cosine
	// similarity of title+content (threshold 0.85, same as research
	// pipeline). Catches semantic duplicates that URL dedup misses —
	// e.g. github.com/spatie/laravel-query-builder and
	// packagist.org/packages/spatie/laravel-query-builder have
	// different URLs but near-identical title+description.
	results = search.DedupSnippets(results, rawSnippetDedupSim)
	// Sort by score descending so API results (GitHub repos get
	// score 0.5-0.1, StackOverflow/arXiv carry their own scores) rank
	// above or interleaved with SERP results (RRF scores ~0.01-0.05).
	// Without this, API results with low/zero score would always land
	// at the tail and get cut by the limit cap — the user would never
	// see the GitHub repos they asked for with source=code.
	sort.Slice(results, func(i, j int) bool {
		return results[i].Score > results[j].Score
	})
	// If SERP errored but API delivered, clear err so the degraded gate
	// does not flag sources_failed — we have usable results.
	if len(results) > 0 {
		serpErr = nil
	}
	slog.Info("raw_web_search: api sources merged",
		slog.String("source", src),
		slog.Int("api_results", len(apiResults)),
		slog.Int("total", len(results)),
	)
	return results, serpErr
}

// capRawResults applies the result-count limit: default rawSearchDefaultResults
// (20), opt-in up to the hard cap rawSearchMaxResults (100) via limit.
func capRawResults(results []engine.SearxngResult, limit int) []engine.SearxngResult {
	if limit <= 0 {
		limit = rawSearchDefaultResults
	}
	if limit > rawSearchMaxResults {
		limit = rawSearchMaxResults
	}
	if len(results) > limit {
		results = results[:limit]
	}
	return results
}

func rawResultItems(results []engine.SearxngResult) []engine.RawResultItem {
	items := make([]engine.RawResultItem, 0, len(results))
	for _, r := range results {
		items = append(items, engine.RawResultItem{
			// CleanSnippet normalizes whitespace and strips CSS fragments; the
			// summarized search path applies the same normalizer to titles.
			Title: engine.CleanSnippet(r.Title),
			// CleanSnippet reuses the same whitespace/CSS-garbage normalizer the
			// summarized search path already applies (internal/engine/output.go)
			// on top of CleanHTML, then Truncate caps the noise so descriptions
			// don't dominate raw_web_search's payload.
			Description: strutil.Truncate(engine.CleanSnippet(text.CleanHTML(r.Content)), rawSearchDescMaxChars),
			URL:         r.URL,
			Score:       r.Score,
		})
	}
	return items
}

// codeSourceDomainFilter drops encyclopedia/reference domains from source=code
// results. SERP returns Wikipedia/Wiktionary/etc. for ambiguous terms like
// "serde", "hook", "react" — these are never useful when the user explicitly
// asked for code sources. Built once at init via NewDomainFilter.
var codeSourceDomainFilter = engine.NewDomainFilter([]string{
	"wikipedia.org",
	"wiktionary.org",
	"wikimedia.org",
	"britannica.com",
	"en.wiktionary.org",
	"en.wikipedia.org",
})

// dedupByURL is now engine.DedupByURL (shared between raw_web_search and research).
// Kept as a thin wrapper for backward compatibility with existing call sites.
func dedupByURL(results []engine.SearxngResult) []engine.SearxngResult {
	return engine.DedupByURL(results)
}

func registerRawSearch(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "raw_web_search",
		Description: rawSearchDescription + verticalAliasesToolDescription(),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input engine.RawSearchInput) (*mcp.CallToolResult, engine.RawSearchOutput, error) {
		out, err := rawSearch(ctx, input)
		return nil, out, err
	})
}
