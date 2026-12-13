package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-engine/text"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// YouTube transcript fetching.
// Primary:  /next → engagement panel → /get_transcript  (works from datacenter IPs)
// Fallback: ANDROID Innertube /player → captionTracks   (works from non-blocked IPs)

const (
	ytTimedTextBodyLimit = 512 * 1024      // 512KB max for timedtext XML response
	ytWatchPageBodyLimit = 6 * 1024 * 1024 // 6MB max for watch page HTML
)

// getTranscriptRE extracts the continuation token from a raw /next JSON response.
var getTranscriptRE = regexp.MustCompile(`"getTranscriptEndpoint":\{"params":"([^"]+)"`)

func extractTranscriptToken(data []byte) (string, error) {
	if m := getTranscriptRE.FindSubmatch(data); len(m) >= 2 {
		// The params value in the /next JSON response is URL-encoded.
		// /get_transcript expects the decoded (raw base64) form.
		decoded, err := url.QueryUnescape(string(m[1]))
		if err != nil {
			return string(m[1]), nil
		}
		return decoded, nil
	}
	return "", errors.New("getTranscriptEndpoint not found in engagement panels")
}

// parseTranscriptSegments extracts plain text from a /get_transcript JSON response.
func parseTranscriptSegments(resp ytGetTranscriptResp) string {
	var sb strings.Builder
	for _, action := range resp.Actions {
		if action.UpdateEngagementPanelAction == nil {
			continue
		}
		segs := action.UpdateEngagementPanelAction.Content.
			TranscriptRenderer.Content.
			TranscriptSearchPanelRenderer.Body.
			TranscriptSegmentListRenderer.InitialSegments
		for _, seg := range segs {
			if seg.TranscriptSegmentRenderer == nil {
				continue
			}
			for _, run := range seg.TranscriptSegmentRenderer.Snippet.Runs {
				if run.Text != "" {
					if sb.Len() > 0 {
						sb.WriteByte(' ')
					}
					sb.WriteString(run.Text)
				}
			}
		}
	}
	return sb.String()
}

// fetchTranscriptViaEngagementPanel fetches a transcript via:
//  1. POST /next → get engagementPanels containing transcript continuation token
//  2. POST /get_transcript with the token → JSON segments
//
// This approach works from datacenter IPs where /player returns LOGIN_REQUIRED.
func fetchTranscriptViaEngagementPanel(ctx context.Context, videoID string) (string, error) {
	visitorData := generateVisitorData()

	nextData, err := postInnerTubeWEB(ctx, ytNextURL, map[string]any{
		"videoId": videoID,
		"context": ytWebContext(visitorData),
	}, visitorData)
	if err != nil {
		return "", fmt.Errorf("/next: %w", err)
	}

	token, err := extractTranscriptToken(nextData)
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}

	transcriptData, err := postInnerTubeWEB(ctx, ytGetTranscriptURL, map[string]any{
		"params": token,
		"context": map[string]any{
			"client": ytWebClientCtx{
				ClientName:    "WEB",
				ClientVersion: ytWebVersion,
				VisitorData:   visitorData,
				Hl:            "en",
				Gl:            "US",
			},
		},
	}, visitorData)
	if err != nil {
		return "", fmt.Errorf("/get_transcript: %w", err)
	}

	var transcriptResp ytGetTranscriptResp
	if err := json.Unmarshal(transcriptData, &transcriptResp); err != nil {
		return "", fmt.Errorf("decode transcript: %w", err)
	}

	text := parseTranscriptSegments(transcriptResp)
	if text == "" {
		return "", errors.New("empty transcript segments")
	}
	return text, nil
}

// needsPoToken reports whether a caption track URL requires a PoToken (browser-only).
// Tracks with &exp=xpe cannot be fetched server-side.
func needsPoToken(baseURL string) bool {
	return strings.Contains(baseURL, "&exp=xpe")
}

// pickBestTrack selects the best usable caption track for the given language preferences.
// Skips tracks that require PoToken — those only work in a browser.
func pickBestTrack(tracks []captionTrack, langs []string) (captionTrack, bool) {
	usable := make([]captionTrack, 0, len(tracks))
	for _, t := range tracks {
		if !needsPoToken(t.BaseURL) {
			usable = append(usable, t)
		}
	}
	if len(usable) == 0 {
		return tracks[0], false
	}
	// 1. Manual track in preferred language
	for _, lang := range langs {
		for _, t := range usable {
			if t.LanguageCode == lang && t.Kind != "asr" {
				return t, true
			}
		}
	}
	// 2. Auto-generated track in preferred language
	for _, lang := range langs {
		for _, t := range usable {
			if t.LanguageCode == lang {
				return t, true
			}
		}
	}
	// 3. Any English track
	for _, t := range usable {
		if strings.HasPrefix(t.LanguageCode, "en") {
			return t, true
		}
	}
	return usable[0], true
}

