package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os/exec"
	"regexp"
	"strings"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// ytVideoIDRE matches a bare 11-character YouTube video ID (no scheme, no path).
var ytVideoIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

// ytHandleRE matches a bare YouTube @handle (no scheme, starts with @).
var ytHandleRE = regexp.MustCompile(`^@[A-Za-z0-9._-]+$`)

// ytAllowedHosts is the allowlist of YouTube hostnames accepted by normalizeTarget.
// Only these hosts are permitted to reach yt-dlp — all others are rejected to
// prevent SSRF (including cloud-metadata endpoints such as 169.254.169.254).
var ytAllowedHosts = map[string]bool{
	"youtube.com":       true,
	"www.youtube.com":   true,
	"m.youtube.com":     true,
	"music.youtube.com": true,
	"youtu.be":          true,
}

// videoTabSuffixes are yt-dlp channel-page tab paths that target a specific
// content type.  A channel URL already ending in one of these is passed through
// as-is; all other channel URLs get "/videos" appended so that yt-dlp's
// --flat-playlist returns video entries instead of channel-tab entries.
var videoTabSuffixes = []string{"/videos", "/shorts", "/streams", "/playlists"}

// hasVideoTabSuffix reports whether url already targets a specific channel tab.
func hasVideoTabSuffix(url string) bool {
	for _, s := range videoTabSuffixes {
		if strings.HasSuffix(url, s) {
			return true
		}
	}
	return false
}

// normalizeTarget validates a caller-supplied YouTube target and returns the
// canonical (kind, normalizedURL).  It rejects:
//   - empty strings
//   - strings beginning with "-" or "--" (yt-dlp flag injection)
//   - URLs whose host is not in ytAllowedHosts (SSRF)
//   - non-http/https schemes
//
// Valid forms are: bare 11-char video ID, bare @handle, or a full YouTube URL.
func normalizeTarget(target string) (kind, normalizedURL string, err error) {
	if target == "" {
		return "", "", fmt.Errorf("youtube target: empty input")
	}
	// Reject flag-like strings to prevent yt-dlp argument injection.
	if strings.HasPrefix(target, "-") {
		return "", "", fmt.Errorf("youtube target: input %q looks like a flag (argument injection)", target)
	}
	// Bare 11-char video ID — safe, no URL parsing needed.
	if ytVideoIDRE.MatchString(target) {
		return "video", "https://www.youtube.com/watch?v=" + target, nil
	}
	// Bare @handle — validate characters, then normalise to URL.
	// Append /videos so yt-dlp flat-playlist enumerates uploads, not channel tabs.
	if strings.HasPrefix(target, "@") {
		if !ytHandleRE.MatchString(target) {
			return "", "", fmt.Errorf("youtube target: invalid @handle %q", target)
		}
		return "channel", "https://www.youtube.com/" + target + "/videos", nil
	}
	// Must be a URL — validate scheme and host against the allowlist.
	u, parseErr := url.Parse(target)
	if parseErr != nil {
		return "", "", fmt.Errorf("youtube target: invalid URL %q: %w", target, parseErr)
	}
	if u.Scheme != "http" && u.Scheme != schemeHTTPS {
		return "", "", fmt.Errorf("youtube target: scheme %q not allowed (want http or https)", u.Scheme)
	}
	host := strings.ToLower(u.Hostname()) // strips port if present
	if !ytAllowedHosts[host] {
		return "", "", fmt.Errorf("youtube target: host %q is not in the YouTube allowlist", host)
	}
	// Input is a validated YouTube URL — classify with the internal detector.
	kind, normalizedURL = detectMetadataKind(target)
	// BUG-1 fix: channel root URLs (/@handle, /channel/UC..., /c/X, /user/X)
	// without a tab suffix cause yt-dlp flat-playlist to return channel-tab entries
	// ("Videos", "Shorts") instead of actual video entries.  Appending /videos
	// forces enumeration of the uploads tab.  Playlist URLs (kind="playlist")
	// and already-suffixed channel URLs are passed through unchanged.
	if kind == "channel" && !hasVideoTabSuffix(normalizedURL) {
		normalizedURL += "/videos"
	}
	return kind, normalizedURL, nil
}

