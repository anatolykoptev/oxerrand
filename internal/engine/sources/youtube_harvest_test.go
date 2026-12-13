package sources

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// --- Fitness Function 1: Bounded-concurrency invariant ---
//
// Verifies that harvestTranscripts never runs more than N goroutines concurrently.
// Guards against the thundering-herd OOM risk of FetchTranscriptsParallel (unbounded).
//
// Falsification: remove eg.SetLimit(concurrency) from harvestTranscripts → maxInFlight
// exceeds N and the assertion fails.

func TestHarvestTranscripts_BoundedConcurrency(t *testing.T) {
	const (
		numEntries  = 50
		concurrency = 4
	)

	var maxInFlight atomic.Int64
	var currentInFlight atomic.Int64

	orig := harvestFetchTranscriptFn
	t.Cleanup(func() { harvestFetchTranscriptFn = orig })

	harvestFetchTranscriptFn = func(_ context.Context, videoID string, _ []string) (string, error) {
		n := currentInFlight.Add(1)
		defer currentInFlight.Add(-1)

		// Track peak.
		for {
			old := maxInFlight.Load()
			if n <= old {
				break
			}
			if maxInFlight.CompareAndSwap(old, n) {
				break
			}
		}

		// Artificial delay so goroutines overlap in time.
		time.Sleep(5 * time.Millisecond)

		// Return a transcript long enough to satisfy minUsefulTranscriptLen (150 chars).
		return strings.Repeat("word ", 40), nil
	}

	entries := make([]engine.YouTubeMetadataEntry, numEntries)
	for i := range entries {
		entries[i] = engine.YouTubeMetadataEntry{
			ID:    fmt.Sprintf("vid%03d", i),
			Title: fmt.Sprintf("Video %d", i),
		}
	}

	items := harvestTranscripts(context.Background(), entries, []string{"en"}, "", concurrency)

	if got := maxInFlight.Load(); got > concurrency {
		t.Errorf("FF1 FAIL: maxInFlight=%d exceeded concurrency limit=%d (thundering-herd regression)",
			got, concurrency)
	}
	if len(items) != numEntries {
		t.Errorf("expected %d items, got %d", numEntries, len(items))
	}
	t.Logf("FF1 PASS: maxInFlight=%d ≤ concurrency=%d across %d entries",
		maxInFlight.Load(), concurrency, numEntries)
}

// --- Fitness Function 2: Partial-failure never aborts ---
//
// Verifies that a mix of permanent / transient / ok items all complete, that
// counts are correct, and that no worker's error caused an early group abort.
//
// Falsification: make a worker return non-nil to errgroup (remove "ALWAYS nil" comment
// and change one `return nil` to `return err`) → errgroup cancels context; subsequent
// workers observe ctx.Done() and may leave items in their pre-filled "failed/pipeline_fail"
// state rather than the expected classification.

