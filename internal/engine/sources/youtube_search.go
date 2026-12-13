package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-engine/text"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// YouTube search — Data API v3 with scraping fallback, parallel transcript fetching,
// and LLM summarization.

// ytDataAPIBase is a var (not const) so tests can point it at an httptest
// fake server; restore it via defer in any test that overrides it.
var ytDataAPIBase = "https://www.googleapis.com/youtube/v3"

const (
	ytUserAgentHeader   = "User-Agent"
	ytInitialDataMarker = "var ytInitialData = "
	ytSearchFilter      = "EgIQAQ%3D%3D" // videos-only filter param
	ytTranscriptMaxLen  = 8000           // max transcript chars sent to LLM

	ytDefaultLimit      = 5                // default video results when limit <= 0
	ytMaxLimit          = 10               // hard cap for video results
	ytSnippetMaxLen     = 200              // max snippet length for video descriptions
	ytBodySizeMax       = 4 * 1024 * 1024  // 4MB max scrape body
	ytErrorBodyMax      = 512              // max bytes of error body to include in message
	ytTranscriptTimeout = 90 * time.Second // timeout for parallel transcript fetching
)

// --- YouTube Data API v3 types ---

type ytDataSearchResp struct {
	Items []ytDataItem `json:"items"`
}

type ytDataItem struct {
	ID      ytDataItemID      `json:"id"`
	Snippet ytDataItemSnippet `json:"snippet"`
}

type ytDataItemID struct {
	VideoID string `json:"videoId"`
}

type ytDataItemSnippet struct {
	Title        string `json:"title"`
	Description  string `json:"description"`
	ChannelTitle string `json:"channelTitle"`
	// PublishedAt is the RFC3339 publish timestamp returned by search.list (snippet.publishedAt).
	// Parsed into YouTubeVideo.UploadedAt in buildVideosFromDataItems; zero on parse failure.
	PublishedAt string `json:"publishedAt"`
}

// --- ytInitialData scraping types ---

type ytSearchResult struct {
	VideoRenderer *struct {
		VideoID string `json:"videoId"`
		Title   struct {
			Runs []struct{ Text string } `json:"runs"`
		} `json:"title"`
		OwnerText struct {
			Runs []struct{ Text string } `json:"runs"`
		} `json:"ownerText"`
		DescriptionSnippet *struct {
			Runs []struct{ Text string } `json:"runs"`
		} `json:"descriptionSnippet"`
		// PublishedTimeText carries the relative publish date ("2 years ago") from
		// ytInitialData videoRenderer payloads. Populated on the scrape path only;
		// Data-API path uses RFC3339 publishedAt instead.
		PublishedTimeText *struct {
			SimpleText string `json:"simpleText"`
		} `json:"publishedTimeText"`
		// ViewCountText carries the view count string from ytInitialData (P1 authority signal).
		// YouTube typically uses simpleText ("1,234,567 views"); live streams may use runs
		// ("watching now"). Parsed via parseViewCount into YouTubeVideo.Views.
		ViewCountText *struct {
			SimpleText string `json:"simpleText"`
		} `json:"viewCountText"`
	} `json:"videoRenderer"`
}

// YouTubeTranscriptsEnabled reports whether transcript fetching is enabled in config.
func YouTubeTranscriptsEnabled() bool {
	return engine.Cfg.YouTubeTranscriptsEnabled
}

// ytCapCheckFn is the cap-gate function; overridable in tests to bypass Redis.
// Production value delegates to engine.YouTubeSearchCheckAndIncrement.
var ytCapCheckFn = func(ctx context.Context, dailyLimit int) (allowed bool, capReached bool) {
	return engine.YouTubeSearchCheckAndIncrement(ctx, dailyLimit)
}

// ytDataAPISearchFn is the YouTube Data-API search; overridable in tests to inject errors.
var ytDataAPISearchFn = searchYouTubeDataAPI

