package sources

import (
	"testing"
	"time"
)

// Tests for YouTube Data API video construction — specifically the canonical UploadedAt seam.
// buildVideosFromDataItems is extracted from doYouTubeDataSearch (anti-corruption adapter).

func TestBuildVideosFromDataItems_ParsesPublishedAt(t *testing.T) {
	// ISO-8601/RFC3339 publishedAt → correct canonical UploadedAt.
	items := []ytDataItem{
		{
			ID: ytDataItemID{VideoID: "abc123"},
			Snippet: ytDataItemSnippet{
				Title:        "Test Video",
				Description:  "some description",
				ChannelTitle: "Test Channel",
				PublishedAt:  "2026-03-15T10:30:00Z",
			},
		},
	}
	videos := buildVideosFromDataItems(items)
	if len(videos) != 1 {
		t.Fatalf("want 1 video, got %d", len(videos))
	}
	want := time.Date(2026, 3, 15, 10, 30, 0, 0, time.UTC)
	if !videos[0].UploadedAt.Equal(want) {
		t.Fatalf("UploadedAt want %v got %v", want, videos[0].UploadedAt)
	}
}

func TestBuildVideosFromDataItems_EmptyPublishedAt_YieldsZero(t *testing.T) {
	// Empty publishedAt → zero time (graceful; no date → composite≡cosine).
	items := []ytDataItem{
		{
			ID: ytDataItemID{VideoID: "xyz"},
			Snippet: ytDataItemSnippet{
				Title:       "No Date Video",
				PublishedAt: "",
			},
		},
	}
	videos := buildVideosFromDataItems(items)
	if len(videos) != 1 {
		t.Fatalf("want 1 video, got %d", len(videos))
	}
	if !videos[0].UploadedAt.IsZero() {
		t.Fatalf("empty publishedAt must yield zero time, got %v", videos[0].UploadedAt)
	}
}

func TestBuildVideosFromDataItems_InvalidPublishedAt_YieldsZero(t *testing.T) {
	// Malformed publishedAt → zero time (graceful; parse error is not fatal).
	items := []ytDataItem{
		{
			ID: ytDataItemID{VideoID: "xyz"},
			Snippet: ytDataItemSnippet{
				Title:       "Bad Date Video",
				PublishedAt: "not-a-date",
			},
		},
	}
	videos := buildVideosFromDataItems(items)
	if len(videos) != 1 {
		t.Fatalf("want 1 video, got %d", len(videos))
	}
	if !videos[0].UploadedAt.IsZero() {
		t.Fatalf("invalid publishedAt must yield zero time, got %v", videos[0].UploadedAt)
	}
}

func TestBuildVideosFromDataItems_SkipsEmptyVideoID(t *testing.T) {
	// Items with empty VideoID must be skipped (pre-existing guard preserved).
	items := []ytDataItem{
		{
			ID:      ytDataItemID{VideoID: ""},
			Snippet: ytDataItemSnippet{Title: "Empty ID"},
		},
		{
			ID:      ytDataItemID{VideoID: "valid"},
			Snippet: ytDataItemSnippet{Title: "Valid Video"},
		},
	}
	videos := buildVideosFromDataItems(items)
	if len(videos) != 1 || videos[0].ID != "valid" {
		t.Fatalf("empty video ID must be skipped; got %v", videos)
	}
}
