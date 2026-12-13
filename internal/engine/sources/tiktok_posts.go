package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// tiktokHandleRE validates a canonical (lowercased, "@" stripped) TikTok
// handle. Anchored on both ends: MatchString on an unanchored pattern would
// accept a match ANYWHERE in the string, so a string like "-o/tmp/x" would
// wrongly pass because "tmp" alone matches the character class.
var tiktokHandleRE = regexp.MustCompile(`^[a-z0-9._]{2,24}$`)

// tiktokNotFoundMarker is the yt-dlp stderr substring seen both for a
// genuinely missing TikTok user AND for a bot-blocked/challenged fetch
// (yt-dlp's tiktok:user extractor's page fetches are fatal=False — see
// classifyTikTokNotFoundMarker for the positive-evidence check this marker
// alone is not sufficient for). Captured with --quiet --no-warnings (the
// production argv) to confirm it survives quiet mode.
const tiktokNotFoundMarker = "Unable to extract secondary user ID"

// tiktokUserDetailMaxBody caps the profile-page read. Real captured pages
// run ~370KB; this leaves ample headroom without risking an unbounded read.
const tiktokUserDetailMaxBody = 2 * 1024 * 1024

// tiktokUserDetailStatusRE extracts webapp.user-detail's statusCode/statusMsg
// from a TikTok profile page's embedded __UNIVERSAL_DATA_FOR_REHYDRATION__
// JSON blob.
var tiktokUserDetailStatusRE = regexp.MustCompile(`"webapp\.user-detail":\{"statusCode":(-?\d+),"statusMsg":"([^"]*)"`)

// tiktokExistingUserMarker is how a live, existing profile's
// webapp.user-detail blob opens (captured 2026-09-29 from @zachking and
// @khaby.lame): straight into userInfo, with no statusCode field.
var tiktokExistingUserMarker = []byte(`"webapp.user-detail":{"userInfo":{"user":`)

// tiktokProfilePageFn fetches the raw HTML of a TikTok profile page.
// Overridable in tests so no test hits the network.
var tiktokProfilePageFn = fetchTikTokProfilePage

// fetchTikTokProfilePage does a plain HTTPS GET of a TikTok profile page (no
// impersonation needed — TikTok serves the same embedded JSON to a bare
// desktop Chrome UA), capped at tiktokUserDetailMaxBody bytes.
func fetchTikTokProfilePage(ctx context.Context, canon string) ([]byte, error) {
	profileURL := "https://www.tiktok.com/@" + canon
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, profileURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", engine.UserAgentChrome)
	resp, err := engine.HTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tiktok profile page %s: HTTP %d", profileURL, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, tiktokUserDetailMaxBody))
}

// parseTikTokUserDetailStatus extracts webapp.user-detail's statusCode and
// statusMsg from a TikTok profile page body. ok=false means the blob was not
// found at all (page shape changed, or not a TikTok page) — never treat that
// as either a hit or a miss.
func parseTikTokUserDetailStatus(body []byte) (code int, msg string, ok bool) {
	m := tiktokUserDetailStatusRE.FindSubmatch(body)
	if m == nil {
		return 0, "", false
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return 0, "", false
	}
	return n, string(m[2]), true
}

// TikTok webapp.user-detail statusCode values. Only these two mean the
// account is actually gone; every other non-zero code (confirmed live,
// 2026-09-29: existing profiles carry NO statusCode field at all — the
// pattern only matches a genuinely error-shaped response) gets its own
// plain-error message rather than being lumped into a generic "blocking"
// guess.
const (
	tiktokStatusUserNotExist = 10202
	tiktokStatusUserBanned   = 10221
	tiktokStatusPrivate      = 10222
)

// classifyTikTokNotFoundMarker turns yt-dlp's ambiguous "secondary user ID"
// stderr marker into a definitive verdict by fetching TikTok's own profile
// page directly and reading webapp.user-detail's statusCode:
//
//   - statusCode 10202 ("user not exist") or 10221 ("user banned") ->
//     genuinely gone: wrap engine.ErrAccountNotFound, with statusMsg when
//     present and the numeric statusCode otherwise.
//   - statusCode 10222 -> the account exists but is private: a plain error,
//     never the not_found sentinel (the account isn't gone, it's gated).
//   - any other non-zero statusCode -> a plain error naming the code, so an
//     unrecognised TikTok error surface is visible rather than silently
//     folded into the generic "may be blocking" guess.
//   - the probe fails, the blob is missing, or no statusCode field is
//     present at all (confirmed live: this is the shape of an EXISTING,
//     unblocked profile page) -> the yt-dlp failure was NOT confirmed
//     absence (most likely the box got blocked/challenged): a plain error.
func classifyTikTokNotFoundMarker(ctx context.Context, handle string) error {
	body, err := tiktokProfilePageFn(ctx, handle)
	if err != nil {
		return fmt.Errorf("tiktok @%s: TikTok returned no user data (upstream may be blocking): %w", handle, err)
	}
	code, msg, ok := parseTikTokUserDetailStatus(body)
	if !ok || code == 0 {
		// A live profile page opens straight into userInfo (captured
		// 2026-09-29): the account exists, only yt-dlp's listing was refused.
		if bytes.Contains(body, tiktokExistingUserMarker) {
			return fmt.Errorf("tiktok @%s: account exists, but the post listing was refused (upstream may be blocking)", handle)
		}
		return fmt.Errorf("tiktok @%s: TikTok returned no user data (upstream may be blocking)", handle)
	}
	// msg (TikTok's statusMsg) is untrusted third-party text — sanitised
	// centrally by firstErrorLine (tool_outlier_posts.go) before it reaches
	// OutlierAccountResult.Error, the same choke point every other adapter
	// error passes through. Not sanitised here: this package has no
	// dependency on the main package's caption sanitiser.
	switch code {
	case tiktokStatusUserNotExist, tiktokStatusUserBanned:
		if msg == "" {
			return fmt.Errorf("tiktok user @%s: TikTok statusCode %d: %w", handle, code, engine.ErrAccountNotFound)
		}
		return fmt.Errorf("tiktok user @%s: %s: %w", handle, msg, engine.ErrAccountNotFound)
	case tiktokStatusPrivate:
		return fmt.Errorf("tiktok user @%s: TikTok account is private", handle)
	default:
		return fmt.Errorf("tiktok user @%s: TikTok statusCode %d: %s", handle, code, msg)
	}
}

