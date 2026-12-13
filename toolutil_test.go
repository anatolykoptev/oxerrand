package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/go-kit/strutil"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// initTestEngine sets up a minimal engine config for cache tests.
func initTestEngine(t *testing.T) {
	t.Helper()
	engine.Init(engine.Config{
		LLMTemperature:       0.7,
		LLMMaxTokens:         1000,
		MaxFetchURLs:         4,
		MaxContentChars:      4000,
		FetchTimeout:         5 * time.Second,
		CacheMaxEntries:      100,
		CacheCleanupInterval: time.Minute,
	})
	engine.InitCache(context.Background(), "", 30*time.Second, 100, time.Minute)
}

// --- normLang ---

func TestNormLang_Empty(t *testing.T) {
	if got := normLang(""); got != "all" {
		t.Errorf("expected 'all', got %q", got)
	}
}

func TestNormLang_NonEmpty(t *testing.T) {
	for _, lang := range []string{"en", "ru", "zh", "all"} {
		if got := normLang(lang); got != lang {
			t.Errorf("normLang(%q) = %q, want %q", lang, got, lang)
		}
	}
}

// --- cacheStoreJSON / cacheLoadJSON ---

type testPayload struct {
	Name  string `json:"name"`
	Value int    `json:"value"`
}

func TestCacheStoreAndLoadJSON_RoundTrip(t *testing.T) {
	initTestEngine(t)
	ctx := context.Background()

	key := engine.CacheKey("toolutil_test", "roundtrip")
	want := testPayload{Name: "hello", Value: 42}

	cacheStoreJSON(ctx, key, "roundtrip", want)

	got, ok := cacheLoadJSON[testPayload](ctx, key)
	if !ok {
		t.Fatal("expected cache hit after store")
	}
	if got.Name != want.Name || got.Value != want.Value {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestCacheLoadJSON_Miss(t *testing.T) {
	initTestEngine(t)
	ctx := context.Background()

	key := engine.CacheKey("toolutil_test", "definitely_missing_key_xyz")
	_, ok := cacheLoadJSON[testPayload](ctx, key)
	if ok {
		t.Error("expected cache miss for unknown key")
	}
}

func TestCacheLoadJSON_CorruptData(t *testing.T) {
	initTestEngine(t)
	ctx := context.Background()

	key := engine.CacheKey("toolutil_test", "corrupt")
	// Store non-JSON garbage
	engine.CacheSet(ctx, key, engine.SmartSearchOutput{
		Query:  "corrupt",
		Answer: "this is {not valid json",
	})

	_, ok := cacheLoadJSON[testPayload](ctx, key)
	if ok {
		t.Error("expected false on corrupt JSON, got true")
	}
}

func TestCacheStoreJSON_PreservesQuery(t *testing.T) {
	initTestEngine(t)
	ctx := context.Background()

	key := engine.CacheKey("toolutil_test", "query_check")
	cacheStoreJSON(ctx, key, "my query", testPayload{Name: "test"})

	cached, ok := engine.CacheGet(ctx, key)
	if !ok {
		t.Fatal("expected cache hit")
	}
	if cached.Query != "my query" {
		t.Errorf("expected query 'my query', got %q", cached.Query)
	}
}

// --- fetchURLsParallel ---

func TestFetchURLsParallel_SkipsKnownURLs(t *testing.T) {
	// Set up a test server that returns content
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello from test server"))
	}))
	defer srv.Close()

	initTestEngine(t)
	ctx := context.Background()

	results := []engine.SearxngResult{
		{URL: srv.URL + "/page1"},
		{URL: srv.URL + "/page2"},
	}
	skip := map[string]bool{
		srv.URL + "/page1": true, // should be skipped
	}

	contents := fetchURLsParallel(ctx, results, skip)

	if _, fetched := contents[srv.URL+"/page1"]; fetched {
		t.Error("page1 should have been skipped")
	}
}

func TestFetchURLsParallel_EmptyResults(t *testing.T) {
	initTestEngine(t)
	ctx := context.Background()

	contents := fetchURLsParallel(ctx, nil, nil)
	if len(contents) != 0 {
		t.Errorf("expected empty map, got %d entries", len(contents))
	}
}

func TestFetchURLsParallel_AllSkipped(t *testing.T) {
	initTestEngine(t)
	ctx := context.Background()

	results := []engine.SearxngResult{
		{URL: "https://example.com/a"},
		{URL: "https://example.com/b"},
	}
	skip := map[string]bool{
		"https://example.com/a": true,
		"https://example.com/b": true,
	}

	contents := fetchURLsParallel(ctx, results, skip)
	if len(contents) != 0 {
		t.Errorf("all URLs skipped, expected empty map, got %d entries", len(contents))
	}
}

func TestFetchURLsParallel_NilSkipMap(t *testing.T) {
	initTestEngine(t)
	ctx := context.Background()

	// Should not panic with nil skipURLs
	contents := fetchURLsParallel(ctx, []engine.SearxngResult{
		{URL: "https://nonexistent.invalid/path"},
	}, nil)
	// The fetch will fail (bad URL), map should be empty but no panic
	_ = contents
}

// --- strutil.TruncateWith ---

func TestTruncateWith_NilSuffix(t *testing.T) {
	s := strings.Repeat("x", 100)
	got := strutil.TruncateWith(s, 10, "")
	if len([]rune(got)) != 10 {
		t.Errorf("expected 10 runes, got %d", len([]rune(got)))
	}
	if strings.HasSuffix(got, "...") {
		t.Error("should not append suffix when suffix is empty")
	}
}

func TestTruncateWith_WithSuffix(t *testing.T) {
	s := strings.Repeat("a", 100)
	got := strutil.TruncateWith(s, 10, "...")
	if !strings.HasSuffix(got, "...") {
		t.Errorf("expected '...', got %q", got)
	}
	runes := []rune(got)
	if len(runes) != 13 {
		t.Errorf("expected 13 runes (10+'...'), got %d", len(runes))
	}
}

func TestTruncateWith_NoTruncationNeeded(t *testing.T) {
	s := "short"
	got := strutil.TruncateWith(s, 100, "...")
	if got != s {
		t.Errorf("expected unchanged string, got %q", got)
	}
}
