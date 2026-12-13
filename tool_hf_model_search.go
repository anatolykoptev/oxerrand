package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func registerHFModelSearch(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "hf_model_search",
		Description: "Search and discover AI models on HuggingFace Hub. Returns structured model info (likes, downloads, task, tags) with an LLM-generated recommendation summary. Best for: finding models by task, comparing options, discovering trending models in a domain.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input engine.HFModelSearchInput) (*mcp.CallToolResult, engine.HFModelSearchOutput, error) {
		if input.Query == "" && input.Task == "" {
			return nil, engine.HFModelSearchOutput{}, errors.New("query or task is required")
		}

		cacheKey := engine.CacheKey("hf_model_search", input.Query, input.Task, input.Library, input.Sort, strconv.Itoa(input.Limit))
		if out, ok := cacheLoadJSON[engine.HFModelSearchOutput](ctx, cacheKey); ok {
			return nil, out, nil
		}

		models, err := sources.SearchHuggingFace(ctx, input)
		if err != nil {
			return nil, engine.HFModelSearchOutput{}, fmt.Errorf("HuggingFace search failed: %w", err)
		}

		out, err := sources.SummarizeHFResults(ctx, input.Query, models)
		if err != nil {
			return nil, engine.HFModelSearchOutput{}, fmt.Errorf("HuggingFace summarization failed: %w", err)
		}

		cacheStoreJSON(ctx, cacheKey, input.Query, out)
		return nil, out, nil
	})
}
