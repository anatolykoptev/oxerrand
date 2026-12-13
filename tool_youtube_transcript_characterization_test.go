package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func seedTranscript(t *testing.T, id string, n int) {
	t.Helper()
	initTestEngine(t)
	ct := &engine.CachedTranscript{VideoID: id, CachedAt: time.Now()}
	for i := 0; i < n; i++ {
		ct.Chunks = append(ct.Chunks, engine.TranscriptChunk{Index: i, Text: fmt.Sprintf("chunk %d", i), Embedding: []float32{1, 0}})
	}
	engine.TranscriptCacheSet(context.Background(), id, ct)
}

func chunkTexts(o engine.TranscriptOutput) []string {
	var out []string
	for _, c := range o.Chunks {
		out = append(out, c.Text)
	}
	return out
}

func TestYoutubeTranscriptCharacterization(t *testing.T) {
	ctx := context.Background()

	t.Run("video_id is required", func(t *testing.T) {
		_, err := youtubeTranscript(ctx, engine.TranscriptInput{})
		if err == nil || err.Error() != "video_id is required" {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("cached query without an embedder falls back to the first chunks", func(t *testing.T) {
		seedTranscript(t, "yt-char-query", 8)
		out, err := youtubeTranscript(ctx, engine.TranscriptInput{VideoID: "yt-char-query", Query: "anything"})
		if err != nil || out.ChunkCount != 8 || len(out.Chunks) != 5 || out.Chunks[0].Text != "chunk 0" || out.HasMore {
			t.Fatalf("out=%+v err=%v", out, err)
		}
		out, _ = youtubeTranscript(ctx, engine.TranscriptInput{VideoID: "yt-char-query", Query: "anything", Limit: 2})
		if got := chunkTexts(out); len(got) != 2 || got[1] != "chunk 1" {
			t.Fatalf("limit 2 -> %v", got)
		}
		out, _ = youtubeTranscript(ctx, engine.TranscriptInput{VideoID: "yt-char-query", Query: "anything", Limit: 50})
		if len(out.Chunks) != 8 {
			t.Fatalf("limit above chunk count -> %d chunks", len(out.Chunks))
		}
	})
	t.Run("pagination defaults, offsets and has_more", func(t *testing.T) {
		seedTranscript(t, "yt-char-page", 25)
		out, err := youtubeTranscript(ctx, engine.TranscriptInput{VideoID: "yt-char-page"})
		if err != nil || len(out.Chunks) != 10 || out.Chunks[0].Text != "chunk 0" || !out.HasMore || out.ChunkCount != 25 {
			t.Fatalf("page 1: %+v err=%v", out, err)
		}
		out, _ = youtubeTranscript(ctx, engine.TranscriptInput{VideoID: "yt-char-page", Offset: 20, Limit: 10})
		if len(out.Chunks) != 5 || out.Chunks[0].Text != "chunk 20" || out.HasMore {
			t.Fatalf("last page: %+v", out)
		}
		out, _ = youtubeTranscript(ctx, engine.TranscriptInput{VideoID: "yt-char-page", Offset: 25})
		if len(out.Chunks) != 0 || out.HasMore || out.ChunkCount != 25 || out.VideoID != "yt-char-page" {
			t.Fatalf("offset at end: %+v", out)
		}
		out, _ = youtubeTranscript(ctx, engine.TranscriptInput{VideoID: "yt-char-page", Offset: 20, Limit: 5})
		if len(out.Chunks) != 5 || out.HasMore {
			t.Fatalf("exact end must not report has_more: %+v", out)
		}
	})
	t.Run("output chunks carry index and text only", func(t *testing.T) {
		seedTranscript(t, "yt-char-shape", 2)
		out, _ := youtubeTranscript(ctx, engine.TranscriptInput{VideoID: "yt-char-shape"})
		if len(out.Chunks) != 2 || out.Chunks[1].Index != 1 || out.Chunks[1].Text != "chunk 1" {
			t.Fatalf("out=%+v", out)
		}
	})
}