func TestHarvestTranscripts_PartialFailureNeverAborts(t *testing.T) {
	// Simulate: 4 permanent (no subs), 3 transient (bot-blocked after retries), 3 ok.
	stubErrors := map[string]error{
		"vid_nosubs0": errors.New("no subtitles available"),
		"vid_nosubs1": errors.New("captions unavailable"),
		"vid_nosubs2": errors.New("no caption tracks"),
		"vid_nosubs3": errors.New("members-only video"),
		"vid_bot0":    errors.New("Sign in to confirm you're not a bot"),
		"vid_bot1":    errors.New("all yt-dlp proxy attempts bot-blocked"),
		"vid_bot2":    errors.New("HTTP Error 429: Too Many Requests"),
	}
	okIDs := map[string]bool{
		"vid_ok0": true,
		"vid_ok1": true,
		"vid_ok2": true,
	}

	orig := harvestFetchTranscriptFn
	t.Cleanup(func() { harvestFetchTranscriptFn = orig })

	harvestFetchTranscriptFn = func(_ context.Context, videoID string, _ []string) (string, error) {
		if err, bad := stubErrors[videoID]; bad {
			return "", err
		}
		if okIDs[videoID] {
			// Return a transcript long enough to satisfy minUsefulTranscriptLen (150 chars).
			return strings.Repeat("transcript content ", 10), nil
		}
		return "", errors.New("unexpected video id in test stub: " + videoID)
	}

	allIDs := []string{
		"vid_nosubs0", "vid_nosubs1", "vid_nosubs2", "vid_nosubs3",
		"vid_bot0", "vid_bot1", "vid_bot2",
		"vid_ok0", "vid_ok1", "vid_ok2",
	}
	entries := make([]engine.YouTubeMetadataEntry, len(allIDs))
	for i, id := range allIDs {
		entries[i] = engine.YouTubeMetadataEntry{ID: id, Title: id}
	}

	items := harvestTranscripts(context.Background(), entries, []string{"en"}, "", 4)

	if len(items) != len(allIDs) {
		t.Fatalf("FF2: expected %d items, got %d (early abort?)", len(allIDs), len(items))
	}

	var countOK, countSkipped, countFailed int
	for _, item := range items {
		switch item.Status {
		case "ok":
			countOK++
		case "skipped":
			countSkipped++
		case "failed":
			countFailed++
		default:
			t.Errorf("FF2: unexpected status %q for video %s", item.Status, item.VideoID)
		}
	}

	// "no subs" → permanent → skipped (4 items)
	if countSkipped != 4 {
		t.Errorf("FF2: want 4 skipped (no_subs), got %d", countSkipped)
	}
	// bot-blocked → transient → failed (3 items)
	if countFailed != 3 {
		t.Errorf("FF2: want 3 failed (bot_blocked), got %d", countFailed)
	}
	// ok transcripts → ok (3 items)
	// Note: ProcessTranscript is called on the ok items; since the embedder is
	// unavailable in tests, it may return a short or empty summary but the status
	// path still records "ok" from the stub returning a non-empty transcript.
	// The exact count depends on ProcessTranscript — we assert ≥ 0 ok to be safe
	// about the pipeline, but the statuses from the stub path must sum to 10.
	total := countOK + countSkipped + countFailed
	if total != len(allIDs) {
		t.Errorf("FF2: counts don't sum to %d: ok=%d skipped=%d failed=%d",
			len(allIDs), countOK, countSkipped, countFailed)
	}

	// Verify reason classification on skipped items.
	for _, item := range items {
		if item.Status == "skipped" && item.Reason != "no_subs" {
			t.Errorf("FF2: skipped item %s has reason %q, want no_subs", item.VideoID, item.Reason)
		}
		if item.Status == "failed" && item.Reason != "bot_blocked" {
			t.Errorf("FF2: failed item %s has reason %q, want bot_blocked", item.VideoID, item.Reason)
		}
	}

	t.Logf("FF2 PASS: ok=%d skipped=%d failed=%d (no group abort)", countOK, countSkipped, countFailed)
}

// --- Fitness Function 4: inflight gauge settles to zero after harvest ---
//
// Guards the {Add; Set} mutex-ordering fix (youtubeBulkInflightMu).
// Without the mutex, two goroutines in their drain-phase defers can call
// SetYouTubeBulkInflight in reverse order, leaving the gauge pinned at 1
// with real inflight=0.
//
// Falsification: remove youtubeBulkInflightMu from the entry/exit wrapping in
// harvestTranscripts → under concurrent drain the gauge ends up non-zero even
// though all workers have finished. The artificial sleep maximises overlap so
// the race window is wide.

