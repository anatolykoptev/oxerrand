package main

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	twitter "github.com/anatolykoptev/go-twitter"

	"github.com/anatolykoptev/go-engine/queryclass"
	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
)

// embedBatchFn is overridable in tests.
var embedBatchFn = engine.EmbedBatch

const (
	twitterSourceLimit = 20  // tweets fetched for source=twitter
	twitterTitleMaxLen = 120 // tweet text is cut to this many bytes (incl. "...") for the title

	ytResearchDefaultVideoLimit   = 5
	ytResearchMaxVideoLimit       = 10
	ytResearchDefaultProcessLimit = 3
	ytResearchMaxProcessLimit     = 5
)

// searchYouTubeFn is overridable in tests.
var searchYouTubeFn = sources.SearchYouTube

// youtubeEnabledFn is overridable in tests.
var youtubeEnabledFn = sources.YouTubeTranscriptsEnabled

// embedderAvailableFn is overridable in tests.
var embedderAvailableFn = engine.EmbedderAvailable

// chunkWithMeta holds a transcript chunk with its source video metadata and relevance score.
type chunkWithMeta struct {
	chunk   engine.TranscriptChunk
	videoID string
	title   string
	url     string
	score   float32 // cosine similarity to query
}

func legacyFetchAPISources(ctx context.Context, input engine.SmartSearchInput) []engine.SearxngResult {
	switch strings.ToLower(input.Source) {
	case "twitter":
		return fetchTwitterAPISources(ctx, input)
	case "academic":
		return fetchAcademicAPISources(ctx, input)
	case "code":
		// Parallel fan-out across all code sources (SO, GitHub Code, Context7,
		// 6 package registries, GitLab) for ~2s total wall time.
		return fetchResearchCodeAPISources(ctx, input)
	case sourceYouTube:
		return fetchYouTubeAPISources(ctx, input)
	}
	if v, ok := verticalByAlias(input.Source); ok {
		return fetchVerticalSources(ctx, input.Query, input.TimeRange, v)
	}
	return nil
}

func fetchAPISources(ctx context.Context, input engine.SmartSearchInput) []engine.SearxngResult {
	result, ok := queryclass.FromContext(ctx)
	if !ok || routingModeLegacy() {
		return legacyFetchAPISources(ctx, input)
	}
	var out []engine.SearxngResult
	for _, row := range selectedRouteProfiles(result, input.Query, input.Source) {
		if row.smartAPI != nil {
			out = append(out, row.smartAPI(ctx, input)...)
		}
	}
	return out
}

// researchCodeSourceTasks is the source=code fan-out for research: GitHub leg
// searches code fragments (raw searches repositories instead).
func researchCodeSourceTasks(ctx context.Context, query string) []searxngSourceTask {
	return sharedCodeSourceTasks(ctx, query, "smart_search", func() []engine.SearxngResult {
		r, err := sources.SearchGitHubCode(ctx, query, nil, "", "", "", 0, 0)
		if err != nil {
			slog.Warn("smart_search: github code search error", slog.Any("error", err))
			return nil
		}
		return r.Results
	})
}

// fetchTwitterSources searches tweets through the social client, if configured.
func fetchTwitterSources(ctx context.Context, query string) []engine.SearxngResult {
	sc := engine.Cfg.SocialClient
	if sc == nil {
		return nil
	}
	tweets, err := twitter.SearchWithSocial(ctx, sc, query, twitterSourceLimit)
	if err != nil {
		slog.Warn("smart_search: twitter search error", slog.Any("error", err))
		return nil
	}
	var out []engine.SearxngResult
	for _, t := range tweets {
		title := t.Text
		if len(title) > twitterTitleMaxLen {
			title = title[:twitterTitleMaxLen-3] + "..."
		}
		out = append(out, engine.SearxngResult{
			Title:   title,
			URL:     "https://x.com/i/status/" + t.ID,
			Content: t.Text,
		})
	}
	return out
}

