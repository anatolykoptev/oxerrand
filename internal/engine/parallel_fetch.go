package engine

import (
	"context"

	"github.com/anatolykoptev/go-engine/pipeline"
)

// ParallelFetch fetches URL content in parallel, returning url->text map.
func ParallelFetch(ctx context.Context, urls []string, fetchFn func(ctx context.Context, url string) (string, error)) map[string]string {
	results := pipeline.ParallelFetch(ctx, urls, fetchFn)
	m := make(map[string]string, len(results))
	for _, r := range results {
		if r.Err == nil && r.Content != "" {
			m[r.URL] = r.Content
		}
	}
	return m
}