func TestHarvestTranscripts_InflightGaugeSettlesZero(t *testing.T) {
	const (
		numEntries  = 50
		concurrency = 8
	)

	orig := harvestFetchTranscriptFn
	t.Cleanup(func() { harvestFetchTranscriptFn = orig })

	harvestFetchTranscriptFn = func(_ context.Context, _ string, _ []string) (string, error) {
		// Sleep keeps multiple goroutines alive simultaneously, widening the
		// drain-phase overlap window so the ordering bug can surface.
		time.Sleep(5 * time.Millisecond)
		return strings.Repeat("word ", 40), nil
	}

	entries := make([]engine.YouTubeMetadataEntry, numEntries)
	for i := range entries {
		entries[i] = engine.YouTubeMetadataEntry{
			ID:    fmt.Sprintf("gauge%03d", i),
			Title: fmt.Sprintf("Gauge Video %d", i),
		}
	}

	harvestTranscripts(context.Background(), entries, []string{"en"}, "", concurrency)

	// Both the package-level counter and the exported gauge must be zero.
	if n := youtubeBulkInflightCount.Load(); n != 0 {
		t.Errorf("FF4 FAIL: inflight counter = %d after completion, want 0", n)
	}
	if g := engine.GetYouTubeBulkInflightGauge(); g != 0 {
		t.Errorf("FF4 FAIL: inflight gauge = %g after completion, want 0", g)
	}
	t.Logf("FF4 PASS: inflight counter=0 gauge=0 after %d-entry harvest", numEntries)
}

// --- Fitness Function 3: classifyTranscriptError taxonomy ---
//
// Table-driven exhaustive coverage of all branches in classifyTranscriptError.
//
// Falsification: remove a branch (e.g., delete the "no subtitles" check) →
// that row's expected status/reason no longer matches and the test fails.

func TestClassifyTranscriptError_Taxonomy(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus string
		wantReason string
	}{
		// nil → ok
		{name: "nil error", err: nil, wantStatus: "ok", wantReason: ""},

		// Permanent: no_subs
		{name: "no subtitles", err: errors.New("no subtitles available"), wantStatus: "skipped", wantReason: "no_subs"},
		{name: "no usable subtitles", err: errors.New("no usable subtitles found"), wantStatus: "skipped", wantReason: "no_subs"},
		{name: "captions unavailable", err: errors.New("captions unavailable: LOGIN_REQUIRED"), wantStatus: "skipped", wantReason: "no_subs"},
		{name: "no captions", err: errors.New("no captions in player response"), wantStatus: "skipped", wantReason: "no_subs"},
		{name: "no caption tracks", err: errors.New("no caption tracks"), wantStatus: "skipped", wantReason: "no_subs"},
		{name: "all tracks require potoken", err: errors.New("all tracks require PoToken"), wantStatus: "skipped", wantReason: "no_subs"},
		{name: "members-only", err: errors.New("members-only video"), wantStatus: "skipped", wantReason: "no_subs"},

		// Permanent: private
		{name: "private video", err: errors.New("this video is private"), wantStatus: "skipped", wantReason: "private"},

		// Permanent: unavailable
		{name: "video unavailable", err: errors.New("video unavailable"), wantStatus: "skipped", wantReason: "unavailable"},

		// Transient: bot_blocked
		{name: "sign in to confirm", err: errors.New("Sign in to confirm you're not a bot"), wantStatus: "failed", wantReason: "bot_blocked"},
		{name: "bot-blocked explicit", err: errors.New("all yt-dlp proxy attempts bot-blocked for xyz"), wantStatus: "failed", wantReason: "bot_blocked"},
		{name: "http 429", err: errors.New("HTTP Error 429: Too Many Requests"), wantStatus: "failed", wantReason: "bot_blocked"},

		// Transient: timeout
		{name: "socket timeout", err: errors.New("yt-dlp failed: socket timeout exceeded"), wantStatus: "failed", wantReason: "timeout"},
		{name: "timeout keyword", err: errors.New("operation timed out after 30s"), wantStatus: "failed", wantReason: "timeout"},
		{name: "context deadline", err: errors.New("context deadline exceeded"), wantStatus: "failed", wantReason: "timeout"},
		{name: "context canceled", err: errors.New("context canceled"), wantStatus: "failed", wantReason: "timeout"},

		// Transient: pipeline_fail (catch-all)
		{name: "json parse error", err: errors.New("failed to parse JSON response"), wantStatus: "failed", wantReason: "pipeline_fail"},
		{name: "vtt empty", err: errors.New("empty transcript after VTT parsing"), wantStatus: "failed", wantReason: "pipeline_fail"},
		{name: "unknown error", err: errors.New("something completely unexpected"), wantStatus: "failed", wantReason: "pipeline_fail"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotStatus, gotReason := classifyTranscriptError(tt.err)
			if gotStatus != tt.wantStatus || gotReason != tt.wantReason {
				t.Errorf("classifyTranscriptError(%v) = (%q, %q), want (%q, %q)",
					tt.err, gotStatus, gotReason, tt.wantStatus, tt.wantReason)
			}
		})
	}
}