// fetchVerticalSources fetches a vertical's configured API and render-site
// legs in parallel. Every leg writes to its own slot; errors are logged but do
// not cancel the other legs. Results flatten in configuration order with
// render sites last, matching the former fixed regional fanout shape.
func fetchVerticalSources(ctx context.Context, query, timeRange string, v vertical) []engine.SearxngResult {
	legCount := len(v.api)
	hasRenderSites := len(v.renderSites) > 0
	if hasRenderSites {
		legCount++
	}
	if legCount == 0 {
		return nil
	}

	slots := make([][]engine.SearxngResult, legCount)
	var wg sync.WaitGroup
	wg.Add(legCount)
	for i, api := range v.api {
		go func(idx int, api verticalAPI) {
			defer wg.Done()
			results, err := api.fetch(ctx, query, timeRange, api.location, api.perSource)
			if err != nil {
				slog.Warn("regional vertical: api error",
					slog.String("vertical", v.key), slog.String("type", api.typeName), slog.Any("error", err))
				return
			}
			slots[idx] = results
		}(i, api)
	}
	if hasRenderSites {
		go func(idx int) {
			defer wg.Done()
			if results := sources.SearchRenderSites(ctx, query, v.renderSites); len(results) > 0 {
				slots[idx] = results
			}
		}(legCount - 1)
	}
	wg.Wait()

	var out []engine.SearxngResult
	for _, results := range slots {
		out = append(out, results...)
	}
	return out
}

// computeYouTubeLimits resolves videoLimit and processLimit from opts,
// applying defaults and caps. Extracted to simplify unit-testing the opts→limits mapping.
func computeYouTubeLimits(opts *engine.YouTubeOpts) (videoLimit, processLimit int) {
	videoLimit = ytResearchDefaultVideoLimit
	processLimit = ytResearchDefaultProcessLimit
	if opts != nil {
		if opts.VideoLimit > 0 {
			videoLimit = opts.VideoLimit
			if videoLimit > ytResearchMaxVideoLimit {
				videoLimit = ytResearchMaxVideoLimit
			}
		}
		if opts.ProcessLimit > 0 {
			processLimit = opts.ProcessLimit
			if processLimit > ytResearchMaxProcessLimit {
				processLimit = ytResearchMaxProcessLimit
			}
		}
	}
	return
}

// fetchYouTubeSources searches YouTube, fetches transcripts, and returns
// query-relevant chunks as SearxngResult items with quality filtering.
// Flow: search -> TimeRange filter -> auto-select videos -> chunk + embed -> semantic search -> dedup -> return
//
// timeRange filters results by upload date: "day", "month", "year", or "" (no filter).
// Videos with an unknown upload date (UploadedAt.IsZero()) are kept when a filter is set (graceful).
func fetchYouTubeSources(ctx context.Context, query, language, timeRange string, opts *engine.YouTubeOpts) []engine.SearxngResult {
	if !youtubeEnabledFn() {
		return nil
	}

	lang := language
	if lang == "" {
		lang = "en"
	}

	videoLimit, processLimit := computeYouTubeLimits(opts)

	// Steps 1 + 1b: search YouTube, apply the TimeRange filter.
	videos := searchYouTubeVideos(ctx, query, lang, timeRange, videoLimit)
	if len(videos) == 0 {
		return nil
	}

	langs := []string{lang}
	if lang != "en" {
		langs = append(langs, "en")
	}

	// Step 2: Score videos by title relevance to query (embed-based if available)
	if processLimit > len(videos) {
		processLimit = len(videos)
	}

	// Score video titles against query for relevance
	if embedderAvailableFn() && len(videos) >= 2 {
		videos = scoreAndRankVideos(ctx, query, videos, processLimit)
	}

	engine.IncrYTResearchRun()

	queryVec := getQueryEmbedding(ctx, query)

	// Step 3: Fetch + process transcripts in PARALLEL
	allChunks := collectTranscriptChunks(ctx, videos[:processLimit], langs, query, queryVec)

	if len(allChunks) == 0 {
		engine.IncrYTResearchEmpty()
		return youtubeSnippetFallback(videos)
	}

	// Step 4: Sort all chunks by relevance score (best first)
	sort.Slice(allChunks, func(i, j int) bool {
		return allChunks[i].score > allChunks[j].score
	})

	// Step 5: Filter by minimum relevance threshold
	filtered := filterChunksByMinScore(allChunks, minChunkScoreForLang(lang))

	// Step 6: Deduplicate -- remove chunks with >90% text overlap
	deduped := deduplicateChunks(filtered)

	// Step 7: Limit to top 5 chunks total across all videos
	const maxChunks = 5
	if len(deduped) > maxChunks {
		deduped = deduped[:maxChunks]
	}

	// Step 8: Build results with trimmed content
	results := buildYouTubeChunkResults(deduped)

	engine.IncrYTResearchChunks(len(results))
	slog.Info("research: youtube chunks selected",
		slog.Int("total_candidates", len(allChunks)),
		slog.Int("after_filter", len(filtered)),
		slog.Int("after_dedup", len(deduped)),
		slog.Int("returned", len(results)))

	return results
}

