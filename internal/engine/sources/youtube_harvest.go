package sources

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// harvestFetchTranscriptFn is a DI seam for testing.
// Production code points at FetchYouTubeTranscript.
// Tests substitute a stub to avoid network + env pollution.
var harvestFetchTranscriptFn = FetchYouTubeTranscript

// harvestEnumerateFn is a DI seam for testing.
// Production code points at FetchYouTubeMetadata.
var harvestEnumerateFn = FetchYouTubeMetadata

// youtubeBulkInflightCount tracks in-flight transcript workers atomically.
// Used to update the inflight gauge metric on each entry/exit.
var youtubeBulkInflightCount atomic.Int64

// youtubeBulkInflightMu serialises the {Add; Set} pairs so that gauge.Set
// calls reach the registry in the same order as the counter change.
// Without this lock two goroutines in their drain-phase defers can race:
// G3 gets n=1 from Add; G4 gets n=0; G4 calls Set(0); G3 calls Set(1) →
// gauge pins at 1 with real inflight=0, triggering false "workers stuck" alerts.
var youtubeBulkInflightMu sync.Mutex

// classifyTranscriptError maps a transcript fetch error to (status, reason).
//
// Permanent (caller should skip, not retry):
//   - "skipped" / "no_subs"       — no subtitles, no usable subtitles, captions unavailable,
//     no captions, no caption tracks, all tracks require PoToken, members-only.
//   - "skipped" / "private"       — video is private.
//   - "skipped" / "unavailable"   — video is unavailable.
//
// Transient (arrived here AFTER FetchYouTubeTranscript exhausted all internal retries):
//   - "failed" / "bot_blocked"    — sign-in prompt, HTTP 429, all-proxy-bot-blocked.
//   - "failed" / "timeout"        — socket error, deadline exceeded, context cancelled.
//   - "failed" / "pipeline_fail"  — any other error.
func classifyTranscriptError(err error) (status, reason string) {
	if err == nil {
		return "ok", ""
	}
	msg := strings.ToLower(err.Error())

	// Permanent: no subtitles of any kind.
	if strings.Contains(msg, "no subtitles") ||
		strings.Contains(msg, "no usable subtitles") ||
		strings.Contains(msg, "captions unavailable") ||
		strings.Contains(msg, "no captions") ||
		strings.Contains(msg, "no caption tracks") ||
		strings.Contains(msg, "all tracks require potoken") ||
		strings.Contains(msg, "members-only") {
		return "skipped", "no_subs"
	}
	// Permanent: private video.
	if strings.Contains(msg, "private") {
		return "skipped", "private"
	}
	// Permanent: video unavailable (before "unavailable" catch-all below).
	if strings.Contains(msg, "unavailable") {
		return "skipped", "unavailable"
	}

	// Transient: bot-block or rate-limit (survived internal retries).
	if strings.Contains(msg, "sign in") ||
		strings.Contains(msg, "bot-blocked") ||
		strings.Contains(msg, "http error 429") ||
		strings.Contains(msg, "all yt-dlp proxy attempts") {
		return "failed", "bot_blocked"
	}
	// Transient: network/context timeout ("timeout", "timed out", "socket timeout", etc.).
	if strings.Contains(msg, "socket") ||
		strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "timed out") ||
		strings.Contains(msg, "context deadline") ||
		strings.Contains(msg, "context canceled") {
		return "failed", "timeout"
	}
	// Default: unclassified pipeline failure.
	return "failed", "pipeline_fail"
}

