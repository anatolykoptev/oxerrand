package main

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// registerTwitterSearch keeps the legacy flat tool name alive — it delegates
// to the consolidated `twitter` tool's search_tweets path (same account pool,
// same mapping). New callers should use `twitter` action=search_tweets.
func registerTwitterSearch(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "twitter_search",
		Description: "Search Twitter/X for tweets matching a query (latest mode). Uses social account pool for credentials. Returns tweet text, author, likes, retweets, and URLs. Best for: real-time discussions, breaking news, community sentiment, trending topics.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input engine.TwitterSearchInput) (*mcp.CallToolResult, engine.TwitterSearchOutput, error) {
		out, err := handleTwitterSearch(ctx, input)
		return nil, out, err
	})
}

func handleTwitterSearch(ctx context.Context, input engine.TwitterSearchInput) (engine.TwitterSearchOutput, error) {
	if input.Query == "" {
		return engine.TwitterSearchOutput{}, fmt.Errorf("query is required")
	}
	if engine.Cfg.SocialClient == nil {
		return engine.TwitterSearchOutput{}, fmt.Errorf("twitter search not configured: GO_SOCIAL_URL not set")
	}

	limit := input.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}

	var out engine.TwitterOutput
	err := twitterSearchTweets(ctx, socialTwitterAPI{sc: engine.Cfg.SocialClient},
		engine.TwitterInput{Query: input.Query}, limit, &out)
	if err != nil {
		return engine.TwitterSearchOutput{}, err
	}
	return engine.TwitterSearchOutput{
		Query:  input.Query,
		Total:  len(out.Tweets),
		Tweets: out.Tweets,
	}, nil
}