// fetchTimedText fetches and parses a YouTube timedtext XML caption URL.
func fetchTimedText(ctx context.Context, baseURL string) (string, error) {
	body, err := engine.ProxyRequest(ctx, http.MethodGet, baseURL, map[string]string{
		"User-Agent": engine.UserAgentBot,
	}, nil)
	if err != nil {
		return "", fmt.Errorf("fetch timedtext: %w", err)
	}

	var tt ytTimedText
	if err := xml.Unmarshal(body, &tt); err != nil {
		return "", fmt.Errorf("parse timedtext XML: %w", err)
	}

	var sb strings.Builder
	for _, line := range tt.Lines {
		text := text.CleanHTML(line.Text)
		if text != "" {
			if sb.Len() > 0 {
				sb.WriteByte(' ')
			}
			sb.WriteString(text)
		}
	}
	return sb.String(), nil
}

// fetchTranscriptViaPlayer uses the ANDROID Innertube /player endpoint.
// Works from non-blocked (residential/cloud) IP addresses.
func fetchTranscriptViaPlayer(ctx context.Context, videoID string, langs []string) (string, error) {
	reqBody, err := json.Marshal(innertubeReq{
		VideoID: videoID,
		Context: innertubeCtx{
			Client: innertubeClient{
				ClientName:        "ANDROID",
				ClientVersion:     ytAndroidVersion,
				AndroidSdkVersion: 30,
				Hl:                "en",
				Gl:                "US",
			},
		},
		RacyCheckOk:    true,
		ContentCheckOk: true,
	})
	if err != nil {
		return "", err
	}

	data, err := engine.ProxyRequest(ctx, http.MethodPost, ytInnertubeURL+"?prettyPrint=false", map[string]string{
		"Content-Type":             "application/json",
		"User-Agent":               ytAndroidUA,
		"X-Youtube-Client-Name":    "3",
		"X-Youtube-Client-Version": ytAndroidVersion,
	}, bytes.NewReader(reqBody))
	if err != nil {
		return "", fmt.Errorf("android innertube: %w", err)
	}

	var playerResp innertubePlayerResp
	if err := json.Unmarshal(data, &playerResp); err != nil {
		return "", fmt.Errorf("decode player: %w", err)
	}
	if playerResp.Captions == nil {
		reason := ""
		if playerResp.PlayabilityStatus != nil {
			reason = playerResp.PlayabilityStatus.Reason
		}
		if reason != "" {
			return "", fmt.Errorf("captions unavailable: %s", reason)
		}
		return "", errors.New("no captions in player response")
	}
	tracks := playerResp.Captions.PlayerCaptionsTracklistRenderer.CaptionTracks
	if len(tracks) == 0 {
		return "", errors.New("no caption tracks")
	}
	track, ok := pickBestTrack(tracks, langs)
	if !ok {
		return "", errors.New("all caption tracks require PoToken")
	}
	return fetchTimedText(ctx, track.BaseURL)
}

// ytInitialPlayerResponseMarker marks the start of the player response JSON in watch page HTML.
const ytInitialPlayerResponseMarker = "ytInitialPlayerResponse = "

// fetchTranscriptViaPageScrape scrapes the YouTube watch page HTML and extracts
// the caption track XML URL from ytInitialPlayerResponse. Works from any IP.
func fetchTranscriptViaPageScrape(ctx context.Context, videoID string, langs []string) (string, error) {
	watchURL := "https://www.youtube.com/watch?v=" + videoID

	body, err := engine.ProxyRequest(ctx, http.MethodGet, watchURL, map[string]string{
		ytUserAgentHeader: fetch.RandomUserAgent(),
		"Accept-Language": "en-US,en;q=0.9",
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
	}, nil)
	if err != nil {
		return "", fmt.Errorf("watch page: %w", err)
	}

	// Extract ytInitialPlayerResponse JSON
	idx := strings.Index(string(body), ytInitialPlayerResponseMarker)
	if idx < 0 {
		return "", errors.New("ytInitialPlayerResponse not found in watch page")
	}
	jsonData := extractJSON(body[idx+len(ytInitialPlayerResponseMarker):])
	if jsonData == nil {
		return "", errors.New("failed to extract ytInitialPlayerResponse JSON")
	}

	// Parse captions from player response
	var playerResp innertubePlayerResp
	if err := json.Unmarshal(jsonData, &playerResp); err != nil {
		return "", fmt.Errorf("decode ytInitialPlayerResponse: %w", err)
	}
	if playerResp.Captions == nil {
		return "", errors.New("no captions in ytInitialPlayerResponse")
	}
	tracks := playerResp.Captions.PlayerCaptionsTracklistRenderer.CaptionTracks
	if len(tracks) == 0 {
		return "", errors.New("no caption tracks in watch page")
	}
	track, ok := pickBestTrack(tracks, langs)
	if !ok {
		return "", errors.New("all tracks require PoToken")
	}
	return fetchTimedText(ctx, track.BaseURL)
}

