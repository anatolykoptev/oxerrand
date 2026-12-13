package main

import (
	"context"
	"encoding/json"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// langAll is the language code meaning "all languages" — the default.
const langAll = "all"

// normLang normalises a language field: empty string → langAll.
func normLang(lang string) string {
	if lang == "" {
		return langAll
	}
	return lang
}

// cacheLoadJSON tries to load a cached value of type T from the engine cache.
// Returns the decoded value and true on hit; zero value and false on miss or
// decode error.
func cacheLoadJSON[T any](ctx context.Context, key string) (T, bool) {
	cached, ok := engine.CacheGet(ctx, key)
	if !ok {
		var zero T
		return zero, false
	}
	var out T
	if err := json.Unmarshal([]byte(cached.Answer), &out); err != nil {
		var zero T
		return zero, false
	}
	return out, true
}

// cacheStoreJSON marshals v and stores it in the engine cache wrapped in a
// SmartSearchOutput. query is stored in the Query field for context.
func cacheStoreJSON[T any](ctx context.Context, key, query string, v T) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	engine.CacheSet(ctx, key, engine.SmartSearchOutput{
		Query:  query,
		Answer: string(data),
	})
}

// fetchURLsParallel fetches URL content for each result whose URL is NOT in
// skipURLs. Returns a map of url -> fetched text.
func fetchURLsParallel(ctx context.Context, results []engine.SearxngResult, skipURLs map[string]bool) map[string]string {
	var urls []string
	for _, r := range results {
		if !skipURLs[r.URL] {
			urls = append(urls, r.URL)
		}
	}
	return engine.ParallelFetch(ctx, urls, func(ctx context.Context, url string) (string, error) {
		_, text, err := engine.FetchURLContent(ctx, url)
		return text, err
	})
}
