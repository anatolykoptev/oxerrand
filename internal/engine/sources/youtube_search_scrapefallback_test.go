package sources

// youtube_search_scrapefallback_test.go — tests that SearchYouTube gracefully degrades
// to scrape when the Data API returns an error (quota exceeded, network failure, etc.).
//
// Falsification contract:
//   TestSearchYouTubeDataAPIFailFallsBackToScrape: remove the scrape-fallback code path after
//   Data-API error → SearchYouTube returns a hard error instead of scrape results → RED.

import (
	"context"
	"fmt"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// TestSearchYouTubeDataAPIFailFallsBackToScrape verifies the graceful-degrade contract:
// when the Data API returns an error (403 quota, network), SearchYouTube must NOT propagate
// the error to the caller — it must fall back to the scrape path transparently.
//
// Seam: ytDataAPISearchFn and ytInitialDataSearchFn are package-level vars that the test
// overrides. ytCapCheckFn is overridden to bypass Redis (pure unit test, no real Redis needed).
func TestSearchYouTubeDataAPIFailFallsBackToScrape(t *testing.T) {
	// Save and restore all seam vars + config.
	origAPIKey := engine.Cfg.YouTubeAPIKey
	origCapCheck := ytCapCheckFn
	origDataAPI := ytDataAPISearchFn
	origScrape := ytInitialDataSearchFn
	defer func() {
		engine.Cfg.YouTubeAPIKey = origAPIKey
		ytCapCheckFn = origCapCheck
		ytDataAPISearchFn = origDataAPI
		ytInitialDataSearchFn = origScrape
	}()

	// Wire: non-empty API key so the Data-API branch is entered.
	engine.Cfg.YouTubeAPIKey = "test-api-key-for-seam"

	// Cap check: always allowed (bypasses Redis; test is a pure unit test).
	ytCapCheckFn = func(_ context.Context, _ int) (bool, bool) { return true, false }

	// Data-API: returns quota error (403 from Google).
	ytDataAPISearchFn = func(_ context.Context, _, _ string, _ int) ([]engine.YouTubeVideo, error) {
		return nil, fmt.Errorf("youtube data API 403: quotaExceeded")
	}

	// Scrape: returns a sentinel video confirming the fallback path was taken.
	const wantScrapeID = "scrape-fallback-sentinel"
	ytInitialDataSearchFn = func(_ context.Context, _ string, _ int) ([]engine.YouTubeVideo, error) {
		return []engine.YouTubeVideo{{ID: wantScrapeID, Title: "Scrape Fallback Result"}}, nil
	}

	videos, err := SearchYouTube(context.Background(), "test query", "", 3)
	if err != nil {
		t.Fatalf("SearchYouTube must NOT return an error when Data-API fails (should scrape instead): %v", err)
	}
	if len(videos) == 0 {
		t.Fatal("SearchYouTube must return scrape results when Data-API fails; got empty slice")
	}
	if videos[0].ID != wantScrapeID {
		t.Errorf("SearchYouTube result came from wrong path: got ID %q, want %q (scrape sentinel)",
			videos[0].ID, wantScrapeID)
	}
}
