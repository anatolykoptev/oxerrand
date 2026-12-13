package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/anatolykoptev/go-engine/pipeline"
	"github.com/anatolykoptev/go-engine/queryclass"
	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// wpDevSiteRestriction is appended to web search queries to focus on WordPress developer sites.
const wpDevSiteRestriction = ` site:developer.wordpress.org OR site:developer.wordpress.com OR site:developer.woocommerce.com OR site:make.wordpress.org OR site:learn.wordpress.org`

func registerWPDevSearch(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "wp_dev_search",
		Description: "Search WordPress developer documentation (Code Reference, hooks, REST API, Gutenberg) and return an LLM-summarized answer with citations.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input engine.WPDevSearchInput) (*mcp.CallToolResult, engine.SmartSearchOutput, error) {
		if input.Query == "" {
			return nil, engine.SmartSearchOutput{}, errors.New("query is required")
		}

		cacheKey := engine.CacheKey("wp_dev_search", input.Query, input.Language, input.TimeRange)
		if cached, ok := engine.CacheGet(ctx, cacheKey); ok {
			return nil, cached, nil
		}

		// Direct WordPress REST API (parallel, all 4 post types)
		wpResults, wpErr := sources.SearchWordPressAPI(ctx, input.Query)
		if wpErr != nil {
			slog.Warn("wordpress API error", slog.Any("error", wpErr))
		}

		// Combine WP-specific instruction with query-type format hint
		qt := engine.QueryTypeForFormat(queryclass.DetectFormat(input.Query))
		instruction := engine.WPDevInstruction
		if fmtHint, ok := engine.TypeInstructions[qt]; ok {
			instruction += "\n\n" + fmtHint
		}

		out, err := engine.RunSearchPipeline(ctx, input.Query, engine.PipelineOpts{
			Queries: []engine.SearchQuery{
				{Query: input.Query + wpDevSiteRestriction, Engines: "google"},
			},
			ExtraResults: wpResults,
			Language:     input.Language,
			TimeRange:    input.TimeRange,
			Instruction:  instruction,
			MaxPerDomain: 2,
			ContentLimit: 3000,
		})
		if err != nil {
			return nil, engine.SmartSearchOutput{}, err
		}
		result := pipeline.FormatOutput(out, pipeline.DefaultOutputOpts)
		engine.CacheSet(ctx, cacheKey, result)
		return nil, result, nil
	})
}
