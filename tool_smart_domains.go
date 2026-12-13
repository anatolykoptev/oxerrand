package main

import (
	"context"
	"log/slog"
	"strings"

	"github.com/anatolykoptev/go-engine/queryclass"
	"github.com/anatolykoptev/go-engine/text"

	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
)

// resolveDomainOpts selects domain handlers from the prepared queryclass result.
// Without that result no tag-driven handler runs; legacy mode keeps the old
// substring detector as the rollback path.
func resolveDomainOpts(ctx context.Context, input engine.SmartSearchInput, queries *[]engine.SearchQuery) (
	extra []engine.SearxngResult,
	instruction string,
	contentLimit int,
	urlRewriter func(string) string,
	maxPerDomain int,
	minScore float64,
) {
	if routingModeLegacy() {
		return legacyResolveDomainOpts(ctx, input, queries)
	}
	result, ok := queryclass.FromContext(ctx)
	if !ok {
		return nil, "", 0, nil, 0, 0
	}
	merged := domainRouteOpts{}
	for _, row := range selectedRouteProfiles(result, input.Query, input.Source) {
		if row.handler == nil {
			continue
		}
		merged = mergeDomainRouteOpts(merged, row.handler(ctx, input, queries))
	}
	return merged.extra, merged.instruction, merged.contentLimit, merged.urlRewriter, merged.maxPerDomain, merged.minScore
}

func mergeDomainRouteOpts(base, add domainRouteOpts) domainRouteOpts {
	base.extra = append(base.extra, add.extra...)
	if add.instruction != "" {
		if base.instruction != "" {
			base.instruction += "\n\n"
		}
		base.instruction += add.instruction
	}
	if add.contentLimit > 0 && (base.contentLimit == 0 || add.contentLimit < base.contentLimit) {
		base.contentLimit = add.contentLimit
	}
	if base.urlRewriter == nil {
		base.urlRewriter = add.urlRewriter
	}
	if add.maxPerDomain > base.maxPerDomain {
		base.maxPerDomain = add.maxPerDomain
	}
	if add.minScore < base.minScore || base.minScore == 0 {
		base.minScore = add.minScore
	}
	return base
}

func legacyResolveDomainOpts(ctx context.Context, input engine.SmartSearchInput, queries *[]engine.SearchQuery) (
	extra []engine.SearxngResult,
	instruction string,
	contentLimit int,
	urlRewriter func(string) string,
	maxPerDomain int,
	minScore float64,
) {
	minScore = 0 // no score filter — FuseWRR normalizes scores below 1.0
	domain := text.DetectQueryDomain(input.Query)

	switch domain {
	case engine.QdWordPress:
		extra, instruction, contentLimit, minScore = resolveWordPressDomain(ctx, input, queries)
	case engine.QdClaudeCode:
		extra, instruction, urlRewriter, maxPerDomain, minScore = resolveClaudeCodeDomain(ctx, input, queries)
	case engine.QdGitHubRepo:
		instruction = resolveGitHubRepoDomain(queries, input.Query)
	case engine.QdLibDocs:
		extra, instruction, contentLimit, minScore = resolveLibDocsDomain(ctx, input)
	case engine.QdHuggingFace:
		extra, instruction, minScore = resolveHuggingFaceDomain(ctx, input)
	}
	return
}

// resolveWordPressDomain configures pipeline options for WordPress queries.
func resolveWordPressDomain(ctx context.Context, input engine.SmartSearchInput, queries *[]engine.SearchQuery) (
	extra []engine.SearxngResult, instruction string, contentLimit int, minScore float64,
) {
	wpResults, err := sources.SearchWordPressAPI(ctx, input.Query)
	if err != nil {
		slog.Warn("smart_search: wp api error", slog.Any("error", err))
	} else {
		extra = wpResults
	}
	*queries = append(*queries, engine.SearchQuery{
		Query: input.Query + wpDevSiteRestriction, Engines: "google",
	})
	return extra, engine.WPDevInstruction, wpDevContentLimit, 0
}

// resolveClaudeCodeDomain configures pipeline options for Claude Code / GitHub code queries.
func resolveClaudeCodeDomain(ctx context.Context, input engine.SmartSearchInput, queries *[]engine.SearchQuery) (
	extra []engine.SearxngResult, instruction string, urlRewriter func(string) string, maxPerDomain int, minScore float64,
) {
	ghResp, err := sources.SearchGitHubCode(ctx, input.Query, githubSearchRepos, "", "", "", ghCodeMaxPerDomain, 0)
	if err != nil {
		slog.Warn("smart_search: gh code search error", slog.Any("error", err))
	} else {
		extra = ghResp.Results
	}
	*queries = append(*queries, engine.SearchQuery{
		Query: input.Query + buildSiteRestriction(githubSearchRepos), Engines: "google,github",
	})
	return extra, engine.GHCodeSearchInstruction, engine.GithubRawURL, ghCodeMaxPerDomain, 0
}

// resolveGitHubRepoDomain configures pipeline options for GitHub repo discovery queries.
func resolveGitHubRepoDomain(queries *[]engine.SearchQuery, query string) string {
	*queries = append(*queries, engine.SearchQuery{
		Query: query + " site:github.com", Engines: "google",
	})
	return engine.GHRepoSearchInstruction
}

// resolveLibDocsDomain configures pipeline options for library documentation queries.
func resolveLibDocsDomain(ctx context.Context, input engine.SmartSearchInput) (
	extra []engine.SearxngResult, instruction string, contentLimit int, minScore float64,
) {
	libName := text.ExtractLibraryName(input.Query)
	if result, ok := queryclass.FromContext(ctx); ok && !routingModeLegacy() && strings.TrimSpace(result.Library) != "" {
		libName = result.Library
	}
	if libName != "" {
		c7Results, err := sources.SearchContext7(ctx, input.Query, libName)
		if err != nil {
			slog.Warn("smart_search: context7 error", slog.Any("error", err))
		} else {
			extra = c7Results
		}
	}
	return extra, engine.LibDocsInstruction, libDocsContentLimit, 0
}

// resolveHuggingFaceDomain configures pipeline options for HuggingFace model search queries.
func resolveHuggingFaceDomain(ctx context.Context, input engine.SmartSearchInput) (
	extra []engine.SearxngResult, instruction string, minScore float64,
) {
	hfResults, err := sources.SearchHuggingFace(ctx, engine.HFModelSearchInput{Query: input.Query, Limit: 10})
	if err != nil {
		slog.Warn("smart_search: hf model search error", slog.Any("error", err))
	} else {
		for _, m := range hfResults {
			extra = append(extra, engine.SearxngResult{
				Title:   m.ID,
				URL:     m.URL,
				Content: sources.HFModelSnippet(m),
			})
		}
	}
	return extra, engine.HFModelSearchInstruction, 0
}
