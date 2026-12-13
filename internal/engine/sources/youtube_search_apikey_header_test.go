package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDoYouTubeDataSearch_KeyViaHeaderNotQuery guards the same vulnerability
// class as T12 (fetchVideoDetails): a transport *url.Error containing the
// full request URL, logged anywhere at Warn or above, would leak the Data
// API key when it travels as a ?key= query param. Both doYouTubeDataSearch's
// search.list call AND fetchStatisticsBatch's enrichment videos.list call
// must send it via the X-Goog-Api-Key header instead.
//
// The fake server returns exactly 1 search item so the statistics-enrichment
// leg (fetchVideoStatistics -> fetchStatisticsBatch) actually fires and its
// own request is exercised, not skipped.
//
// RED mutations: put the key back into the query string in either
// doYouTubeDataSearch (search.list) or fetchStatisticsBatch (videos.list).
func TestDoYouTubeDataSearch_KeyViaHeaderNotQuery(t *testing.T) {
	var sawSearch, sawStatistics bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertKeyViaHeaderNotQuery(t, r)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/search"):
			sawSearch = true
			_, _ = w.Write([]byte(`{"items":[{"id":{"videoId":"abc12345678"},"snippet":{"title":"t","channelTitle":"c","description":"d","publishedAt":"2026-01-01T00:00:00Z"}}]}`))
		case strings.Contains(r.URL.Path, "/videos"):
			sawStatistics = true
			_, _ = w.Write([]byte(`{"items":[{"id":"abc12345678","statistics":{"viewCount":"42"}}]}`))
		default:
			t.Fatalf("unexpected request path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	origBase := ytDataAPIBase
	ytDataAPIBase = server.URL
	defer func() { ytDataAPIBase = origBase }()

	videos, err := doYouTubeDataSearch(context.Background(), "test query", "", 5, "test-search-key", "primary")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(videos) != 1 {
		t.Fatalf("want 1 video from the fake search response, got %d", len(videos))
	}
	if !sawSearch {
		t.Fatal("test setup broken: the /search endpoint was never hit")
	}
	if !sawStatistics {
		t.Fatal("test setup broken: the /videos (statistics enrichment) endpoint was never hit — " +
			"this test would not exercise fetchStatisticsBatch's own key placement without it")
	}
	if videos[0].Views != 42 {
		t.Errorf("Views: got %d, want 42 (statistics enrichment must still work via the header)", videos[0].Views)
	}
}

func assertKeyViaHeaderNotQuery(t *testing.T, r *http.Request) {
	t.Helper()
	if r.URL.Query().Get("key") != "" {
		t.Errorf("Data API key must not be sent as a query param on %s, got %q", r.URL.Path, r.URL.RawQuery)
	}
	if got := r.Header.Get("X-Goog-Api-Key"); got != "test-search-key" {
		t.Errorf("X-Goog-Api-Key header on %s: got %q, want %q", r.URL.Path, got, "test-search-key")
	}
}