// ytInitialDataSearchFn is the scrape-based search; overridable in tests to inject results.
var ytInitialDataSearchFn = searchYouTubeInitialData

// SearchYouTube searches YouTube videos.
// Uses YouTube Data API v3 when a key is configured AND the daily search cap has not
// been reached; otherwise falls back to scraping ytInitialData (no quota consumed).
//
// Gate: ytCapCheckFn (wrapping engine.YouTubeSearchCheckAndIncrement) checks the Redis
// daily bucket (youtube:search:count:YYYY-MM-DD, Pacific) before spending any quota units.
// When the Data-API itself returns an error (quota exhausted mid-day, network), the request
// falls back to scrape silently rather than returning a hard error to the caller.
//
// Metric reason-split:
//
//	IncrYTSearchCapReached("cap_reached") — gate rejected because dailyLimit was exceeded.
//	IncrYTSearchCapReached("redis_down")  — gate rejected because Redis was unavailable (fail-closed).
//
// This lets callers distinguish quota exhaustion from infrastructure failures in dashboards.
func SearchYouTube(ctx context.Context, query, language string, limit int) ([]engine.YouTubeVideo, error) {
	engine.IncrYouTubeSearch()
	if limit <= 0 || limit > ytMaxLimit {
		limit = ytDefaultLimit
	}
	if engine.Cfg.YouTubeAPIKey != "" {
		allowed, capReached := ytCapCheckFn(ctx, engine.Cfg.YouTubeSearchDailyLimit)
		if allowed {
			videos, err := ytDataAPISearchFn(ctx, query, language, limit)
			if err == nil {
				return videos, nil
			}
			// Data-API failed (quota 403, network, etc.) → graceful scrape fallback.
			// Do not return a hard error: the scrape path can serve the query.
			slog.Warn("youtube: Data-API failed, falling back to scrape",
				slog.String("query", query),
				slog.Any("err", err),
			)
		} else {
			// Cap gate rejected: distinguish quota exhaustion from infra failure.
			if capReached {
				engine.IncrYTSearchCapReached("cap_reached")
			} else {
				engine.IncrYTSearchCapReached("redis_down")
			}
		}
	}
	return ytInitialDataSearchFn(ctx, query, limit)
}

// searchYouTubeDataAPI searches via YouTube Data API v3.
// Automatically falls back to the secondary key on quota errors (403).
func searchYouTubeDataAPI(ctx context.Context, query, language string, limit int) ([]engine.YouTubeVideo, error) {
	keys := []string{engine.Cfg.YouTubeAPIKey}
	if engine.Cfg.YouTubeAPIKeyFallback != "" {
		keys = append(keys, engine.Cfg.YouTubeAPIKeyFallback)
	}
	var lastErr error
	for i, key := range keys {
		keyLabel := "primary"
		if i > 0 {
			keyLabel = "fallback"
		}
		videos, err := doYouTubeDataSearch(ctx, query, language, limit, key, keyLabel)
		if err == nil {
			return videos, nil
		}
		lastErr = err
		slog.Debug("youtube data API key failed, trying fallback", slog.Any("err", err))
	}
	return nil, lastErr
}

func doYouTubeDataSearch(ctx context.Context, query, language string, limit int, apiKey, keyLabel string) ([]engine.YouTubeVideo, error) {
	params := url.Values{}
	params.Set("part", "snippet")
	params.Set("q", query)
	params.Set("type", "video")
	params.Set("maxResults", strconv.Itoa(limit))
	if language != "" && language != "all" {
		params.Set("relevanceLanguage", language)
	}

	result, err := fetchYouTubeDataSearch(ctx, ytDataAPIBase+"/search?"+params.Encode(), apiKey, keyLabel)
	if err != nil {
		return nil, err
	}

	videos := buildVideosFromDataItems(result.Items)

	// Authority enrichment (P1): fetch statistics.viewCount via videos.list.
	// Dormant when no API key — search.list does not return view counts.
	// A single batched call covers all ≤10 results (≤50 IDs per videos.list call).
	if apiKey != "" && len(videos) > 0 {
		enrichVideoViews(ctx, videos, apiKey, keyLabel)
	}

	return videos, nil
}