// --- Fitness Function 5: ok item always has empty Reason (BUG-5 regression) ---
//
// Guards against the stale-reason bug where pre-filled defaults
// (Status:"failed", Reason:"pipeline_fail") leak into ok-status items.
//
// Two success paths in harvestTranscripts both had the bug:
//   - cache-hit fast path (≈line 146-151): Status="ok", Reason never cleared.
//   - slow-path success (≈line 183-186): Status="ok", Reason never cleared.
//
// Test path chosen: cache-hit, via engine.InitCache + engine.TranscriptCacheSet DI seam.
// Reason: ProcessTranscript's slow path requires a live embedder to yield status="ok"
// reliably; the cache-hit path bypasses ProcessTranscript entirely and is a clean
// unit test with no external dependencies.
//
// Falsification: remove `items[i].Reason = ""` from the cache-hit success block in
// harvestTranscripts → ok item retains Reason="pipeline_fail" and the assert fails.
func TestHarvestTranscripts_OkReasonClearedOnCacheHit(t *testing.T) {
	ctx := context.Background()

	// Initialize in-process L1 cache so TranscriptCacheGet/Set work.
	// The cache is a package-level singleton; unique video IDs prevent cross-test contamination.
	engine.InitCache(ctx, "", 1*time.Minute, 100, 5*time.Minute)

	const videoID = "vid_bug5_reason_cachehit"

	// Pre-seed cache — the cache-hit path reads this and sets Status="ok".
	engine.TranscriptCacheSet(ctx, videoID, &engine.CachedTranscript{
		VideoID: videoID,
		Chunks: []engine.TranscriptChunk{
			{Index: 0, Text: "hello world this is a cached transcript chunk for bug5"},
		},
	})

	// harvestFetchTranscriptFn must NOT be called on the cache-hit path.
	orig := harvestFetchTranscriptFn
	t.Cleanup(func() { harvestFetchTranscriptFn = orig })
	harvestFetchTranscriptFn = func(_ context.Context, id string, _ []string) (string, error) {
		t.Errorf("FF5: harvestFetchTranscriptFn called unexpectedly for %q (expected cache hit)", id)
		return "", errors.New("unexpected stub call")
	}

	entries := []engine.YouTubeMetadataEntry{{ID: videoID, Title: "Cache-Hit Video BUG-5"}}
	items := harvestTranscripts(ctx, entries, []string{"en"}, "", 1)

	if len(items) != 1 {
		t.Fatalf("FF5: expected 1 item, got %d", len(items))
	}
	item := items[0]
	if item.Status != "ok" {
		t.Fatalf("FF5: want Status=\"ok\" (cache-hit path), got %q — test setup broken?", item.Status)
	}
	// BUG-5: before the fix, Reason is "pipeline_fail" (leaked from pre-fill default).
	if item.Reason != "" {
		t.Errorf("FF5 FAIL (BUG-5): ok item %q has Reason=%q, want \"\" — stale pipeline_fail reason leaked",
			item.VideoID, item.Reason)
	}
	t.Logf("FF5 PASS: ok item %q Status=%q Reason=%q (empty)", item.VideoID, item.Status, item.Reason)
}
