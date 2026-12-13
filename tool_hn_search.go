package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func registerHNSearch(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "hn_search",
		Description: "Search HackerNews discussions and stories via Algolia API. Returns top stories with points, comments, and an LLM-generated summary of community opinions. Best for: tech discussions, opinions on tools/libraries, Show HN projects, trending tech topics.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, input engine.HNSearchInput) (*mcp.CallToolResult, engine.HNSearchOutput, error) {
		// Check cache
		cacheKey := engine.CacheKey("hn_search", input.Query, input.TimeRange)
		if cached, ok := engine.CacheGet(ctx, cacheKey); ok {
			var out engine.HNSearchOutput
			if err := json.Unmarshal([]byte(cached.Answer), &out); err == nil {
				return nil, out, nil
			}
			// Fallback: return cached answer as summary
			return nil, engine.HNSearchOutput{Query: input.Query, Summary: cached.Answer}, nil
		}

		// Search HN
		results, err := sources.SearchHackerNews(ctx, input)
		if err != nil {
			return nil, engine.HNSearchOutput{}, fmt.Errorf("HN search failed: %w", err)
		}

		// Summarize
		out, err := sources.SummarizeHNResults(ctx, input.Query, results)
		if err != nil {
			return nil, engine.HNSearchOutput{}, fmt.Errorf("HN summarization failed: %w", err)
		}

		cacheStoreJSON(ctx, cacheKey, input.Query, out)
		return nil, out, nil
	})
}