// fetchTranscriptViaYtDlp uses yt-dlp CLI to download subtitles.
// Most reliable method — handles PoToken, geo-restrictions, and anti-bot measures.

// ytDlpProxyMaxAttempts is how many times we retry yt-dlp on bot-detection.
// Each attempt opens a new connection to the Webshare rotating gateway, which
// assigns a fresh residential IP from the US pool — so retries surface a
// different exit IP without changing country.
const ytDlpProxyMaxAttempts = 3

// buildYtDlpProxy returns a single Webshare US-rotate proxy URL.
// Retained for code paths (e.g. tests) that only need one value.
func buildYtDlpProxy() string {
	urls := ytDlpProxyURLs()
	if len(urls) == 0 {
		return ""
	}
	return urls[0]
}

// ytDlpProxyURLs returns ytDlpProxyMaxAttempts copies of the same US-rotate
// URL. The rotating gateway assigns a new residential IP per connection, so
// calling the URL multiple times is equivalent to holding multiple proxies.
// Returns nil if the Webshare username or password is not configured.
func ytDlpProxyURLs() []string {
	creds := engine.ReadWebshareRotatingCredentials()
	if !creds.Complete() {
		return nil
	}
	url := fmt.Sprintf("http://%s-US-rotate:%s@p.webshare.io:80", creds.Username, creds.Password)
	urls := make([]string, ytDlpProxyMaxAttempts)
	for i := range urls {
		urls[i] = url
	}
	return urls
}

// ytCookieFetcherFn is a test seam — production points at the lazy singleton.
// Tests substitute it to avoid network + env pollution.
var ytCookieFetcherFn = func(ctx context.Context) (string, error) {
	return DefaultYTCookieFetcher().Path(ctx)
}