// detectMetadataKind classifies a YouTube target string and returns
// (kind, normalizedURL). Kind is one of "video", "playlist", or "channel".
//
// Priority order (first match wins):
//  1. playlist — contains "list=" or "/playlist"
//  2. channel  — bare @handle (starts with "@")
//  3. channel  — URL contains "/@", "/channel/", "/c/", "/user/", or ends with "/videos"
//  4. video    — bare 11-char ID (matches ytVideoIDRE)
//  5. video    — URL contains "watch?v=", "youtu.be/", or "/shorts/"
//  6. fallback — treated as video URL (no normalization)
func detectMetadataKind(target string) (kind string, normalizedURL string) {
	// 1. Playlist: list= query param or /playlist path segment.
	if strings.Contains(target, "list=") || strings.Contains(target, "/playlist") {
		return "playlist", target
	}
	// 2. Channel: bare @handle — normalize to full URL.
	if strings.HasPrefix(target, "@") {
		return "channel", "https://www.youtube.com/" + target
	}
	// 3. Channel: URL-based patterns.
	if strings.Contains(target, "/@") ||
		strings.Contains(target, "/channel/") ||
		strings.Contains(target, "/c/") ||
		strings.Contains(target, "/user/") ||
		strings.HasSuffix(target, "/videos") {
		return "channel", target
	}
	// 4. Video: bare 11-char ID — normalize to watch URL.
	if ytVideoIDRE.MatchString(target) {
		return "video", "https://www.youtube.com/watch?v=" + target
	}
	// 5. Video: recognisable URL forms.
	if strings.Contains(target, "watch?v=") ||
		strings.Contains(target, "youtu.be/") ||
		strings.Contains(target, "/shorts/") {
		return "video", target
	}
	// 6. Fallback: treat as a video URL.
	return "video", target
}

