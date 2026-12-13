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

func registerHFDatasetSearch(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "hf_dataset_search",
		Description: "Search and discover datasets on HuggingFace Hub. Returns structured dataset info (likes, downloads, tags) with an LLM-generated recommendation summary. Best for: finding training data, benchmark datasets, domain-specific corpora.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input engine.HFDatasetSearchInput) (*mcp.CallToolResult, engine.HFDatasetSearchOutput, error) {
		if input.Query == "" {
			return nil, engine.HFDatasetSearchOutput{}, errors.New("query is required")
		}

		cacheKey := engine.CacheKey("hf_dataset_search", input.Query, input.Sort, strconv.Itoa(input.Limit))
		if out, ok := cacheLoadJSON[engine.HFDatasetSearchOutput](ctx, cacheKey); ok {
			return nil, out, nil
		}

		datasets, err := sources.SearchHuggingFaceDatasets(ctx, input)
		if err != nil {
			return nil, engine.HFDatasetSearchOutput{}, fmt.Errorf("HuggingFace dataset search failed: %w", err)
		}

		out, err := sources.SummarizeHFDatasets(ctx, input.Query, datasets)
		if err != nil {
			return nil, engine.HFDatasetSearchOutput{}, fmt.Errorf("HuggingFace dataset summarization failed: %w", err)
		}

		cacheStoreJSON(ctx, cacheKey, input.Query, out)
		return nil, out, nil
	})
}