// CanonTikTokHandle normalises a caller-supplied TikTok handle (with or
// without a leading "@") to lowercase and validates it against
// tiktokHandleRE. Returns an error for anything that isn't a plausible
// TikTok username — this is the ONLY validation outlier_posts performs
// before building a yt-dlp target URL from the handle.
func CanonTikTokHandle(raw string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "@")))
	if !tiktokHandleRE.MatchString(h) {
		return "", fmt.Errorf("invalid tiktok handle %q", raw)
	}
	return h, nil
}

// tiktokFlatJSON is the yt-dlp --flat-playlist --dump-single-json shape for
// a TikTok user's video listing.
type tiktokFlatJSON struct {
	Entries []tiktokEntryJSON `json:"entries"`
}

// tiktokEntryJSON is one TikTok video entry. Metrics are pointers: a missing
// field must decode as nil, never a false 0, so it is correctly excluded
// from ScoreAccount's median baseline instead of silently dragging it down.
// formats/http_headers (signed CDN URLs) are intentionally not mapped.
type tiktokEntryJSON struct {
	ID           string   `json:"id"`
	URL          string   `json:"url"`
	Description  string   `json:"description"`
	Timestamp    *int64   `json:"timestamp"`
	Duration     *float64 `json:"duration"`
	ViewCount    *int64   `json:"view_count"`
	LikeCount    *int64   `json:"like_count"`
	CommentCount *int64   `json:"comment_count"`
	RepostCount  *int64   `json:"repost_count"`
	SaveCount    *int64   `json:"save_count"`
}

// FetchTikTokPosts lists a TikTok account's recent public videos via yt-dlp's
// flat-playlist mode (no per-video enrichment call — TikTok's flat listing
// already carries every metric outlier_posts needs, and yt-dlp's -j per-video
// call returns the same rounded numbers).
//
// handle must already be canonical (CanonTikTokHandle output) — this function
// does not re-validate it.
func FetchTikTokPosts(ctx context.Context, handle string, n int) (engine.PostListing, error) {
	profileURL := "https://www.tiktok.com/@" + handle
	args := buildYtDlpMetadataArgs(profileURL, true, n, "", "", "--use-extractors", "tiktok:user")

	stdout, stderr, err := execYtDlpFn(ctx, args)
	if err != nil {
		if strings.Contains(stderr, tiktokNotFoundMarker) {
			return engine.PostListing{}, classifyTikTokNotFoundMarker(ctx, handle)
		}
		return engine.PostListing{}, fmt.Errorf("yt-dlp tiktok listing for @%s: %w (stderr: %s)", handle, err, stderr)
	}

	var parsed tiktokFlatJSON
	if jsonErr := json.Unmarshal(stdout, &parsed); jsonErr != nil {
		return engine.PostListing{}, fmt.Errorf("tiktok @%s: invalid yt-dlp JSON: %w", handle, jsonErr)
	}

	posts := make([]engine.ShortPost, len(parsed.Entries))
	for i, e := range parsed.Entries {
		posts[i] = tiktokEntryToShortPost(e)
	}
	// Sort by publish time descending — flat-playlist order is not
	// contractually guaranteed to be chronological.
	sort.SliceStable(posts, func(i, j int) bool {
		return posts[i].PublishedAt.After(posts[j].PublishedAt)
	})

	return engine.PostListing{
		Posts:      posts,
		ProfileURL: profileURL,
		Metric:     engine.MetricViews,
	}, nil
}

func tiktokEntryToShortPost(e tiktokEntryJSON) engine.ShortPost {
	sp := engine.ShortPost{
		ID:       e.ID,
		URL:      e.URL,
		Value:    e.ViewCount,
		Likes:    e.LikeCount,
		Comments: e.CommentCount,
		Shares:   e.RepostCount,
		Saves:    e.SaveCount,
		Caption:  e.Description,
	}
	if e.Timestamp != nil {
		sp.PublishedAt = time.Unix(*e.Timestamp, 0).UTC()
	}
	if e.Duration != nil {
		d := int(math.Round(*e.Duration))
		sp.DurationS = &d
	}
	return sp
}
