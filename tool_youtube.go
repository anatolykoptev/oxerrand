package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	ytDefaultVideoLimit = 3 // default video count when not specified
	ytMaxVideoLimit     = 5 // maximum video count allowed

	ytMetaDefaultLimit = 50  // default playlist/channel entry count
	ytMetaMaxLimit     = 200 // maximum playlist/channel entry count

	ytHarvestDefaultLimit       = 50
	ytHarvestMaxLimit           = 200
	ytHarvestDefaultConcurrency = 4
	ytHarvestMaxConcurrency     = 8
	ytHarvestMinConcurrency     = 1

	// ytFastActionTimeout bounds the search/transcript/metadata actions to a
	// fail-fast ceiling. The outer MCP transport timeout for the consolidated
	// "youtube" tool is 600s (main.go toolTimeouts["youtube"]), sized for the
	// harvest action's whole-channel walk — without this inner timeout the 3
	// fast actions would regress from the pre-consolidation 90s fail-fast to
	// waiting up to 600s on a hang.
	ytFastActionTimeout = 90 * time.Second
)

// registerYouTube registers the consolidated "youtube" MCP tool, replacing
// the former youtube_search/youtube_transcript/youtube_metadata/
// youtube_channel_harvest tools. Dispatch is by input.Action; each branch
// transplants the exact body of the corresponding former tool handler.
func registerYouTube(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "youtube",
		Description: "YouTube toolkit, dispatched via `action`: " +
			"search: search YouTube videos and return an LLM-summarized answer based on video titles, channels, and descriptions (was youtube_search). Best for finding tutorials, talks, reviews, and news videos on any topic. Set YOUTUBE_TRANSCRIPTS_ENABLED=true to also fetch and include video transcripts. " +
			"transcript: retrieve or search through a YouTube video transcript (was youtube_transcript). Use after action=search to get detailed content from a specific video. With query: returns most relevant transcript sections via semantic search. With offset+limit: returns transcript chunks with pagination. Without either: fetches and returns transcript summary. " +
			"metadata: fetch structured YouTube metadata without Data API quota (was youtube_metadata). video_id/URL -> single-video metadata (title, channel, views, likes, duration, tags, upload date). Channel/playlist URL -> flat list of videos (id, title, url) for bulk research. Pairs with action=transcript to walk a channel. " +
			"harvest: harvest an entire YouTube channel or playlist (was youtube_channel_harvest): enumerate all videos (quota-free via yt-dlp --flat-playlist) then fetch transcripts for each with bounded concurrency. Returns per-video status (ok/skipped/failed) and summaries. Pairs action=metadata enumeration with action=transcript. Optional query enables corpus-level synthesis: the LLM synthesises an answer across all successfully transcribed videos.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, youtubeHandler)
}

// youtubeHandler dispatches the consolidated "youtube" tool call to the
// action-specific implementation, wrapping the result in YouTubeOutput.
func youtubeHandler(ctx context.Context, _ *mcp.CallToolRequest, input engine.YouTubeInput) (*mcp.CallToolResult, engine.YouTubeOutput, error) {
	switch input.Action {
	case "search":
		if input.Search == nil {
			return nil, engine.YouTubeOutput{}, errors.New(`action="search" requires the "search" field`)
		}
		fctx, cancel := context.WithTimeout(ctx, ytFastActionTimeout)
		defer cancel()
		out, err := youtubeSearch(fctx, *input.Search)
		if err != nil {
			return nil, engine.YouTubeOutput{}, err
		}
		return nil, engine.YouTubeOutput{Action: "search", Search: &out}, nil
	case "transcript":
		if input.Transcript == nil {
			return nil, engine.YouTubeOutput{}, errors.New(`action="transcript" requires the "transcript" field`)
		}
		fctx, cancel := context.WithTimeout(ctx, ytFastActionTimeout)
		defer cancel()
		out, err := youtubeTranscript(fctx, *input.Transcript)
		if err != nil {
			return nil, engine.YouTubeOutput{}, err
		}
		return nil, engine.YouTubeOutput{Action: "transcript", Transcript: &out}, nil
	case "metadata":
		if input.Metadata == nil {
			return nil, engine.YouTubeOutput{}, errors.New(`action="metadata" requires the "metadata" field`)
		}
		fctx, cancel := context.WithTimeout(ctx, ytFastActionTimeout)
		defer cancel()
		out, err := youtubeMetadata(fctx, *input.Metadata)
		if err != nil {
			return nil, engine.YouTubeOutput{}, err
		}
		return nil, engine.YouTubeOutput{Action: "metadata", Metadata: &out}, nil
	case "harvest":
		if input.Harvest == nil {
			return nil, engine.YouTubeOutput{}, errors.New(`action="harvest" requires the "harvest" field`)
		}
		// No inner timeout: harvest legitimately needs the full outer
		// ceiling (main.go toolTimeouts["youtube"] = 600s) to walk a whole
		// channel with bounded per-video transcript fetches.
		out, err := youtubeHarvest(ctx, *input.Harvest)
		if err != nil {
			return nil, engine.YouTubeOutput{}, err
		}
		return nil, engine.YouTubeOutput{Action: "harvest", Harvest: &out}, nil
	default:
		return nil, engine.YouTubeOutput{}, fmt.Errorf("unknown action %q: must be one of search, transcript, metadata, harvest", input.Action)
	}
}