// searchYouTubeVideos runs the YouTube search and the TimeRange filter.
// It returns nil on a search error and may return an empty slice; callers
// treat both as "no videos".
func searchYouTubeVideos(ctx context.Context, query, lang, timeRange string, videoLimit int) []engine.YouTubeVideo {
	videos, err := searchYouTubeFn(ctx, query, lang, videoLimit)
	if err != nil {
		slog.Warn("research: youtube search failed", slog.Any("error", err))
		return nil
	}
	if len(videos) == 0 || timeRange == "" {
		return videos
	}

	// Apply TimeRange filter — fix dropped-TimeRange latent bug.
	before := len(videos)
	videos = filterByTimeRange(videos, timeRange, time.Now())
	if dropped := before - len(videos); dropped > 0 {
		engine.IncrYTResearchRecencyFiltered(dropped)
		slog.Info("research: youtube recency filter applied",
			slog.String("time_range", timeRange),
			slog.Int("dropped", dropped),
			slog.Int("remaining", len(videos)))
	}
	return videos
}

// collectTranscriptChunks fetches and processes every video's transcript
// concurrently and returns the chunks in video order.
func collectTranscriptChunks(ctx context.Context, videos []engine.YouTubeVideo, langs []string, query string, queryVec []float32) []chunkWithMeta {
	tasks := make([]func() []chunkWithMeta, len(videos))
	for i, v := range videos {
		tasks[i] = func() []chunkWithMeta { return videoTranscriptChunks(ctx, v, langs, query, queryVec) }
	}
	var allChunks []chunkWithMeta
	for _, chunks := range runParallelTasks(tasks) {
		allChunks = append(allChunks, chunks...)
	}
	return allChunks
}

// videoTranscriptChunks fetches one video's transcript and returns its
// query-relevant chunks scored against queryVec.
func videoTranscriptChunks(ctx context.Context, vid engine.YouTubeVideo, langs []string, query string, queryVec []float32) []chunkWithMeta {
	transcript, err := sources.FetchYouTubeTranscript(ctx, vid.ID, langs)
	if err != nil {
		engine.IncrYTResearchVideoTranscriptFail()
		slog.Debug("research: yt transcript failed", slog.String("id", vid.ID), slog.Any("err", err))
		return nil
	}
	pr, err := engine.ProcessTranscript(ctx, vid.ID, transcript, query)
	if err != nil || len(pr.Relevant) == 0 {
		engine.IncrYTResearchVideoNoChunks()
		return nil
	}
	var chunks []chunkWithMeta
	for _, chunk := range pr.Relevant {
		score := float32(0)
		if queryVec != nil && len(chunk.Embedding) > 0 {
			score = engine.CosineSimilarity(queryVec, chunk.Embedding)
		}
		chunks = append(chunks, chunkWithMeta{
			chunk: chunk, videoID: vid.ID, title: vid.Title, url: vid.URL, score: score,
		})
	}
	return chunks
}

