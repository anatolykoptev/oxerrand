package sources

import (
	"encoding/json"
	"testing"
)

// TestBothConstructors_SetViews verifies that both video construction paths
// correctly populate the Views field:
//   - Scrape path (buildVideoFromRenderer via parseVideoRendererNode):
//     Views populated from viewCountText.simpleText via parseViewCount.
//   - Data-API path (buildVideosFromDataItems):
//     Views=0 — search.list has no statistics; enrichment via fetchVideoStatistics
//     (videos.list?part=statistics) is dormant until YOUTUBE_API_KEY is set.
//
// This is the integration anti-regression: the authority signal must reach
// YouTubeVideo.Views on the production path (scrape) and be gracefully zero
// on the dormant Data-API path.

func TestBothConstructors_SetViews_ScrapePath(t *testing.T) {
	// Scrape path: viewCountText.simpleText → parseViewCount → YouTubeVideo.Views.
	raw := json.RawMessage(`{
		"videoId": "abc123",
		"title": {"runs": [{"text": "Test Video"}]},
		"ownerText": {"runs": [{"text": "Test Channel"}]},
		"viewCountText": {"simpleText": "1,234 views"},
		"publishedTimeText": {"simpleText": "2 years ago"}
	}`)
	obj := map[string]json.RawMessage{
		"videoRenderer": raw,
	}
	video, ok := parseVideoRendererNode(obj)
	if !ok {
		t.Fatal("parseVideoRendererNode must succeed for well-formed input")
	}
	const want int64 = 1234
	if video.Views != want {
		t.Fatalf("scrape path must set Views from viewCountText: want %d, got %d", want, video.Views)
	}
}

func TestBothConstructors_SetViews_DataAPIPath_ZeroWithoutEnrichment(t *testing.T) {
	// Data-API path: Views=0 without statistics enrichment.
	// The youtube Data API search.list endpoint does not return view counts;
	// a separate videos.list?part=statistics call (fetchVideoStatistics) is
	// needed but dormant when YOUTUBE_API_KEY is empty (prod default).
	items := []ytDataItem{
		{
			ID: ytDataItemID{VideoID: "xyz789"},
			Snippet: ytDataItemSnippet{
				Title:        "Test Video",
				ChannelTitle: "Test Channel",
				PublishedAt:  "2026-03-15T10:30:00Z",
			},
		},
	}
	videos := buildVideosFromDataItems(items)
	if len(videos) != 1 {
		t.Fatalf("want 1 video, got %d", len(videos))
	}
	// Views=0 is correct and documented: enrichment is dormant without key.
	if videos[0].Views != 0 {
		t.Fatalf("Data-API path without statistics enrichment must have Views=0, got %d", videos[0].Views)
	}
}
