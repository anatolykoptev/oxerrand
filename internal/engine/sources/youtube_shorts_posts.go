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
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// ytChannelIDRE matches a YouTube channel id (UC... + 22 chars, always 24
// total). Case is significant and must be preserved verbatim — unlike a
// handle, a channel id is not human-facing and yt-dlp needs it byte-exact.
var ytChannelIDRE = regexp.MustCompile(`^UC[A-Za-z0-9_-]{22}$`)

// ytShortsNotFoundMarkers are yt-dlp stderr substrings confirmed (live
// probe, 2026-09-28, production argv, rc=1) for a genuinely missing YouTube
// account — one per input shape:
//   - "@handle/shorts": "Unable to download API page: HTTP Error 404: Not Found"
//   - "UC..." channel id: "YouTube said: This channel does not exist."
var ytShortsNotFoundMarkers = []string{
	"Unable to download API page: HTTP Error 404: Not Found",
	"YouTube said: This channel does not exist.",
}

// isYouTubeAccountNotFoundErr reports whether err's message (which embeds
// yt-dlp's stderr via runYtDlpMetadataOnce's "(stderr: %s)" wrapping)
// contains one of ytShortsNotFoundMarkers.
func isYouTubeAccountNotFoundErr(err error) bool {
	msg := err.Error()
	for _, marker := range ytShortsNotFoundMarkers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// ytShortsHandleMaxLen bounds a "@handle" input: YouTube handles run up to 30
// characters after "@", so the cap including "@" is 31.
const ytShortsHandleMaxLen = 31

// CanonYouTubeShortsHandle validates a caller-supplied YouTube target for the
// outlier_posts tool: either a "@handle" (reusing ytHandleRE from
// youtube_metadata.go, plus a length cap) or a UC... channel id. Channel ids
// keep their original case; handles are returned unchanged (YouTube handles
// are effectively case-insensitive on the wire, so no lowercasing is needed
// for dedupe fidelity here — case differences would already be different
// literal inputs from the caller).
func CanonYouTubeShortsHandle(raw string) (string, error) {
	h := strings.TrimSpace(raw)
	if ytChannelIDRE.MatchString(h) {
		return h, nil
	}
	if ytHandleRE.MatchString(h) && len(h) <= ytShortsHandleMaxLen {
		// YouTube handles are case-insensitive; fold to lowercase so two
		// callers spelling the same handle differently dedupe to one
		// account (and share the outlier_list cache key/baseline).
		return strings.ToLower(h), nil
	}
	return "", fmt.Errorf("invalid youtube handle or channel id %q", raw)
}

// urlForYouTubeShortsHandle builds the full Shorts-tab URL for a canonical
// handle/channel id. The URL always ends in "/shorts" so normalizeTarget
// passes it through unchanged (hasVideoTabSuffix) instead of appending
// "/videos" (which would enumerate long-form uploads).
func urlForYouTubeShortsHandle(canon string) string {
	if strings.HasPrefix(canon, "@") {
		return "https://www.youtube.com/" + canon + "/shorts"
	}
	return "https://www.youtube.com/channel/" + canon + "/shorts"
}

func profileURLForYouTubeShortsHandle(canon string) string {
	if strings.HasPrefix(canon, "@") {
		return "https://www.youtube.com/" + canon
	}
	return "https://www.youtube.com/channel/" + canon
}

// FetchYouTubeShortsPosts lists an account's recent YouTube Shorts.
//
// The flat listing (via fetchYouTubeShortsMetadata, quota-free) gives id,
// title, url and a view_count rounded to 2 significant figures. A single
// Data-API videos.list call then enriches every id with exact views, likes,
// comments, publish date and duration. If that enrichment call fails (quota,
// network, no key configured), the listing degrades to the rounded flat
// values with Degraded="youtube_stats_unavailable" rather than failing the
// whole account.
func FetchYouTubeShortsPosts(ctx context.Context, handle string, n int) (engine.PostListing, error) {
	target := urlForYouTubeShortsHandle(handle)
	meta, err := fetchYouTubeShortsMetadata(ctx, target, n)
	if err != nil {
		if isYouTubeAccountNotFoundErr(err) {
			return engine.PostListing{}, fmt.Errorf("youtube %s: %w", handle, engine.ErrAccountNotFound)
		}
		return engine.PostListing{}, fmt.Errorf("youtube shorts listing for %s: %w", handle, err)
	}

	profileURL := profileURLForYouTubeShortsHandle(handle)

	ids := make([]string, 0, len(meta.Entries))
	for _, e := range meta.Entries {
		ids = append(ids, e.ID)
	}

	details, detErr := fetchVideoDetails(ctx, ids)
	if detErr != nil {
		slog.Warn("youtube shorts: videos.list enrichment failed, degrading to rounded flat views",
			slog.String("handle", handle), slog.Any("err", detErr))
		return engine.PostListing{
			Posts:      degradedShortsPosts(meta.Entries),
			Degraded:   engine.DegradedYouTubeStatsUnavailable,
			ProfileURL: profileURL,
			Metric:     engine.MetricViews,
		}, nil
	}

	posts := make([]engine.ShortPost, len(meta.Entries))
	partial := false
	for i, e := range meta.Entries {
		d, exact := details[e.ID]
		if !exact || d.ViewCount == nil {
			partial = true
			posts[i] = degradedSingleShortPost(e)
			continue
		}
		posts[i] = shortsEntryToShortPost(e, d)
	}

	degraded := ""
	if partial {
		degraded = engine.DegradedYouTubeStatsPartial
	}

	return engine.PostListing{
		Posts:      posts,
		Degraded:   degraded,
		ProfileURL: profileURL,
		Metric:     engine.MetricViews,
	}, nil
}

// degradedShortsPosts builds ShortPost rows from the flat listing alone, with
// no dates or exact metrics — used when videos.list enrichment fails.
func degradedShortsPosts(entries []engine.YouTubeMetadataEntry) []engine.ShortPost {
	posts := make([]engine.ShortPost, len(entries))
	for i, e := range entries {
		sp := engine.ShortPost{ID: e.ID, URL: e.URL, Value: e.ViewCount, Caption: e.Title}
		if e.Duration > 0 {
			d := e.Duration
			sp.DurationS = &d
		}
		posts[i] = sp
	}
	return posts
}

// shortsEntryToShortPost builds a ShortPost from an exactly-enriched entry.
// Callers must only pass a videoDetail with a non-nil ViewCount — an entry
// missing exact enrichment goes through degradedSingleShortPost instead, so
// this function never needs an unreliable fallback.
func shortsEntryToShortPost(e engine.YouTubeMetadataEntry, d videoDetail) engine.ShortPost {
	return engine.ShortPost{
		ID:          e.ID,
		URL:         e.URL,
		PublishedAt: d.PublishedAt,
		DurationS:   d.DurationS,
		Value:       d.ViewCount,
		Likes:       d.LikeCount,
		Comments:    d.CommentCount,
		Caption:     e.Title,
	}
}

// degradedSingleShortPost builds a ShortPost for one entry that videos.list
// did not return exact enrichment for (missing from the batch response, or
// its statistics.viewCount failed to parse). Value stays nil — excluded from
// ScoreAccount's median baseline — while ApproxValue carries the flat
// listing's rounded count for DISPLAY only, so a caller still sees a views
// number instead of a silently missing one.
func degradedSingleShortPost(e engine.YouTubeMetadataEntry) engine.ShortPost {
	sp := engine.ShortPost{ID: e.ID, URL: e.URL, Caption: e.Title, ApproxValue: e.ViewCount}
	if e.Duration > 0 {
		d := e.Duration
		sp.DurationS = &d
	}
	return sp
}

// --- Data API v3 videos.list enrichment ---

// videoDetail is the per-video enrichment result from videos.list.
type videoDetail struct {
	ViewCount    *int64
	LikeCount    *int64
	CommentCount *int64
	PublishedAt  time.Time
	DurationS    *int
}

// videosListFields limits the videos.list response to exactly what
// outlier_posts needs (quota cost is unaffected by the fields param, but a
// narrower response is cheaper to transfer and parse).
const videosListFields = "items(id,statistics(viewCount,likeCount,commentCount),snippet(publishedAt),contentDetails(duration))"

// fetchVideoDetails fetches statistics/snippet/contentDetails for up to 50
// video ids via YouTube Data API v3 videos.list, trying the fallback key on
// failure. Mirrors the key-fallback shape in searchYouTubeDataAPI, copied
// rather than extracted into a shared helper so the live search path is
// untouched by this change (a shared withYouTubeKeys helper is a follow-up).
func fetchVideoDetails(ctx context.Context, ids []string) (map[string]videoDetail, error) {
	if engine.Cfg.YouTubeAPIKey == "" {
		return nil, errors.New("youtube data API key not configured")
	}
	if len(ids) == 0 {
		return map[string]videoDetail{}, nil
	}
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
		details, err := doFetchVideoDetails(ctx, ids, key, keyLabel)
		if err == nil {
			return details, nil
		}
		lastErr = err
		slog.Debug("youtube videos.list key failed, trying fallback", slog.Any("err", err))
	}
	return nil, lastErr
}