// youtubeSnippetFallback returns video snippets when no transcript chunk survived.
func youtubeSnippetFallback(videos []engine.YouTubeVideo) []engine.SearxngResult {
	var results []engine.SearxngResult
	for _, v := range videos {
		if v.Snippet != "" {
			results = append(results, engine.SearxngResult{
				Title: "[YouTube] " + v.Title, URL: v.URL, Content: v.Snippet,
			})
		}
	}
	return results
}

// filterChunksByMinScore keeps chunks at or above minScore; score 0 means no
// embedding and is kept as a fallback. If everything is filtered out, all
// chunks are kept.
func filterChunksByMinScore(chunks []chunkWithMeta, minScore float32) []chunkWithMeta {
	var filtered []chunkWithMeta
	for _, c := range chunks {
		if c.score >= minScore || c.score == 0 {
			filtered = append(filtered, c)
		}
	}
	if len(filtered) == 0 {
		return chunks
	}
	return filtered
}

// buildYouTubeChunkResults maps chunks to results, trimming long content.
func buildYouTubeChunkResults(chunks []chunkWithMeta) []engine.SearxngResult {
	const maxChunkContent = 1500 // trim long chunks for research pipeline
	var results []engine.SearxngResult
	for _, c := range chunks {
		content := c.chunk.Text
		if len(content) > maxChunkContent {
			content = content[:maxChunkContent] + "..."
		}
		results = append(results, engine.SearxngResult{
			Title:   fmt.Sprintf("[YouTube] %s (part %d)", c.title, c.chunk.Index+1),
			URL:     c.url,
			Content: content,
		})
	}
	return results
}

// getQueryEmbedding returns the embedding for a query string (cached per-request).
func getQueryEmbedding(ctx context.Context, query string) []float32 {
	if !embedderAvailableFn() {
		return nil
	}
	vecs, err := engine.EmbedBatch(ctx, []string{query})
	if err != nil || len(vecs) == 0 {
		return nil
	}
	return vecs[0]
}

// deduplicateChunks removes chunks with >90% text overlap (by dice similarity).
func deduplicateChunks(chunks []chunkWithMeta) []chunkWithMeta {
	if len(chunks) <= 1 {
		return chunks
	}
	var result []chunkWithMeta
	for _, candidate := range chunks {
		isDup := false
		for _, existing := range result {
			if textOverlap(candidate.chunk.Text, existing.chunk.Text) > 0.9 {
				isDup = true
				break
			}
		}
		if !isDup {
			result = append(result, candidate)
		}
	}
	return result
}

// filterByTimeRange removes videos uploaded before the cutoff derived from timeRange.
// Videos with zero UploadedAt are kept (graceful: unknown date → do not filter).
// timeRange values: "day", "month", "year". Any other value (incl. "") → no filter.
// now is injected for testability.
func filterByTimeRange(videos []engine.YouTubeVideo, timeRange string, now time.Time) []engine.YouTubeVideo {
	cutoff := cutoffForTimeRange(timeRange, now)
	if cutoff.IsZero() {
		return videos
	}
	out := videos[:0:0]
	for _, v := range videos {
		// Zero UploadedAt → keep (unknown date, graceful degradation)
		if v.UploadedAt.IsZero() || !v.UploadedAt.Before(cutoff) {
			out = append(out, v)
		}
	}
	return out
}

// cutoffForTimeRange returns the earliest acceptable upload time for a given time range.
// Returns zero time for unknown/unsupported values (caller should skip filtering).
func cutoffForTimeRange(timeRange string, now time.Time) time.Time {
	switch strings.ToLower(timeRange) {
	case "day":
		return now.AddDate(0, 0, -1)
	case "month":
		return now.AddDate(0, -1, 0)
	case "year":
		return now.AddDate(-1, 0, 0)
	default:
		return time.Time{} // unknown → no cutoff
	}
}