// harvestTranscripts fetches transcripts for a slice of channel/playlist entries
// with bounded concurrency (at most `concurrency` goroutines active at once).
//
// Design invariants:
//   - items is pre-allocated by index — goroutines write to disjoint slots, no mutex needed.
//   - Workers NEVER return a non-nil error to errgroup — status is written into items[i].
//     A non-nil return would abort the group and leave remaining items unprocessed.
//   - Inflight gauge is updated atomically on goroutine entry and deferred exit.
func harvestTranscripts(
	ctx context.Context,
	entries []engine.YouTubeMetadataEntry,
	langs []string,
	query string,
	concurrency int,
) []engine.HarvestItem {
	items := make([]engine.HarvestItem, len(entries))
	// Pre-fill defaults so slots are valid even if context is cancelled before a worker runs.
	for i, e := range entries {
		items[i] = engine.HarvestItem{
			VideoID: e.ID,
			Title:   e.Title,
			Status:  "failed",
			Reason:  "pipeline_fail",
		}
	}

	eg, gCtx := errgroup.WithContext(ctx)
	eg.SetLimit(concurrency)

	for i, entry := range entries {
		eg.Go(func() error {
			// --- per-item deadline: one stalled video must not block the slot forever ---
			wctx, wcancel := context.WithTimeout(gCtx, ytTranscriptTimeout)
			defer wcancel()

			// --- inflight tracking: mutex ensures Set order matches Add order ---
			// Without the lock, two deferred decrements can call Set in reverse order,
			// pinning the gauge above 0 when real inflight=0 (see youtubeBulkInflightMu).
			youtubeBulkInflightMu.Lock()
			n := youtubeBulkInflightCount.Add(1)
			engine.SetYouTubeBulkInflight(n)
			youtubeBulkInflightMu.Unlock()
			defer func() {
				youtubeBulkInflightMu.Lock()
				n := youtubeBulkInflightCount.Add(-1)
				engine.SetYouTubeBulkInflight(n)
				youtubeBulkInflightMu.Unlock()
			}()

			videoID := entry.ID

			// Fast path: transcript already in 24h cache — avoids network entirely.
			if cached, ok := engine.TranscriptCacheGet(wctx, videoID); ok {
				items[i].Status = "ok"
				items[i].Reason = "" // clear pre-fill default "pipeline_fail" (BUG-5)
				items[i].Summary = harvestSummarizeFromCache(cached)
				items[i].ChunkCount = len(cached.Chunks)
				engine.IncrYouTubeBulkItem("ok")
				return nil // ALWAYS nil
			}

			// Slow path: fetch transcript — FetchYouTubeTranscript already handles
			// internal retries (bot-block ≤3 fresh-IP attempts per the 4-tier fallback).
			transcript, err := harvestFetchTranscriptFn(wctx, videoID, langs)
			if err != nil {
				status, reason := classifyTranscriptError(err)
				items[i].Status = status
				items[i].Reason = reason
				slog.Warn("harvest: transcript fetch failed",
					slog.String("id", videoID),
					slog.String("title", entry.Title),
					slog.String("status", status),
					slog.String("reason", reason),
					slog.Any("err", err))
				engine.IncrYouTubeBulkItem(status)
				return nil // ALWAYS nil
			}

			// Process: chunk → embed → cache → summarize.
			result, pErr := engine.ProcessTranscript(wctx, videoID, transcript, query)
			if pErr != nil {
				items[i].Status = "failed"
				items[i].Reason = "pipeline_fail"
				slog.Warn("harvest: transcript pipeline failed",
					slog.String("id", videoID),
					slog.String("title", entry.Title),
					slog.Any("err", pErr))
				engine.IncrYouTubeBulkItem("failed")
				return nil // ALWAYS nil
			}

			items[i].Status = "ok"
			items[i].Reason = "" // clear pre-fill default "pipeline_fail" (BUG-5)
			items[i].Summary = result.Summary
			items[i].ChunkCount = result.ChunkCount
			engine.IncrYouTubeBulkItem("ok")
			return nil // ALWAYS nil
		})
	}

	// eg.Wait() cannot return a non-nil error because all workers return nil.
	// Ignore the return value explicitly.
	_ = eg.Wait()
	return items
}

// harvestSummarizeFromCache builds a short summary from cached transcript chunks.
// Used on the cache-hit path where ProcessTranscript is not re-invoked.
func harvestSummarizeFromCache(ct *engine.CachedTranscript) string {
	const maxChunks = 3
	const maxLen = 500
	if len(ct.Chunks) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, c := range ct.Chunks {
		if i >= maxChunks {
			break
		}
		if sb.Len() > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(c.Text)
	}
	s := sb.String()
	// Truncate on rune boundary, not byte boundary, to avoid splitting UTF-8 sequences.
	if runes := []rune(s); len(runes) > maxLen {
		s = string(runes[:maxLen]) + "..."
	}
	return s
}