// youtubeSearch is the transplanted body of the former registerYouTubeSearch
// handler closure, reading from a YouTubeSearchInput value instead of the
// MCP-level input struct.
func youtubeSearch(ctx context.Context, input engine.YouTubeSearchInput) (engine.YouTubeSearchOutput, error) {
	if input.Query == "" {
		return engine.YouTubeSearchOutput{}, errors.New("query is required")
	}

	limit := input.Limit
	if limit <= 0 {
		limit = ytDefaultVideoLimit
	}
	if limit > ytMaxVideoLimit {
		limit = ytMaxVideoLimit
	}

	cacheKey := engine.CacheKey("youtube_search", input.Query, input.Language, strconv.Itoa(limit))
	if cached, ok := engine.CacheGet(ctx, cacheKey); ok {
		return engine.YouTubeSearchOutput{
			Query:   input.Query,
			Summary: cached.Answer,
		}, nil
	}

	// Determine transcript language preference
	langs := []string{"en"}
	if input.Language != "" && input.Language != langAll {
		langs = []string{input.Language, "en"}
	}

	// 1. Search YouTube via SearXNG
	videos, err := sources.SearchYouTube(ctx, input.Query, input.Language, limit+2)
	if err != nil {
		return engine.YouTubeSearchOutput{}, fmt.Errorf("youtube search failed: %w", err)
	}
	if len(videos) == 0 {
		return engine.YouTubeSearchOutput{Query: input.Query, Summary: "No videos found for this query."}, nil
	}

	// 2. Fetch transcripts in parallel for top N videos (only when enabled)
	if sources.YouTubeTranscriptsEnabled() {
		// Fetch transcripts for all returned videos, not just limit count
		transcriptLimit := len(videos)
		if transcriptLimit > 3 {
			transcriptLimit = 3 // cap to avoid timeout on many videos
		}
		videos = sources.FetchTranscriptsParallel(ctx, videos, langs, transcriptLimit)
	}

	// 3. Summarize with LLM
	out, err := sources.SummarizeYouTubeResults(ctx, input.Query, videos)
	if err != nil {
		return engine.YouTubeSearchOutput{}, fmt.Errorf("youtube summarization failed: %w", err)
	}

	engine.CacheSet(ctx, cacheKey, engine.SmartSearchOutput{
		Query:  input.Query,
		Answer: out.Summary,
	})

	return out, nil
}

// youtubeTranscript is the transplanted body of the former
// registerYouTubeTranscript handler closure.
func youtubeTranscript(ctx context.Context, input engine.TranscriptInput) (engine.TranscriptOutput, error) {
	if input.VideoID == "" {
		return engine.TranscriptOutput{}, fmt.Errorf("video_id is required")
	}

	// Check cache first
	cached, ok := engine.TranscriptCacheGet(ctx, input.VideoID)
	if !ok {
		return fetchAndProcessTranscript(ctx, input)
	}
	engine.IncrTranscriptPipelineCacheHit()

	// Cached — handle query or pagination mode
	if input.Query != "" {
		return searchCachedTranscript(ctx, input, cached), nil
	}
	return pageCachedTranscript(input, cached), nil
}

// fetchAndProcessTranscript is the not-cached path: fetch the transcript and
// run the processing pipeline.
func fetchAndProcessTranscript(ctx context.Context, input engine.TranscriptInput) (engine.TranscriptOutput, error) {
	langs := []string{"en"}
	if input.Language != "" {
		langs = []string{input.Language}
	}
	transcript, err := sources.FetchYouTubeTranscript(ctx, input.VideoID, langs)
	if err != nil {
		return engine.TranscriptOutput{}, fmt.Errorf("transcript fetch failed: %w", err)
	}
	result, err := engine.ProcessTranscript(ctx, input.VideoID, transcript, input.Query)
	if err != nil {
		return engine.TranscriptOutput{}, fmt.Errorf("transcript processing failed: %w", err)
	}
	out := engine.TranscriptOutput{
		VideoID:    input.VideoID,
		Summary:    result.Summary,
		ChunkCount: result.ChunkCount,
	}
	if len(result.Relevant) > 0 {
		out.Chunks = toOutputChunks(result.Relevant)
	}
	return out, nil
}