// textOverlap calculates bigram overlap ratio between two strings.
func textOverlap(a, b string) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	// Use shorter text length ratio as quick check
	shorter, longer := a, b
	if len(a) > len(b) {
		shorter, longer = b, a
	}
	if float64(len(shorter))/float64(len(longer)) < 0.5 {
		return 0 // very different lengths -> not duplicates
	}
	// Bigram overlap
	bigramsA := makeBigrams(shorter)
	bigramsB := makeBigrams(longer)
	if len(bigramsA) == 0 || len(bigramsB) == 0 {
		return 0
	}
	intersection := 0
	for bg := range bigramsA {
		if bigramsB[bg] {
			intersection++
		}
	}
	return 2.0 * float64(intersection) / float64(len(bigramsA)+len(bigramsB))
}

func makeBigrams(s string) map[string]bool {
	words := strings.Fields(strings.ToLower(s))
	if len(words) < 2 {
		return nil
	}
	bg := make(map[string]bool, len(words)-1)
	for i := 0; i < len(words)-1; i++ {
		bg[words[i]+" "+words[i+1]] = true
	}
	return bg
}

// minChunkScoreForLang returns the cosine threshold below which transcript chunks
// are filtered out. Higher threshold for languages where multilingual-e5-large
// produces lower average similarity scores.
func minChunkScoreForLang(lang string) float32 {
	switch strings.ToLower(lang) {
	case "ru":
		return 0.50
	case "zh":
		return 0.45
	case "es":
		return 0.35
	default:
		return 0.30
	}
}

// scoreVideo computes the composite score for one video and reports whether
// the video has a non-zero view count (authority signal).
// Extracted from scoreAndRankVideos to keep its cognitive complexity ≤20.
func scoreVideo(v engine.YouTubeVideo, queryVec, videoVec []float32, now time.Time) (score float32, hadViews bool) {
	cosine := engine.CosineSimilarity(queryVec, videoVec)
	return engine.CompositeScore(cosine, v.UploadedAt, v.Views, now), v.Views > 0
}

// scoreAndRankVideos ranks videos by composite score: cosine × recency boost.
// Authority (P1) is multiplicative-neutral (×1.0) at P0.
// Videos with zero UploadedAt use recencyBoost=1.0 → composite≡cosine (graceful).
func scoreAndRankVideos(ctx context.Context, query string, videos []engine.YouTubeVideo, topN int) []engine.YouTubeVideo {
	texts := make([]string, len(videos)+1)
	texts[0] = query
	for i, v := range videos {
		text := v.Title
		if v.Snippet != "" {
			text += " " + v.Snippet
		}
		texts[i+1] = text
	}

	vecs, err := embedBatchFn(ctx, texts)
	if err != nil || len(vecs) < 2 {
		return videos // fallback: return as-is
	}

	now := time.Now()
	queryVec := vecs[0]
	type scored struct {
		video engine.YouTubeVideo
		score float32
	}
	var ranked []scored
	authorityActive := false
	for i, v := range videos {
		if i+1 < len(vecs) {
			score, hadViews := scoreVideo(v, queryVec, vecs[i+1], now)
			ranked = append(ranked, scored{video: v, score: score})
			authorityActive = authorityActive || hadViews
		}
	}
	if authorityActive {
		engine.IncrYTResearchAuthorityApplied()
	}

	sort.Slice(ranked, func(i, j int) bool {
		return ranked[i].score > ranked[j].score
	})

	slog.Info("research: video ranking",
		slog.Int("candidates", len(ranked)),
		slog.Int("selected", topN))
	for i, r := range ranked {
		if i < topN {
			slog.Info("research: video selected",
				slog.Int("rank", i+1),
				slog.Float64("score", float64(r.score)),
				slog.String("title", r.video.Title))
		}
	}

	result := make([]engine.YouTubeVideo, 0, topN)
	for i, r := range ranked {
		if i >= topN {
			break
		}
		result = append(result, r.video)
	}
	// Append remaining unranked videos for snippet-only fallback
	for i, r := range ranked {
		if i >= topN {
			result = append(result, r.video)
		}
	}
	return result
}