// doFetchVideoDetails performs one videos.list call for up to 50 ids (the
// outlier_posts cache loader always fetches at most 50 per account, so no
// batching loop is needed here, unlike fetchStatisticsBatch's N-id search
// enrichment). The key is sent via the X-Goog-Api-Key header, never in the
// query string, so it never lands in access logs or a transport *url.Error.
func doFetchVideoDetails(ctx context.Context, ids []string, apiKey, keyLabel string) (map[string]videoDetail, error) {
	params := url.Values{}
	params.Set("part", "statistics,snippet,contentDetails")
	params.Set("id", strings.Join(ids, ","))
	params.Set("fields", videosListFields)

	apiURL := ytDataAPIBase + "/videos?" + params.Encode()
	resp, err := fetch.RetryHTTP(ctx, fetch.DefaultRetryConfig, func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", engine.UserAgentBot)
		req.Header.Set("X-Goog-Api-Key", apiKey)
		return engine.HTTPClient().Do(req)
	})
	if err != nil {
		return nil, fmt.Errorf("youtube videos.list: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// Log only the status code and key label — never the response body,
		// which could echo the request back with query params.
		slog.Warn("youtube videos.list: non-200 response",
			slog.Int("status", resp.StatusCode), slog.String("key", keyLabel))
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, ytErrorBodyMax))
		return nil, fmt.Errorf("youtube videos.list %d", resp.StatusCode)
	}

	engine.IncrYouTubeDataAPIUnitsN(keyLabel, 1)

	var result videosListResp
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode youtube videos.list: %w", err)
	}

	out := make(map[string]videoDetail, len(result.Items))
	for _, it := range result.Items {
		out[it.ID] = videoDetailFromItem(it)
	}
	return out, nil
}

