package engine

import (
	"context"
	"log/slog"

	"github.com/anatolykoptev/go-engine/search"
)

// SearchBraveAPIDirect calls go-engine's SearchBraveAPI and returns results
// as SearxngResult (= sources.Result type alias in go-search).
// Nil return on any error — caller treats empty results as "nothing to fuse".
func SearchBraveAPIDirect(ctx context.Context, query, apiKey string) []SearxngResult {
	results, err := search.SearchBraveAPI(ctx, apiKey, query, reg)
	if err != nil {
		slog.Warn("brave_api search error", slog.Any("error", err))
		return nil
	}
	// SearxngResult = sources.Result (type alias), so no conversion needed.
	return results
}