// fetchYouTubeDataSearch performs the search.list request (with retries) and
// decodes the response.
func fetchYouTubeDataSearch(ctx context.Context, apiURL, apiKey, keyLabel string) (*ytDataSearchResp, error) {
	resp, err := fetch.RetryHTTP(ctx, fetch.DefaultRetryConfig, func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", engine.UserAgentBot)
		// Sent via header, never ?key=: a transport *url.Error carries the
		// full request URL, and SearchYouTube logs its error at Warn.
		req.Header.Set("X-Goog-Api-Key", apiKey)
		return engine.HTTPClient().Do(req)
	})
	if err != nil {
		return nil, fmt.Errorf("youtube data API: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, ytErrorBodyMax))
		return nil, fmt.Errorf("youtube data API %d: %s", resp.StatusCode, string(body))
	}

	// Confirmed HTTP 200: record 100 quota units consumed for this key.
	engine.IncrYouTubeDataAPIUnits(keyLabel)

	var result ytDataSearchResp
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode youtube data API: %w", err)
	}
	return &result, nil
}

// enrichVideoViews fills Views from videos.list statistics; a failure leaves
// the videos without views.
func enrichVideoViews(ctx context.Context, videos []engine.YouTubeVideo, apiKey, keyLabel string) {
	ids := make([]string, 0, len(videos))
	for _, v := range videos {
		ids = append(ids, v.ID)
	}
	viewCounts, err := fetchVideoStatistics(ctx, ids, apiKey, keyLabel)
	if err != nil {
		slog.Debug("youtube statistics enrichment failed, continuing without views", slog.Any("err", err))
		return
	}
	for i := range videos {
		if vc, ok := viewCounts[videos[i].ID]; ok {
			videos[i].Views = vc
		}
	}
}

// buildVideosFromDataItems converts YouTube Data API search.list items into YouTubeVideo values.
// This is the canonical anti-corruption adapter: snippet.publishedAt (RFC3339 string) is
// parsed once here into the time.Time domain type (UploadedAt). Consumers never parse dates.
// Parse failure or empty publishedAt → zero time (graceful; recency boost stays neutral).
func buildVideosFromDataItems(items []ytDataItem) []engine.YouTubeVideo {
	videos := make([]engine.YouTubeVideo, 0, len(items))
	for _, item := range items {
		if item.ID.VideoID == "" {
			continue
		}
		snippet := text.Truncate(item.Snippet.ChannelTitle+": "+item.Snippet.Description, ytSnippetMaxLen)
		var uploadedAt time.Time
		if item.Snippet.PublishedAt != "" {
			if t, err := time.Parse(time.RFC3339, item.Snippet.PublishedAt); err == nil {
				uploadedAt = t
			}
			// parse error → zero time (graceful; no recency boost applied)
		}
		videos = append(videos, engine.YouTubeVideo{
			ID:         item.ID.VideoID,
			Title:      item.Snippet.Title,
			URL:        "https://www.youtube.com/watch?v=" + item.ID.VideoID,
			Snippet:    snippet,
			UploadedAt: uploadedAt,
		})
	}
	return videos
}

// --- YouTube Data API v3 statistics enrichment types ---

type ytStatisticsResp struct {
	Items []ytStatisticsItem `json:"items"`
}

type ytStatisticsItem struct {
	ID         string              `json:"id"`
	Statistics ytStatisticsPayload `json:"statistics"`
}

// ytStatisticsPayload holds the statistics.viewCount field from the videos.list response.
// YouTube returns viewCount as a JSON STRING (e.g. "1234567"), not a number.
type ytStatisticsPayload struct {
	ViewCount string `json:"viewCount"` // JSON string, e.g. "1234567"
}