// resolveYtDlpCookies returns a path to a Netscape cookies file that yt-dlp
// can use. Preference order:
//  1. account service HTTP endpoint (YT_COOKIES_URL) via the cached fetcher.
//  2. Local file at YTDLP_COOKIES_FILE env var (legacy fallback).
//  3. No cookies ("") — caller skips the --cookies arg.
//
// Errors from the HTTP fetcher are logged (slog.Debug) and fall through to
// the env fallback, not surfaced — transcript fetch should never fail only
// because cookies aren't provisioned.
func resolveYtDlpCookies(ctx context.Context) string {
	if path, err := ytCookieFetcherFn(ctx); err == nil && path != "" {
		return path
	} else if err != nil {
		slog.Debug("yt-cookies: HTTP fetch failed, falling back to env", slog.Any("err", err))
	}
	path := os.Getenv("YTDLP_COOKIES_FILE")
	if path == "" {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() == 0 {
		return ""
	}
	return path
}

// isYtDlpBotBlocked returns true when yt-dlp output contains YouTube's
// sign-in / bot-check markers that signal the current proxy IP is rate-limited.
// The caller should retry with a different proxy in this case.
func isYtDlpBotBlocked(out string) bool {
	lower := strings.ToLower(out)
	return strings.Contains(lower, "sign in to confirm") ||
		strings.Contains(lower, "confirm you") && strings.Contains(lower, "not a bot") ||
		strings.Contains(lower, "http error 429")
}

// ytDlpLangRetryDelay is the pause between sequential --sub-lang attempts.
// YouTube rate-limits rapid-fire subtitle requests with HTTP 429 when a single
// yt-dlp invocation asks for multiple languages (e.g. "ru,en"). Splitting into
// separate calls with a short pause avoids the limit.
const ytDlpLangRetryDelay = 500 * time.Millisecond

func buildYtDlpLangList(langs []string) []string {
	seen := make(map[string]bool)
	var result []string
	for _, l := range langs {
		if l != "" && !seen[l] {
			result = append(result, l)
			seen[l] = true
		}
	}
	if !seen["en"] {
		result = append(result, "en")
	}
	return result
}

func fetchTranscriptViaYtDlp(ctx context.Context, videoID string, langs []string) (string, error) {
	allLangs := buildYtDlpLangList(langs)
	var lastErr error
	for i, lang := range allLangs {
		if i > 0 {
			select {
			case <-time.After(ytDlpLangRetryDelay):
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		text, err := fetchTranscriptViaYtDlpLang(ctx, videoID, lang)
		if err == nil && text != "" {
			return text, nil
		}
		lastErr = err
		slog.Debug("yt-dlp: lang attempt failed",
			slog.String("id", videoID), slog.String("lang", lang), slog.Any("err", err))
	}
	if lastErr == nil {
		lastErr = errors.New("no usable subtitles")
	}
	return "", lastErr
}

// fetchTranscriptViaYtDlpLang fetches subtitles for a single language.
// On bot-detection errors ("Sign in to confirm…"/HTTP 429), retries with
// each Webshare country proxy before giving up. Socket timeout caps each
// yt-dlp network wait so a blocked IP can't hang the pipeline for 20+ seconds.
func fetchTranscriptViaYtDlpLang(ctx context.Context, videoID, lang string) (string, error) {
	proxies := ytDlpProxyURLs()
	if len(proxies) == 0 {
		// No proxy configured — single direct attempt.
		proxies = []string{""}
	}
	// An authenticated cookie jar makes runYtDlpOnce drop the proxy, so every
	// iteration would be an identical direct attempt and proxy rotation can't
	// help — collapse to a single attempt. (resolveYtDlpCookies caches its
	// result, so this extra call is cheap.)
	if resolveYtDlpCookies(ctx) != "" {
		proxies = proxies[:1]
	}

	var lastErr error
	for i, proxyURL := range proxies {
		text, out, err := runYtDlpOnce(ctx, videoID, lang, proxyURL)
		if err == nil && text != "" {
			if i > 0 {
				slog.Info("yt-dlp: recovered on retry",
					slog.String("id", videoID), slog.String("lang", lang),
					slog.Int("attempt", i+1))
			}
			return text, nil
		}
		lastErr = err
		if !isYtDlpBotBlocked(out) {
			// Not a bot-block — proxy rotation won't help (missing subs, network
			// error, etc.). Return early to let the caller try the next lang.
			return "", err
		}
		slog.Warn("yt-dlp: bot-detected, retrying with fresh proxy IP",
			slog.String("id", videoID), slog.String("lang", lang),
			slog.Int("attempt", i+1), slog.Int("of", len(proxies)))
	}
	if lastErr == nil {
		lastErr = errors.New("all yt-dlp proxy attempts bot-blocked")
	}
	return "", lastErr
}

// runYtDlpOnce runs a single yt-dlp invocation. Returns (text, raw_output, err).
// The raw output is surfaced so the caller can inspect it for bot-detection.
func runYtDlpOnce(ctx context.Context, videoID, lang, proxyURL string) (string, string, error) {
	tmpBase := filepath.Join(os.TempDir(), fmt.Sprintf("yt_transcript_%s_%s", videoID, lang))
	defer func() {
		matches, _ := filepath.Glob(tmpBase + "*")
		for _, m := range matches {
			os.Remove(m)
		}
	}()

	args := []string{
		"--skip-download",
		"--write-auto-sub",
		"--write-sub",
		"--sub-lang", lang,
		"--sub-format", "vtt",
		// Subtitle-only extraction: the tv/downgraded player often exposes no
		// video formats, which makes yt-dlp abort with "Requested format is not
		// available" even under --skip-download. Ignore it so subs still download.
		"--ignore-no-formats-error",
		"--no-warnings",
		"--quiet",
		"--socket-timeout", "10",
		"-o", tmpBase,
	}
	cookies := resolveYtDlpCookies(ctx)
	if cookies != "" {
		args = append(args, "--cookies", cookies)
	}
	// An authenticated cookie jar clears YouTube's bot-check directly (verified
	// from datacenter IPs). The Webshare rotating proxy
	// then HURTS: each attempt exits a different residential IP, which the
	// authenticated session flags as suspicious ("Sign in to confirm you're not
	// a bot"). Use the proxy only as a fallback when we have no cookies.
	if proxyURL != "" && cookies == "" {
		args = append(args, "--proxy", proxyURL)
	}
	args = append(args, "https://www.youtube.com/watch?v="+videoID)

	cmd := exec.CommandContext(ctx, "yt-dlp", args...)
	out, err := cmd.CombinedOutput()
	outStr := string(out)
	if err != nil {
		return "", outStr, fmt.Errorf("yt-dlp failed for %s: %w (output: %s)", lang, err, outStr)
	}

	matches, _ := filepath.Glob(tmpBase + ".*.vtt")
	if len(matches) == 0 {
		return "", outStr, fmt.Errorf("yt-dlp produced no subtitle files for %s", lang)
	}

	data, err := os.ReadFile(matches[0])
	if err != nil {
		return "", outStr, fmt.Errorf("read vtt: %w", err)
	}

	text := parseVTT(string(data))
	if text == "" {
		return "", outStr, errors.New("empty transcript after VTT parsing")
	}
	slog.Info("youtube: yt-dlp transcript fetched",
		slog.String("id", videoID),
		slog.String("lang", lang),
		slog.Int("text_len", len(text)))
	return text, outStr, nil
}

var vttTagRe = regexp.MustCompile(`<[^>]+>`)

// parseVTT extracts plain text from WebVTT content, removing timestamps,
// formatting tags, and duplicate lines.
func parseVTT(content string) string {
	lines := strings.Split(content, "\n")
	seen := make(map[string]bool)
	var result []string

	for _, line := range lines {
		line = strings.TrimSpace(line)
		// Skip VTT header, timestamps, and empty lines
		if line == "" || line == "WEBVTT" || strings.Contains(line, "-->") ||
			strings.HasPrefix(line, "Kind:") || strings.HasPrefix(line, "Language:") ||
			strings.HasPrefix(line, "NOTE") {
			continue
		}
		// Strip VTT formatting tags like <00:00:19.039><c> text</c>
		cleaned := vttTagRe.ReplaceAllString(line, "")
		cleaned = strings.TrimSpace(cleaned)
		if cleaned == "" || seen[cleaned] {
			continue
		}
		seen[cleaned] = true
		result = append(result, cleaned)
	}
	return strings.Join(result, " ")
}

// minUsefulTranscriptLen guards against "empty but no-error" fallback short-circuits.
// Must be ≥ engine.ChunkerConfig.MinChunkSize (150) — content shorter than that
// is dropped by the chunker downstream, so treating it as success would silently
// starve the pipeline while marking the fallback as OK.
const minUsefulTranscriptLen = 150

// FetchYouTubeTranscript fetches the transcript for a YouTube video.
// Fallback order: yt-dlp (primary) → page scrape → engagement panel → ANDROID /player (legacy).
// A fallback is considered successful only when it delivers a transcript of at
// least minUsefulTranscriptLen characters. Empty/short results fall through to
// the next layer rather than silently starving the downstream chunker.
func FetchYouTubeTranscript(ctx context.Context, videoID string, langs []string) (string, error) {
	engine.IncrYouTubeTranscript()

	isUseful := func(s string) bool {
		return len(strings.TrimSpace(s)) >= minUsefulTranscriptLen
	}

	// Primary: yt-dlp (most reliable, handles PoToken and anti-bot)
	if text, err := fetchTranscriptViaYtDlp(ctx, videoID, langs); err == nil && isUseful(text) {
		engine.IncrTranscriptYtDlpOk()
		return text, nil
	} else {
		engine.IncrTranscriptYtDlpFail()
		slog.Warn("youtube: yt-dlp failed or too short, trying page scrape",
			slog.String("id", videoID), slog.Int("len", len(text)), slog.Any("err", err))
	}

	if text, err := fetchTranscriptViaPageScrape(ctx, videoID, langs); err == nil && isUseful(text) {
		engine.IncrTranscriptScrapeOk()
		return text, nil
	} else {
		engine.IncrTranscriptScrapeFail()
		slog.Warn("youtube: page scrape failed or too short, trying engagement panel",
			slog.String("id", videoID), slog.Int("len", len(text)), slog.Any("err", err))
	}

	if text, err := fetchTranscriptViaEngagementPanel(ctx, videoID); err == nil && isUseful(text) {
		engine.IncrTranscriptEngagementOk()
		return text, nil
	} else {
		engine.IncrTranscriptEngagementFail()
		slog.Warn("youtube: engagement panel failed or too short, trying player",
			slog.String("id", videoID), slog.Int("len", len(text)), slog.Any("err", err))
	}

	text, err := fetchTranscriptViaPlayer(ctx, videoID, langs)
	if err != nil || !isUseful(text) {
		engine.IncrTranscriptPlayerFail()
		if err == nil {
			err = fmt.Errorf("player returned short transcript (%d chars)", len(text))
		}
		return "", err
	}
	engine.IncrTranscriptPlayerOk()
	return text, nil
}
