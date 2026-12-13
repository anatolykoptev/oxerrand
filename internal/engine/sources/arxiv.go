package sources

import (
	"context"
	"log/slog"

	"github.com/anatolykoptev/go-engine/websearch"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

const arxivResultLimit = 10

// SearchArxiv queries the arXiv Atom API directly (no proxy needed).
// Returns results converted to engine.SearxngResult for pipeline integration.
func SearchArxiv(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	a := websearch.NewArxiv()
	results, err := a.Search(ctx, query, websearch.SearchOpts{Limit: arxivResultLimit})
	if err != nil {
		return nil, err
	}

	out := make([]engine.SearxngResult, 0, len(results))
	for _, r := range results {
		out = append(out, engine.SearxngResult{
			Title:   r.Title,
			URL:     r.URL,
			Content: r.Content,
			Score:   r.Score,
		})
	}

	slog.Debug("arxiv: search complete",
		slog.String("query", query),
		slog.Int("results", len(out)),
	)
	return out, nil
}