// fetchVideoStatistics fetches view counts for a batch of video IDs via
// YouTube Data API v3 videos.list?part=statistics.
//
// Batches up to 50 IDs per call (YouTube limit). Reuses the shared HTTPClient and
// RetryHTTP from the package. Counts 1 quota unit per call (videos.list cost) via
// IncrYouTubeDataAPIUnitsN using the same keyLabel as the parent search.list call.
//
// Returns a map[videoID]viewCount. Missing or unparseable entries are omitted from the map;
// callers must treat absent keys as Views=0 (neutral authority boost).
// Errors are non-fatal: caller logs and continues without view enrichment.
func fetchVideoStatistics(ctx context.Context, videoIDs []string, apiKey, keyLabel string) (map[string]int64, error) {
	const maxIDsPerCall = 50
	result := make(map[string]int64, len(videoIDs))
	for start := 0; start < len(videoIDs); start += maxIDsPerCall {
		end := start + maxIDsPerCall
		if end > len(videoIDs) {
			end = len(videoIDs)
		}
		batch := videoIDs[start:end]
		if err := fetchStatisticsBatch(ctx, batch, apiKey, keyLabel, result); err != nil {
			return result, err
		}
	}
	return result, nil
}

// fetchStatisticsBatch performs one videos.list?part=statistics call for a single batch.
// keyLabel is "primary" or "fallback", matching the key used for the parent search.list call.
func fetchStatisticsBatch(ctx context.Context, ids []string, apiKey, keyLabel string, out map[string]int64) error {
	params := url.Values{}
	params.Set("part", "statistics")
	params.Set("id", strings.Join(ids, ","))

	apiURL := ytDataAPIBase + "/videos?" + params.Encode()
	resp, err := fetch.RetryHTTP(ctx, fetch.DefaultRetryConfig, func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", engine.UserAgentBot)
		// Sent via header, never ?key= — same class as doYouTubeDataSearch's
		// own request (a transport *url.Error carries the full request URL).
		req.Header.Set("X-Goog-Api-Key", apiKey)
		return engine.HTTPClient().Do(req)
	})
	if err != nil {
		return fmt.Errorf("youtube statistics API: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, ytErrorBodyMax))
		return fmt.Errorf("youtube statistics API %d: %s", resp.StatusCode, string(body))
	}

	// 1 unit per videos.list call regardless of batch size (YouTube quota policy).
	// Use N-variant to avoid the 100× overcount from the search.list 100-unit wrapper.
	engine.IncrYouTubeDataAPIUnitsN(keyLabel, 1)

	var result ytStatisticsResp
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("decode youtube statistics: %w", err)
	}

	for _, item := range result.Items {
		if item.ID == "" || item.Statistics.ViewCount == "" {
			continue
		}
		n, err := strconv.ParseInt(item.Statistics.ViewCount, 10, 64)
		if err != nil {
			continue // non-fatal: skip malformed view count
		}
		out[item.ID] = n
	}
	return nil
}

// searchYouTubeInitialData scrapes YouTube search results by parsing ytInitialData.
func searchYouTubeInitialData(ctx context.Context, query string, limit int) ([]engine.YouTubeVideo, error) {
	searchURL := "https://www.youtube.com/results?search_query=" + url.QueryEscape(query) + "&sp=" + ytSearchFilter

	body, err := engine.ProxyRequest(ctx, http.MethodGet, searchURL, map[string]string{
		ytUserAgentHeader: fetch.RandomUserAgent(),
		"Accept-Language": "en-US,en;q=0.9",
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("youtube search page: %w", err)
	}

	idx := strings.Index(string(body), ytInitialDataMarker)
	if idx < 0 {
		return nil, errors.New("ytInitialData not found in YouTube search response")
	}
	jsonData := extractJSON(body[idx+len(ytInitialDataMarker):])
	if jsonData == nil {
		return nil, errors.New("failed to extract ytInitialData JSON")
	}
	return extractVideosFromInitialData(jsonData, limit), nil
}

// extractJSON extracts a complete JSON object starting at b[0] == '{' by tracking brace depth.
func extractJSON(b []byte) []byte {
	if len(b) == 0 || b[0] != '{' {
		return nil
	}
	depth := 0
	inStr := false
	var prev byte
	for i, c := range b {
		if inStr {
			if c == '"' && prev != '\\' {
				inStr = false
			}
		} else {
			switch c {
			case '"':
				inStr = true
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					return b[:i+1]
				}
			}
		}
		prev = c
	}
	return nil
}