// ytDlpVideoJSON is the subset of yt-dlp --dump-single-json we parse for a
// single video. Fields not listed here are silently ignored.
//
// Duration is float64 because yt-dlp emits fractional seconds (e.g. 1402.0).
// json.Unmarshal rejects a JSON float into an int field; callers round to int.
type ytDlpVideoJSON struct {
	Type        string   `json:"_type"`
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Channel     string   `json:"channel"`
	ChannelID   string   `json:"channel_id"`
	UploadDate  string   `json:"upload_date"`
	Duration    float64  `json:"duration"`
	ViewCount   int64    `json:"view_count"`
	LikeCount   int64    `json:"like_count"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	Categories  []string `json:"categories"`
	WebpageURL  string   `json:"webpage_url"`
}

// ytDlpPlaylistJSON is the subset of yt-dlp flat-playlist --dump-single-json.
type ytDlpPlaylistJSON struct {
	Type    string           `json:"_type"`
	Entries []ytDlpEntryJSON `json:"entries"`
}

// ytDlpEntryJSON is one flat-playlist entry from yt-dlp.
//
// Duration is float64 because yt-dlp emits fractional seconds (e.g. 1402.0).
// Channel-tab entries (returned when targeting a channel root) carry
// duration=null which decodes to zero — those entries are skipped upstream
// when id matches the channel ID.
type ytDlpEntryJSON struct {
	ID        string  `json:"id"`
	Title     string  `json:"title"`
	URL       string  `json:"url"`
	Duration  float64 `json:"duration"`
	ViewCount *int64  `json:"view_count"`
}

// parseVideoMetadata parses a single-video yt-dlp --dump-single-json blob.
// Returns Kind="video" with all available metadata fields populated.
func parseVideoMetadata(jsonData []byte) (engine.YouTubeMetadataOutput, error) {
	var v ytDlpVideoJSON
	if err := json.Unmarshal(jsonData, &v); err != nil {
		return engine.YouTubeMetadataOutput{}, fmt.Errorf("parse video metadata: %w", err)
	}
	return engine.YouTubeMetadataOutput{
		Kind:        "video",
		VideoID:     v.ID,
		Title:       v.Title,
		Channel:     v.Channel,
		ChannelID:   v.ChannelID,
		UploadDate:  v.UploadDate,
		Duration:    int(math.Round(v.Duration)),
		ViewCount:   v.ViewCount,
		LikeCount:   v.LikeCount,
		Description: v.Description,
		Tags:        v.Tags,
		Categories:  v.Categories,
		WebpageURL:  v.WebpageURL,
	}, nil
}

// parsePlaylistMetadata parses a yt-dlp flat-playlist --dump-single-json blob.
// limit <= 0 means no limit — all entries are returned.
// Returns Kind="playlist" with Entries populated.
func parsePlaylistMetadata(jsonData []byte, limit int) (engine.YouTubeMetadataOutput, error) {
	var p ytDlpPlaylistJSON
	if err := json.Unmarshal(jsonData, &p); err != nil {
		return engine.YouTubeMetadataOutput{}, fmt.Errorf("parse playlist metadata: %w", err)
	}
	entries := p.Entries
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	out := engine.YouTubeMetadataOutput{
		Kind:    "playlist",
		Entries: make([]engine.YouTubeMetadataEntry, len(entries)),
	}
	for i, e := range entries {
		out.Entries[i] = engine.YouTubeMetadataEntry{
			ID:        e.ID,
			Title:     e.Title,
			URL:       e.URL,
			Duration:  int(math.Round(e.Duration)),
			ViewCount: e.ViewCount,
		}
	}
	return out, nil
}

// buildYtDlpMetadataArgs assembles the yt-dlp argument slice for a metadata
// fetch.  Notable safety properties:
//
//   - "--" is always inserted immediately before url so that a URL beginning
//     with "-" cannot be misinterpreted as a flag (argument injection guard).
//   - "--playlist-end <limit>" is emitted unconditionally when limit > 0 so that
//     a misdetected channel/playlist cannot trigger an unbounded fetch even when
//     the caller believes it is requesting a single video.
//   - "--ignore-config" is always emitted: yt-dlp reads yt-dlp.conf from its
//     working directory by default, and a config file there could carry
//     --exec or other dangerous flags.
//
// extraArgs (optional) are appended after the base flags and before the "--"
// separator — e.g. outlier_posts passes ["--use-extractors", "tiktok:user"]
// to pin the extractor for its own listings without affecting other callers.
func buildYtDlpMetadataArgs(targetURL string, isListMode bool, limit int, cookies, proxyURL string, extraArgs ...string) []string {
	args := []string{
		"--dump-single-json",
		"--skip-download",
		// yt-dlp aborts with "Requested format is not available" on videos
		// served under a degraded / TV player even under --skip-download.
		// We only need metadata, not the format itself — ignore the error.
		// (Mirrors the same flag in runYtDlpOnce for the transcript path.)
		"--ignore-no-formats-error",
		"--no-warnings",
		"--quiet",
		"--socket-timeout", "10",
		"--ignore-config",
	}
	if isListMode {
		args = append(args, "--flat-playlist")
	}
	// Unconditional: limits an unbounded dump even if kind detection was wrong.
	if limit > 0 {
		args = append(args, "--playlist-end", fmt.Sprintf("%d", limit))
	}
	if cookies != "" {
		args = append(args, "--cookies", cookies)
	}
	// Proxy only when no cookie jar (mirrors runYtDlpOnce logic exactly).
	if proxyURL != "" && cookies == "" {
		args = append(args, "--proxy", proxyURL)
	}
	args = append(args, extraArgs...)
	// "--" ends option parsing; prevents a URL starting with "-" from being
	// interpreted as a yt-dlp flag (end-of-options separator, POSIX §12.2).
	args = append(args, "--", targetURL)
	return args
}

// FetchYouTubeMetadata fetches structured metadata for a YouTube video, playlist,
// or channel without using the YouTube Data API quota.  Uses yt-dlp with the
// same proxy/cookies retry strategy as FetchYouTubeTranscript.
//
// For single-video targets the returned output has Kind="video" and all
// metadata fields populated.  For playlist/channel targets Kind="playlist"
// (or "channel") and Entries is populated with a flat listing up to limit items.
func FetchYouTubeMetadata(ctx context.Context, target string, limit int) (engine.YouTubeMetadataOutput, error) {
	return fetchYouTubeMetadata(ctx, target, limit)
}

// fetchYouTubeShortsMetadata is the outlier_posts-only variant of
// FetchYouTubeMetadata: it pins --use-extractors to youtube:tab so a
// misclassified target can never fall through to a different yt-dlp
// extractor. Kept unexported and separate from FetchYouTubeMetadata so the
// general youtube action=metadata/harvest/transcript callers (which target
// plain videos as well as tabs) are unaffected.
func fetchYouTubeShortsMetadata(ctx context.Context, target string, limit int) (engine.YouTubeMetadataOutput, error) {
	return fetchYouTubeMetadata(ctx, target, limit, "--use-extractors", "youtube:tab")
}

// fetchYouTubeMetadata is the shared implementation behind FetchYouTubeMetadata
// and fetchYouTubeShortsMetadata. extraArgs are forwarded verbatim to
// buildYtDlpMetadataArgs on every proxy attempt.
func fetchYouTubeMetadata(ctx context.Context, target string, limit int, extraArgs ...string) (engine.YouTubeMetadataOutput, error) {
	engine.IncrYouTubeMetadata()

	kind, validatedURL, normErr := normalizeTarget(target)
	if normErr != nil {
		engine.IncrYouTubeMetadataFail()
		return engine.YouTubeMetadataOutput{}, normErr
	}
	isListMode := kind == "playlist" || kind == "channel"

	// Mirror the fetchTranscriptViaYtDlpLang proxy/cookies collapse logic:
	// if cookies are available, every proxy attempt would be an identical direct
	// attempt (cookies override bot-check; rotating proxy IP flags the session as
	// suspicious), so collapse to a single attempt.
	proxies := ytDlpProxyURLs()
	if len(proxies) == 0 {
		proxies = []string{""}
	}
	if resolveYtDlpCookies(ctx) != "" {
		proxies = proxies[:1]
	}

	var lastErr error
	for i, proxyURL := range proxies {
		out, stderrStr, err := runYtDlpMetadataOnce(ctx, validatedURL, isListMode, limit, proxyURL, extraArgs...)
		if err == nil {
			if i > 0 {
				slog.Info("yt-dlp metadata: recovered on retry",
					slog.String("target", target), slog.Int("attempt", i+1))
			}
			engine.IncrYouTubeMetadataOk()
			return out, nil
		}
		lastErr = err
		if !isYtDlpBotBlocked(stderrStr) {
			// Not a bot-block — proxy rotation will not help (network error,
			// unsupported URL, etc.). Return immediately.
			engine.IncrYouTubeMetadataFail()
			slog.Warn("yt-dlp metadata: non-bot error, not retrying",
				slog.String("target", target), slog.Any("err", err))
			return engine.YouTubeMetadataOutput{}, err
		}
		slog.Warn("yt-dlp metadata: bot-detected, retrying with fresh proxy IP",
			slog.String("target", target),
			slog.Int("attempt", i+1),
			slog.Int("of", len(proxies)))
	}
	engine.IncrYouTubeMetadataFail()
	if lastErr == nil {
		lastErr = fmt.Errorf("all yt-dlp proxy attempts bot-blocked for %s", target)
	}
	return engine.YouTubeMetadataOutput{}, lastErr
}

// execYtDlpFn runs yt-dlp with the given argv and captures stdout/stderr into
// separate buffers. Extracted as a package-level seam so tests can fake
// yt-dlp execution (success, bot-block stderr, not-found stderr, timeout)
// without spawning a real process. Pure refactor of the body previously
// inlined in runYtDlpMetadataOnce — no behaviour change.
var execYtDlpFn = func(ctx context.Context, args []string) (stdout []byte, stderr string, err error) {
	cmd := exec.CommandContext(ctx, "yt-dlp", args...) //nolint:gosec // argv built server-side from validated handles/URLs; "--" precedes the target
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	err = cmd.Run()
	return stdoutBuf.Bytes(), stderrBuf.String(), err
}

// runYtDlpMetadataOnce runs a single yt-dlp --dump-single-json invocation and
// parses the result.  Returns (output, stderr_string, error).
//
// Unlike the transcript path (which writes subtitle files to tmp), metadata is
// emitted to stdout by --dump-single-json.  We capture stdout and stderr into
// separate buffers so that JSON parsing sees only clean JSON (no mixed stderr).
func runYtDlpMetadataOnce(
	ctx context.Context,
	url string,
	isListMode bool,
	limit int,
	proxyURL string,
	extraArgs ...string,
) (engine.YouTubeMetadataOutput, string, error) {
	cookies := resolveYtDlpCookies(ctx)
	args := buildYtDlpMetadataArgs(url, isListMode, limit, cookies, proxyURL, extraArgs...)

	stdoutBytes, stderrStr, err := execYtDlpFn(ctx, args)
	if err != nil {
		return engine.YouTubeMetadataOutput{}, stderrStr,
			fmt.Errorf("yt-dlp metadata failed for %s: %w (stderr: %s)", url, err, stderrStr)
	}

	// Discriminate by the _type field in the JSON output.
	// yt-dlp emits _type="playlist" for flat-playlist runs and omits or sets
	// _type="" for single-video invocations.
	var typeProbe struct {
		Type string `json:"_type"`
	}
	if err := json.Unmarshal(stdoutBytes, &typeProbe); err != nil {
		return engine.YouTubeMetadataOutput{}, stderrStr,
			fmt.Errorf("yt-dlp metadata: invalid JSON from %s: %w", url, err)
	}

	if typeProbe.Type == "playlist" {
		out, err := parsePlaylistMetadata(stdoutBytes, limit)
		if err != nil {
			return engine.YouTubeMetadataOutput{}, stderrStr, err
		}
		return out, stderrStr, nil
	}

	out, err := parseVideoMetadata(stdoutBytes)
	if err != nil {
		return engine.YouTubeMetadataOutput{}, stderrStr, err
	}
	return out, stderrStr, nil
}