// FetchChannelHarvest enumerates a YouTube channel or playlist and fetches
// transcripts for each video with bounded concurrency (≤ concurrency workers).
//
// Per-item error handling follows the class-at-the-gate rule:
//   - permanent errors (no subs, private, unavailable) → status="skipped"; never block progress.
//   - transient errors after FetchYouTubeTranscript exhausted internal retries → status="failed";
//     never block progress. Partial=true is set so callers know not all items succeeded.
//
// quota-free invariant: enumerate uses --flat-playlist (no Data API) and
// FetchYouTubeTranscript uses yt-dlp + InnerTube fallbacks (no Data API).
// youtube_channel_harvest NEVER calls searchYouTubeDataAPI.
//
// Refresh field: reserved for P1 metadata-cache bypass — currently a no-op; enumerate
// always hits yt-dlp live. When P1 ships, FetchYouTubeMetadata will accept a cache-bypass
// flag and Refresh will be wired through.
func FetchChannelHarvest(
	ctx context.Context,
	target string,
	limit int,
	concurrency int,
	langs []string,
	query string,
) (engine.ChannelHarvestOutput, error) {
	engine.IncrYouTubeBulkRun()
	start := time.Now()

	// Defence-in-depth clamp: the tool handler already validates, but the
	// exported function must be safe for direct callers too.
	// concurrency=0 or negative → default 4; >8 → cap 8 (errgroup.SetLimit(0)
	// is an unbuffered chan deadlock; SetLimit(-1) is unbounded OOM).
	// limit ≤0 → default 50; >200 → cap 200.
	if concurrency <= 0 {
		concurrency = 4
	}
	if concurrency > 8 {
		concurrency = 8
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	out := engine.ChannelHarvestOutput{Target: target}

	// Enumerate channel/playlist entries (quota-free via --flat-playlist).
	meta, err := harvestEnumerateFn(ctx, target, limit)
	if err != nil {
		engine.IncrYouTubeBulkItem("enumerate_fail")
		engine.ObserveYouTubeBulkDuration(time.Since(start).Seconds())
		return out, fmt.Errorf("harvest enumerate %q: %w", target, err)
	}
	out.Kind = meta.Kind

	// Build the entry list. Single-video targets produce a one-element slice
	// so that the rest of the pipeline is uniform regardless of target kind.
	entries := meta.Entries
	if meta.Kind == "video" {
		videoURL := meta.WebpageURL
		if videoURL == "" {
			videoURL = "https://www.youtube.com/watch?v=" + meta.VideoID
		}
		entries = []engine.YouTubeMetadataEntry{{
			ID:    meta.VideoID,
			Title: meta.Title,
			URL:   videoURL,
		}}
	}

	if len(entries) == 0 {
		engine.IncrYouTubeBulkItem("discovered_zero")
		engine.ObserveYouTubeBulkDuration(time.Since(start).Seconds())
		return out, fmt.Errorf("harvest: no entries found for %q (discovered 0)", target)
	}
	out.Discovered = len(entries)

	// Bounded fan-out: at most `concurrency` transcript workers run in parallel.
	items := harvestTranscripts(ctx, entries, langs, query, concurrency)
	out.Items = items

	// Aggregate per-status counts.
	for _, item := range items {
		switch item.Status {
		case "ok":
			out.OK++
		case "skipped":
			out.Skipped++
		default:
			out.Failed++
		}
	}
	out.Partial = out.Failed > 0 || out.Skipped > 0

	if out.Partial {
		engine.IncrYouTubeBulkPartial()
	}

	// Optional corpus synthesis: build an LLM answer across all OK transcripts.
	// LLM failure degrades gracefully — harvest items are returned regardless.
	if query != "" && out.OK > 0 {
		out.Synthesis = harvestSynthesizeCorpus(ctx, query, items)
	}

	engine.ObserveYouTubeBulkDuration(time.Since(start).Seconds())
	return out, nil
}

// harvestSynthesizeCorpus builds a corpus-level LLM answer from OK harvest items.
// Degrades gracefully on LLM failure: logs a warning and returns "".
func harvestSynthesizeCorpus(ctx context.Context, query string, items []engine.HarvestItem) string {
	var results []engine.SearxngResult
	contents := make(map[string]string)

	for _, item := range items {
		if item.Status != "ok" || item.Summary == "" {
			continue
		}
		videoURL := "https://www.youtube.com/watch?v=" + item.VideoID
		results = append(results, engine.SearxngResult{
			Title:   item.Title,
			URL:     videoURL,
			Content: item.Summary,
		})
		contents[videoURL] = item.Summary
	}

	if len(results) == 0 {
		return ""
	}

	maxTokens, charsPerToken := engine.TokenBudget()
	llmOut, err := engine.SummarizeWithInstruction(
		ctx, query, engine.YouTubeSearchInstruction,
		maxTokens, charsPerToken, results, contents,
	)
	if err != nil {
		slog.Warn("harvest: corpus synthesis LLM failed, degrading to raw summaries",
			slog.String("query", query),
			slog.Any("err", err))
		return ""
	}
	return llmOut.Answer
}