// ytVideoWalker walks ytInitialData JSON recursively, collecting up to limit videoRenderer entries.
type ytVideoWalker struct {
	results []engine.YouTubeVideo
	limit   int
}

// walk recursively descends into a JSON value looking for videoRenderer nodes.
func (w *ytVideoWalker) walk(v json.RawMessage) {
	if len(w.results) >= w.limit {
		return
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(v, &obj); err == nil {
		w.walkObject(obj)
		return
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(v, &arr); err == nil {
		for _, item := range arr {
			if len(w.results) >= w.limit {
				return
			}
			w.walk(item)
		}
	}
}

// walkObject processes a JSON object node, extracting videoRenderer or recursing into children.
func (w *ytVideoWalker) walkObject(obj map[string]json.RawMessage) {
	if video, ok := parseVideoRendererNode(obj); ok {
		w.results = append(w.results, video)
		return
	}
	for _, child := range obj {
		if len(w.results) >= w.limit {
			return
		}
		w.walk(child)
	}
}

// extractVideosFromInitialData recursively walks ytInitialData JSON for videoRenderer entries.
func extractVideosFromInitialData(data []byte, limit int) []engine.YouTubeVideo {
	w := &ytVideoWalker{limit: limit}
	w.walk(data)
	return w.results
}

// parseVideoRendererNode attempts to parse a videoRenderer node from a JSON object.
// Returns the parsed video and true if successful; false if no videoRenderer is present.
func parseVideoRendererNode(obj map[string]json.RawMessage) (engine.YouTubeVideo, bool) {
	raw, ok := obj["videoRenderer"]
	if !ok {
		return engine.YouTubeVideo{}, false
	}
	var vr ytSearchResult
	if err := json.Unmarshal(raw, &vr.VideoRenderer); err != nil {
		return engine.YouTubeVideo{}, false
	}
	if vr.VideoRenderer == nil || vr.VideoRenderer.VideoID == "" {
		return engine.YouTubeVideo{}, false
	}
	return buildVideoFromRenderer(vr.VideoRenderer), true
}

// parseRelativeYouTubeTime converts a YouTube relative publish-time string
// ("N unit(s) ago") into an absolute time relative to now.
//
// Supported units: second(s), minute(s), hour(s), day(s), week(s), month(s), year(s).
// Approximate durations used: year=365d, month=30d, week=7d (YouTube's own approximations).
// Handles action prefixes such as "Streamed …" and "Premiered …".
//
// Returns zero time on empty input, unrecognised format, or unknown unit so that
// callers can apply graceful fallback (recencyBoost returns 1.0 for zero UploadedAt).
func parseRelativeYouTubeTime(s string, now time.Time) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	// Strip well-known action prefixes so "Streamed 2 years ago" → "2 years ago".
	for _, prefix := range []string{
		"Streamed ", "Premiered ", "Started streaming ", "Shared ",
	} {
		if strings.HasPrefix(s, prefix) {
			s = s[len(prefix):]
			break
		}
	}
	// Expected form: "<N> <unit>(s) ago"
	parts := strings.Fields(s)
	if len(parts) < 3 || parts[len(parts)-1] != "ago" {
		return time.Time{}
	}
	n, err := strconv.Atoi(parts[0])
	if err != nil || n < 0 {
		return time.Time{}
	}
	// Normalise plural: "years" → "year", "minutes" → "minute", etc.
	unit := strings.TrimSuffix(strings.ToLower(parts[1]), "s")
	var d time.Duration
	switch unit {
	case "second":
		d = time.Duration(n) * time.Second
	case "minute":
		d = time.Duration(n) * time.Minute
	case "hour":
		d = time.Duration(n) * time.Hour
	case "day":
		d = time.Duration(n) * 24 * time.Hour
	case "week":
		d = time.Duration(n) * 7 * 24 * time.Hour
	case "month":
		d = time.Duration(n) * 30 * 24 * time.Hour
	case "year":
		d = time.Duration(n) * 365 * 24 * time.Hour
	default:
		return time.Time{}
	}
	return now.Add(-d)
}

// parseViewCount parses a YouTube viewCountText.simpleText string into an int64 view count.
//
// Supported formats:
//   - "1,234,567 views" → 1234567   (comma-separated integer)
//   - "1.2M views"      → 1200000   (decimal suffix K/M/B)
//   - "15K views"       → 15000
//   - "2.3B views"      → 2300000000
//   - "1 view"          → 1         (singular)
//   - "No views"        → 0         (zero-views placeholder)
//   - "" / "watching"   → 0         (live stream or empty — not a historical view count)
//
// Returns 0 on any unrecognised format; callers treat 0 as "no data" (neutral authority boost).
func parseViewCount(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	// Strip trailing " views" or " view" (singular) to get the numeric part.
	s = strings.TrimSuffix(s, " views")
	s = strings.TrimSuffix(s, " view")
	s = strings.TrimSpace(s)

	// "No" (was "No views") → 0.
	if strings.EqualFold(s, "no") || strings.EqualFold(s, "no views") {
		return 0
	}

	// Live / unknown text (e.g. "watching") → 0.
	if !strings.ContainsAny(s, "0123456789") {
		return 0
	}

	// Detect K/M/B suffix.
	var multiplier float64 = 1
	upper := strings.ToUpper(s)
	if strings.HasSuffix(upper, "B") {
		multiplier = 1_000_000_000
		s = s[:len(s)-1]
	} else if strings.HasSuffix(upper, "M") {
		multiplier = 1_000_000
		s = s[:len(s)-1]
	} else if strings.HasSuffix(upper, "K") {
		multiplier = 1_000
		s = s[:len(s)-1]
	}

	// Remove commas from comma-formatted integers ("1,234,567" → "1234567").
	s = strings.ReplaceAll(s, ",", "")
	s = strings.TrimSpace(s)

	if multiplier != 1 {
		// Decimal suffix path: parse as float64 to handle "1.2M".
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0
		}
		return int64(f * multiplier)
	}

	// Integer path (no suffix).
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// buildVideoFromRenderer constructs a YouTubeVideo from a parsed videoRenderer struct.
// UploadedAt is populated from publishedTimeText.simpleText (relative string, e.g. "2 years ago")
// via parseRelativeYouTubeTime. Views is populated from viewCountText.simpleText via parseViewCount.
// Both are zero on missing or unrecognised format (graceful: no data → neutral boost).
func buildVideoFromRenderer(vr *struct {
	VideoID string `json:"videoId"`
	Title   struct {
		Runs []struct{ Text string } `json:"runs"`
	} `json:"title"`
	OwnerText struct {
		Runs []struct{ Text string } `json:"runs"`
	} `json:"ownerText"`
	DescriptionSnippet *struct {
		Runs []struct{ Text string } `json:"runs"`
	} `json:"descriptionSnippet"`
	// PublishedTimeText carries the relative publish date from ytInitialData videoRenderer.
	PublishedTimeText *struct {
		SimpleText string `json:"simpleText"`
	} `json:"publishedTimeText"`
	// ViewCountText carries the view count from ytInitialData (P1 authority signal).
	ViewCountText *struct {
		SimpleText string `json:"simpleText"`
	} `json:"viewCountText"`
}) engine.YouTubeVideo {
	title := ""
	if len(vr.Title.Runs) > 0 {
		title = vr.Title.Runs[0].Text
	}
	channel := ""
	if len(vr.OwnerText.Runs) > 0 {
		channel = vr.OwnerText.Runs[0].Text
	}
	var snippetParts []string
	if vr.DescriptionSnippet != nil {
		for _, r := range vr.DescriptionSnippet.Runs {
			snippetParts = append(snippetParts, r.Text)
		}
	}
	var uploadedAt time.Time
	if vr.PublishedTimeText != nil && vr.PublishedTimeText.SimpleText != "" {
		uploadedAt = parseRelativeYouTubeTime(vr.PublishedTimeText.SimpleText, time.Now())
	}
	var views int64
	if vr.ViewCountText != nil {
		views = parseViewCount(vr.ViewCountText.SimpleText)
	}
	return engine.YouTubeVideo{
		ID:         vr.VideoID,
		Title:      title,
		URL:        "https://www.youtube.com/watch?v=" + vr.VideoID,
		Snippet:    text.Truncate(channel+": "+strings.Join(snippetParts, ""), ytSnippetMaxLen),
		UploadedAt: uploadedAt,
		Views:      views,
	}
}

// FetchTranscriptsParallel fetches transcripts for the top N videos concurrently.
func FetchTranscriptsParallel(ctx context.Context, videos []engine.YouTubeVideo, langs []string, limit int) []engine.YouTubeVideo {
	if limit <= 0 || limit > len(videos) {
		limit = len(videos)
	}

	fetchCtx, cancel := context.WithTimeout(ctx, ytTranscriptTimeout)
	defer cancel()

	var mu sync.Mutex
	var wg sync.WaitGroup

	for i := 0; i < limit; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			transcript, err := FetchYouTubeTranscript(fetchCtx, videos[idx].ID, langs)
			if err != nil {
				slog.Warn("youtube: transcript failed",
					slog.String("id", videos[idx].ID), slog.Any("err", err))
				return
			}
			// Process through pipeline: chunk → embed → cache → summarize
			result, pErr := engine.ProcessTranscript(fetchCtx, videos[idx].ID, transcript, "")
			if pErr != nil {
				slog.Warn("youtube: transcript pipeline failed, using truncation fallback",
					slog.String("id", videos[idx].ID), slog.Any("err", pErr))
				if len(transcript) > ytTranscriptMaxLen {
					transcript = transcript[:ytTranscriptMaxLen] + "..."
				}
				mu.Lock()
				videos[idx].Transcript = transcript
				mu.Unlock()
				return
			}
			mu.Lock()
			videos[idx].Transcript = result.Summary
			videos[idx].ChunkCount = result.ChunkCount
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	return videos
}

// SummarizeYouTubeResults summarizes YouTube search + transcript results using the LLM.
func SummarizeYouTubeResults(ctx context.Context, query string, videos []engine.YouTubeVideo) (engine.YouTubeSearchOutput, error) {
	if len(videos) == 0 {
		return engine.YouTubeSearchOutput{Query: query, Summary: "No videos found."}, nil
	}

	results := make([]engine.SearxngResult, len(videos))
	contents := make(map[string]string, len(videos))
	for i, v := range videos {
		snippet := v.Snippet
		if snippet == "" {
			snippet = v.Title
		}
		results[i] = engine.SearxngResult{Title: v.Title, URL: v.URL, Content: snippet}
		if v.Transcript != "" {
			contents[v.URL] = v.Transcript
		}
	}

	maxTokens, charsPerToken := engine.TokenBudget()
	llmOut, err := engine.SummarizeWithInstruction(ctx, query, engine.YouTubeSearchInstruction, maxTokens, charsPerToken, results, contents)
	if err != nil {
		return engine.YouTubeSearchOutput{Query: query, Videos: videos, Summary: "LLM summarization failed: " + err.Error()}, nil
	}
	return engine.YouTubeSearchOutput{Query: query, Videos: videos, Summary: llmOut.Answer}, nil
}
