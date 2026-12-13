package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/anatolykoptev/go-kit/strutil"
	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Bounds for max_length. The default is intentionally small — most callers
// (e.g. code-research sweeps) read several URLs per pass, so the per-call
// default is the dominant token sink; a caller that genuinely needs a long
// document can opt in via max_length, up to the hard cap. The hard cap makes
// "don't dump the whole page" an enforced bound rather than an advisory one.
const (
	urlReadDefaultMaxLength = 4000
	urlReadHardMaxLength    = 20000
)

// resolveURLReadMaxLength applies the default/hard-cap bounds to a caller-
// supplied max_length. Extracted from the handler closure so the bounds are
// unit-testable without a live fetch (same pattern as rawSearch below).
func resolveURLReadMaxLength(requested int) int {
	maxLen := requested
	if maxLen <= 0 {
		maxLen = urlReadDefaultMaxLength
	}
	if maxLen > urlReadHardMaxLength {
		maxLen = urlReadHardMaxLength
	}
	return maxLen
}

// fetchURLContentFn is the normal page-fetch leg. Tests replace it so the
// Reddit archive fallthrough can be exercised without network access.
var fetchURLContentFn = engine.FetchURLContent

// readURL is the web_url_read fetch path, extracted from the MCP registration
// closure so tests can drive the real routing decisions.
func readURL(ctx context.Context, input engine.URLReadInput) (engine.URLReadOutput, error) {
	if input.URL == "" {
		return engine.URLReadOutput{}, errors.New("url is required")
	}
	maxLen := resolveURLReadMaxLength(input.MaxLength)

	if postID, ok := engine.RedditThreadIDFromURL(input.URL); ok && engine.RedditArchiveEnabled() {
		archived, err := engine.FetchRedditArchiveThread(ctx, postID, maxLen)
		if err == nil {
			return engine.URLReadOutput{
				URL:       input.URL,
				Title:     archived.Title,
				Content:   archived.Content,
				Truncated: archived.OutputTruncated,
			}, nil
		}
		slog.Warn("web_url_read: reddit archive fetch failed; using normal fetch",
			slog.String("post_id", postID), slog.Any("error", err))
	}

	// Convert GitHub blob URLs to raw content URLs.
	fetchURL := engine.GithubRawURL(input.URL)

	var title, content string
	var err error
	if engine.IsRawGitHubURL(fetchURL) {
		content, err = engine.FetchRawContentWithFallback(ctx, fetchURL)
		title = input.URL
	} else {
		title, content, err = fetchURLContentFn(ctx, fetchURL)
	}
	if err != nil {
		return engine.URLReadOutput{}, fmt.Errorf("fetch failed: %w", err)
	}
	if engine.IsGarbageContent(content) {
		return engine.URLReadOutput{}, errors.New("fetch failed: page returned no meaningful content")
	}

	truncated := len([]rune(content)) > maxLen
	if truncated {
		content = strutil.TruncateWith(content, maxLen, "")
	}

	return engine.URLReadOutput{
		URL:       input.URL,
		Title:     title,
		Content:   content,
		Truncated: truncated,
	}, nil
}

func registerURLRead(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "web_url_read",
		Description: "Fetch a URL and extract its main text content. Returns JSON with title, content, and truncation status.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input engine.URLReadInput) (*mcp.CallToolResult, engine.URLReadOutput, error) {
		out, err := readURL(ctx, input)
		if err != nil {
			return nil, engine.URLReadOutput{}, err
		}
		return nil, out, nil
	})
}