type videosListResp struct {
	Items []videosListItem `json:"items"`
}

type videosListItem struct {
	ID         string `json:"id"`
	Statistics struct {
		ViewCount    string `json:"viewCount"`
		LikeCount    string `json:"likeCount"`
		CommentCount string `json:"commentCount"`
	} `json:"statistics"`
	Snippet struct {
		PublishedAt string `json:"publishedAt"`
	} `json:"snippet"`
	ContentDetails struct {
		Duration string `json:"duration"`
	} `json:"contentDetails"`
}

func videoDetailFromItem(it videosListItem) videoDetail {
	var d videoDetail
	if n, err := strconv.ParseInt(it.Statistics.ViewCount, 10, 64); err == nil {
		d.ViewCount = &n
	}
	if n, err := strconv.ParseInt(it.Statistics.LikeCount, 10, 64); err == nil {
		d.LikeCount = &n
	}
	if n, err := strconv.ParseInt(it.Statistics.CommentCount, 10, 64); err == nil {
		d.CommentCount = &n
	}
	if it.Snippet.PublishedAt != "" {
		if t, err := time.Parse(time.RFC3339, it.Snippet.PublishedAt); err == nil {
			d.PublishedAt = t
		}
	}
	if it.ContentDetails.Duration != "" {
		if dur, err := parseISODuration(it.ContentDetails.Duration); err == nil {
			s := int(dur.Seconds())
			d.DurationS = &s
		}
	}
	return d
}

// parseISODuration parses a YouTube contentDetails.duration string ("PT40S",
// "PT1M14S") by stripping the "PT" prefix and lowercasing, which
// time.ParseDuration accepts directly. Shorts never exceed a few minutes, so
// this never needs to handle a days/hours ISO-8601 duration component.
func parseISODuration(iso string) (time.Duration, error) {
	return time.ParseDuration(strings.ToLower(strings.TrimPrefix(iso, "PT")))
}
