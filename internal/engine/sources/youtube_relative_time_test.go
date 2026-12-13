package sources

import (
	"encoding/json"
	"testing"
	"time"
)

// Tests for parseRelativeYouTubeTime (to be added to youtube_search.go).
//
// Integration-review finding: buildVideoFromRenderer never called
// parseRelativeYouTubeTime, so UploadedAt was always zero on the scrape path
// (no API key in prod → scrape-only → P0 recency feature was inert).
//
// RED guarantee: with parseRelativeYouTubeTime undefined the file won't compile.
// After implementation: each case must land within tolerance of expected age,
// and the integration test must confirm buildVideoFromRenderer sets UploadedAt.

func TestParseRelativeYouTubeTime(t *testing.T) {
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		input     string
		wantZero  bool
		wantAge   time.Duration // expected age from now (approximate)
		tolerance time.Duration
	}{
		// Standard relative formats.
		{"2 years ago", false, 2 * 365 * 24 * time.Hour, 48 * time.Hour},
		{"3 months ago", false, 3 * 30 * 24 * time.Hour, 48 * time.Hour},
		{"1 week ago", false, 7 * 24 * time.Hour, 2 * time.Hour},
		{"1 day ago", false, 24 * time.Hour, 2 * time.Hour},
		{"5 hours ago", false, 5 * time.Hour, 30 * time.Minute},
		{"1 minute ago", false, time.Minute, 10 * time.Second},
		// Plural unit.
		{"10 minutes ago", false, 10 * time.Minute, 30 * time.Second},
		// "Streamed …" prefix must be stripped and the tail parsed.
		{"Streamed 2 years ago", false, 2 * 365 * 24 * time.Hour, 48 * time.Hour},
		// Unrecognised / empty → zero (graceful; recency boost stays neutral).
		{"", true, 0, 0},
		{"garbage", true, 0, 0},
		// "1 second ago" edge case.
		{"1 second ago", false, time.Second, 5 * time.Second},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.input, func(t *testing.T) {
			got := parseRelativeYouTubeTime(tc.input, now)
			if tc.wantZero {
				if !got.IsZero() {
					t.Errorf("parseRelativeYouTubeTime(%q): want zero time, got %v", tc.input, got)
				}
				return
			}
			if got.IsZero() {
				t.Fatalf("parseRelativeYouTubeTime(%q): want non-zero time, got zero", tc.input)
			}
			expected := now.Add(-tc.wantAge)
			diff := got.Sub(expected)
			if diff < 0 {
				diff = -diff
			}
			if diff > tc.tolerance {
				t.Errorf("parseRelativeYouTubeTime(%q): want ~%v ago, got %v (diff=%v, tolerance=%v)",
					tc.input, tc.wantAge, got, diff, tc.tolerance)
			}
		})
	}
}

// TestBuildVideoFromRenderer_ScrapePathSetsUploadedAt is the integration test
// that directly guards the integration-review finding:
// buildVideoFromRenderer (scrape path) must set UploadedAt when publishedTimeText
// is present in the videoRenderer payload.
//
// RED: before fix UploadedAt is always zero from buildVideoFromRenderer.
// GREEN: after fix UploadedAt is populated from publishedTimeText.simpleText.
func TestBuildVideoFromRenderer_ScrapePathSetsUploadedAt(t *testing.T) {
	raw := map[string]json.RawMessage{
		"videoRenderer": json.RawMessage(`{
			"videoId":  "dQw4w9WgXcQ",
			"title":    {"runs": [{"text": "Test Video"}]},
			"ownerText": {"runs": [{"text": "Test Channel"}]},
			"publishedTimeText": {"simpleText": "2 years ago"}
		}`),
	}
	video, ok := parseVideoRendererNode(raw)
	if !ok {
		t.Fatal("parseVideoRendererNode: unexpected false for valid input")
	}
	if video.UploadedAt.IsZero() {
		t.Fatal("scrape path: UploadedAt must be set from publishedTimeText.simpleText, got zero — P0 recency is inert in prod without this fix")
	}
	// Age must be approximately 2 years.
	age := time.Since(video.UploadedAt)
	wantAge := 2 * 365 * 24 * time.Hour
	diff := age - wantAge
	if diff < 0 {
		diff = -diff
	}
	if diff > 48*time.Hour {
		t.Errorf("UploadedAt age want ~2y, got %v (diff=%v)", age, diff)
	}
}

// TestBothConstructors_SetUploadedAt confirms that BOTH constructors now set UploadedAt:
//   - buildVideosFromDataItems (Data-API path)  — RFC3339 publishedAt
//   - buildVideoFromRenderer (scrape path)      — relative publishedTimeText
//
// This is the composite integration gate for the P0 fix.
func TestBothConstructors_SetUploadedAt(t *testing.T) {
	t.Run("DataAPI_buildVideosFromDataItems", func(t *testing.T) {
		items := []ytDataItem{{
			ID:      ytDataItemID{VideoID: "data_api_video"},
			Snippet: ytDataItemSnippet{PublishedAt: "2024-01-15T10:30:00Z"},
		}}
		videos := buildVideosFromDataItems(items)
		if len(videos) != 1 {
			t.Fatalf("want 1 video, got %d", len(videos))
		}
		if videos[0].UploadedAt.IsZero() {
			t.Fatal("Data-API path: UploadedAt must be set from RFC3339 publishedAt")
		}
	})

	t.Run("Scrape_buildVideoFromRenderer", func(t *testing.T) {
		raw := map[string]json.RawMessage{
			"videoRenderer": json.RawMessage(`{
				"videoId": "scrape_video",
				"title": {"runs": [{"text": "Scrape Video"}]},
				"ownerText": {"runs": [{"text": "Channel"}]},
				"publishedTimeText": {"simpleText": "3 months ago"}
			}`),
		}
		video, ok := parseVideoRendererNode(raw)
		if !ok {
			t.Fatal("parseVideoRendererNode: unexpected false")
		}
		if video.UploadedAt.IsZero() {
			t.Fatal("Scrape path: UploadedAt must be set from publishedTimeText.simpleText")
		}
	})
}

// TestBuildVideoFromRenderer_NoPublishedTimeText_UploadedAtZero verifies that
// absence of publishedTimeText yields zero UploadedAt (graceful degradation).
func TestBuildVideoFromRenderer_NoPublishedTimeText_UploadedAtZero(t *testing.T) {
	raw := map[string]json.RawMessage{
		"videoRenderer": json.RawMessage(`{
			"videoId": "no_date_video",
			"title": {"runs": [{"text": "No Date"}]},
			"ownerText": {"runs": [{"text": "Channel"}]}
		}`),
	}
	video, ok := parseVideoRendererNode(raw)
	if !ok {
		t.Fatal("parseVideoRendererNode: unexpected false")
	}
	if !video.UploadedAt.IsZero() {
		t.Errorf("missing publishedTimeText must yield zero UploadedAt, got %v", video.UploadedAt)
	}
}