// searchCachedTranscript is the semantic search mode over a cached transcript;
// without an embedder (or a hit) it falls back to the first N chunks.
func searchCachedTranscript(ctx context.Context, input engine.TranscriptInput, cached *engine.CachedTranscript) engine.TranscriptOutput {
	topN := input.Limit
	if topN <= 0 {
		topN = 5
	}
	var relevant []engine.TranscriptChunk
	if engine.EmbedderAvailable() {
		vecs, err := engine.EmbedBatch(ctx, []string{input.Query})
		if err == nil && len(vecs) > 0 {
			relevant = engine.TranscriptSearchChunks(cached, vecs[0], topN)
		}
	}
	if len(relevant) == 0 {
		// Fallback: first N chunks
		n := topN
		if n > len(cached.Chunks) {
			n = len(cached.Chunks)
		}
		relevant = cached.Chunks[:n]
	}
	return engine.TranscriptOutput{
		VideoID:    input.VideoID,
		Chunks:     toOutputChunks(relevant),
		ChunkCount: len(cached.Chunks),
	}
}

// pageCachedTranscript is the pagination mode over a cached transcript.
func pageCachedTranscript(input engine.TranscriptInput, cached *engine.CachedTranscript) engine.TranscriptOutput {
	offset := input.Offset
	limit := input.Limit
	if limit <= 0 {
		limit = 10
	}
	if offset >= len(cached.Chunks) {
		return engine.TranscriptOutput{
			VideoID:    input.VideoID,
			ChunkCount: len(cached.Chunks),
		}
	}
	end := offset + limit
	if end > len(cached.Chunks) {
		end = len(cached.Chunks)
	}
	return engine.TranscriptOutput{
		VideoID:    input.VideoID,
		Chunks:     toOutputChunks(cached.Chunks[offset:end]),
		ChunkCount: len(cached.Chunks),
		HasMore:    end < len(cached.Chunks),
	}
}

// toOutputChunks converts internal TranscriptChunks (with embeddings) to the
// output-safe TranscriptOutputChunk shape.
func toOutputChunks(chunks []engine.TranscriptChunk) []engine.TranscriptOutputChunk {
	out := make([]engine.TranscriptOutputChunk, len(chunks))
	for i, c := range chunks {
		out[i] = engine.TranscriptOutputChunk{
			Index: c.Index,
			Text:  c.Text,
		}
	}
	return out
}

// youtubeMetadata is the transplanted body of the former
// registerYouTubeMetadata handler closure.
func youtubeMetadata(ctx context.Context, input engine.YouTubeMetadataInput) (engine.YouTubeMetadataOutput, error) {
	if input.Target == "" {
		return engine.YouTubeMetadataOutput{}, errors.New("target is required")
	}

	limit := input.Limit
	if limit <= 0 {
		limit = ytMetaDefaultLimit
	}
	if limit > ytMetaMaxLimit {
		limit = ytMetaMaxLimit
	}

	out, err := sources.FetchYouTubeMetadata(ctx, input.Target, limit)
	if err != nil {
		return engine.YouTubeMetadataOutput{}, fmt.Errorf("youtube_metadata: %w", err)
	}
	return out, nil
}

// youtubeHarvest is the transplanted body of the former
// registerYouTubeChannelHarvest handler closure.
func youtubeHarvest(ctx context.Context, input engine.ChannelHarvestInput) (engine.ChannelHarvestOutput, error) {
	if input.Target == "" {
		return engine.ChannelHarvestOutput{}, errors.New("target is required")
	}

	// Clamp limit.
	limit := input.Limit
	if limit <= 0 {
		limit = ytHarvestDefaultLimit
	}
	if limit > ytHarvestMaxLimit {
		limit = ytHarvestMaxLimit
	}

	// Clamp concurrency.
	concurrency := input.Concurrency
	if concurrency <= 0 {
		concurrency = ytHarvestDefaultConcurrency
	}
	if concurrency < ytHarvestMinConcurrency {
		concurrency = ytHarvestMinConcurrency
	}
	if concurrency > ytHarvestMaxConcurrency {
		concurrency = ytHarvestMaxConcurrency
	}

	// Build language preference list.
	langs := []string{"en"}
	if input.Language != "" {
		langs = []string{input.Language, "en"}
	}

	out, err := sources.FetchChannelHarvest(ctx, input.Target, limit, concurrency, langs, input.Query)
	if err != nil {
		return engine.ChannelHarvestOutput{}, err
	}
	return out, nil
}
