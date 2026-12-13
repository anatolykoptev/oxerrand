package sources

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// --- CanonYouTubeShortsHandle ---

func TestCanonYouTubeShortsHandle_AcceptsValid(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"@MrBeast", "@mrbeast"}, // handles fold to lowercase for dedupe (T10b)
		{"UCX6OQ3DkcsbYNE6H8uQQuVA", "UCX6OQ3DkcsbYNE6H8uQQuVA"},
	}
	for _, tc := range cases {
		got, err := CanonYouTubeShortsHandle(tc.input)
		if err != nil {
			t.Fatalf("CanonYouTubeShortsHandle(%q): unexpected error: %v", tc.input, err)
		}
		if got != tc.want {
			t.Errorf("CanonYouTubeShortsHandle(%q): got %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestCanonYouTubeShortsHandle_Rejects(t *testing.T) {
	cases := []string{
		"-o/tmp/x",
		"https://evil.com/@x",
		"UC12345", // too short for a real channel id
		strings.Repeat("a", 40),
	}
	for _, tc := range cases {
		if _, err := CanonYouTubeShortsHandle(tc); err == nil {
			t.Errorf("CanonYouTubeShortsHandle(%q): expected rejection, got nil", tc)
		}
	}
}

// --- T10: a UC... channel id must reach yt-dlp with its original case ---
//
// RED mutation: lowercase the return value in CanonYouTubeShortsHandle.
func TestCanonYouTubeShortsHandle_PreservesChannelIDCase(t *testing.T) {
	const id = "UCX6OQ3DkcsbYNE6H8uQQuVA"
	got, err := CanonYouTubeShortsHandle(id)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != id {
		t.Errorf("case was altered: got %q, want %q unchanged", got, id)
	}
}

// --- T8: the shorts tab URL must be built, never the bare handle (-> /videos, long-form) ---
//
// RED mutation: build the URL from the bare "@abcd" (or drop "/shorts").
func TestFetchYouTubeShortsPosts_BuildsShortsTabURL(t *testing.T) {
	server := newVideosListFakeServer(t, nil, http.StatusOK)
	defer server.Close()
	origBase := ytDataAPIBase
	ytDataAPIBase = server.URL
	defer func() { ytDataAPIBase = origBase }()

	origExec := execYtDlpFn
	defer func() { execYtDlpFn = origExec }()

	var gotArgs []string
	execYtDlpFn = func(_ context.Context, args []string) ([]byte, string, error) {
		gotArgs = args
		return []byte(`{"_type":"playlist","entries":[]}`), "", nil
	}

	origKey := engine.Cfg.YouTubeAPIKey
	engine.Cfg.YouTubeAPIKey = "test-key"
	defer func() { engine.Cfg.YouTubeAPIKey = origKey }()

	if _, err := FetchYouTubeShortsPosts(context.Background(), "@abcd", 50); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	joined := strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "https://www.youtube.com/@abcd/shorts") {
		t.Errorf("argv missing shorts-tab URL: %v", gotArgs)
	}
	if strings.Contains(joined, "-- https://www.youtube.com/@abcd/videos") {
		t.Errorf("argv built the long-form /videos URL instead of /shorts: %v", gotArgs)
	}
	if !strings.Contains(joined, "--use-extractors youtube:tab") {
		t.Errorf("argv missing pinned youtube:tab extractor: %v", gotArgs)
	}
}

// TestFetchYouTubeShortsPosts_BuildsShortsTabURL_ChannelID is the UC-id
// sibling of the @handle test above: a channel-id target must also end in
// "/shorts" in the yt-dlp argv, never bare "/channel/UC..." (which would
// enumerate the uploads tab instead of Shorts).
//
// RED mutation: drop the trailing "/shorts" concatenation in the UC branch
// of urlForYouTubeShortsHandle.
func TestFetchYouTubeShortsPosts_BuildsShortsTabURL_ChannelID(t *testing.T) {
	server := newVideosListFakeServer(t, nil, http.StatusOK)
	defer server.Close()
	origBase := ytDataAPIBase
	ytDataAPIBase = server.URL
	defer func() { ytDataAPIBase = origBase }()

	origExec := execYtDlpFn
	defer func() { execYtDlpFn = origExec }()

	var gotArgs []string
	execYtDlpFn = func(_ context.Context, args []string) ([]byte, string, error) {
		gotArgs = args
		return []byte(`{"_type":"playlist","entries":[]}`), "", nil
	}

	origKey := engine.Cfg.YouTubeAPIKey
	engine.Cfg.YouTubeAPIKey = "test-key"
	defer func() { engine.Cfg.YouTubeAPIKey = origKey }()

	const ucID = "UCX6OQ3DkcsbYNE6H8uQQuVA"
	if _, err := FetchYouTubeShortsPosts(context.Background(), ucID, 50); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	joined := strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "-- https://www.youtube.com/channel/"+ucID+"/shorts") {
		t.Errorf("argv missing shorts-tab channel URL: %v", gotArgs)
	}
}

// --- T10b: @handle case must fold for dedupe; UC ids must not ---
//
// YouTube handles are case-insensitive, so two callers spelling the same
// handle differently must canonicalise to one account (and share the cache
// key / baseline). Channel ids are opaque strings and must keep their case
// (already guarded by TestCanonYouTubeShortsHandle_PreservesChannelIDCase).
func TestCanonYouTubeShortsHandle_FoldsHandleCaseForDedupe(t *testing.T) {
	a, err := CanonYouTubeShortsHandle("@MrBeast")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	b, err := CanonYouTubeShortsHandle("@mrbeast")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if a != b {
		t.Errorf("canon forms must match for dedupe: %q vs %q", a, b)
	}
	if a != "@mrbeast" {
		t.Errorf("canon form: got %q, want %q (lowercased)", a, "@mrbeast")
	}
}

// --- T6: a videos.list failure must degrade, never silently return rounded rows as exact ---
//
// RED mutation: delete the Degraded assignment in the enrichment-failure branch.
func TestFetchYouTubeShortsPosts_EnrichmentFailureDegrades(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"quotaExceeded"}`))
	}))
	defer server.Close()
	origBase := ytDataAPIBase
	ytDataAPIBase = server.URL
	defer func() { ytDataAPIBase = origBase }()

	origExec := execYtDlpFn
	defer func() { execYtDlpFn = origExec }()
	execYtDlpFn = func(_ context.Context, _ []string) ([]byte, string, error) {
		return readFixture(t, "outlier_youtube_shorts_flat.json"), "", nil
	}

	origKey := engine.Cfg.YouTubeAPIKey
	engine.Cfg.YouTubeAPIKey = "test-key"
	defer func() { engine.Cfg.YouTubeAPIKey = origKey }()

	listing, err := FetchYouTubeShortsPosts(context.Background(), "@MrBeast", 50)
	if err != nil {
		t.Fatalf("degraded enrichment must not be a hard error: %v", err)
	}
	if listing.Degraded != engine.DegradedYouTubeStatsUnavailable {
		t.Errorf("Degraded: got %q, want %q", listing.Degraded, engine.DegradedYouTubeStatsUnavailable)
	}
	if len(listing.Posts) == 0 {
		t.Fatal("degraded listing must still return the rounded flat rows")
	}
	for _, p := range listing.Posts {
		if !p.PublishedAt.IsZero() {
			t.Errorf("post %s: PublishedAt = %v, want zero (undated) when degraded", p.ID, p.PublishedAt)
		}
	}
}

// --- Partial enrichment: an id missing from videos.list must not mix a
// rounded flat count into an exact median ---
//
// RED mutation: in shortsEntryToShortPost, fall back to e.ViewCount into
// Value (instead of ApproxValue) whenever the id has no exact detail — the
// old behaviour silently mixed an unreliable rounded count into the exact
// baseline as if it were exact.
func TestFetchYouTubeShortsPosts_PartialEnrichmentExcludesUnenrichedFromBaseline(t *testing.T) {
	flat := []byte(`{"_type":"playlist","entries":[
		{"id":"vidExact1","title":"t1","url":"https://www.youtube.com/shorts/vidExact1","view_count":1000000},
		{"id":"vidExact2","title":"t2","url":"https://www.youtube.com/shorts/vidExact2","view_count":2000000},
		{"id":"vidMissing","title":"t3","url":"https://www.youtube.com/shorts/vidMissing","view_count":9000000}
	]}`)
	// videos.list only returns 2 of the 3 ids — "vidMissing" is absent
	// (e.g. deleted/private between the flat listing and the enrichment call).
	videosList := []byte(`{"items":[
		{"id":"vidExact1","statistics":{"viewCount":"1000000","likeCount":"100","commentCount":"10"},"snippet":{"publishedAt":"2026-01-01T00:00:00Z"},"contentDetails":{"duration":"PT30S"}},
		{"id":"vidExact2","statistics":{"viewCount":"2000000","likeCount":"200","commentCount":"20"},"snippet":{"publishedAt":"2026-01-02T00:00:00Z"},"contentDetails":{"duration":"PT30S"}}
	]}`)

	server := newVideosListFakeServer(t, videosList, http.StatusOK)
	defer server.Close()
	origBase := ytDataAPIBase
	ytDataAPIBase = server.URL
	defer func() { ytDataAPIBase = origBase }()

	origExec := execYtDlpFn
	defer func() { execYtDlpFn = origExec }()
	execYtDlpFn = func(_ context.Context, _ []string) ([]byte, string, error) {
		return flat, "", nil
	}

	origKey := engine.Cfg.YouTubeAPIKey
	engine.Cfg.YouTubeAPIKey = "test-key"
	defer func() { engine.Cfg.YouTubeAPIKey = origKey }()

	listing, err := FetchYouTubeShortsPosts(context.Background(), "@partialtest", 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if listing.Degraded != engine.DegradedYouTubeStatsPartial {
		t.Errorf("Degraded: got %q, want %q", listing.Degraded, engine.DegradedYouTubeStatsPartial)
	}
	if len(listing.Posts) != 3 {
		t.Fatalf("want 3 posts, got %d", len(listing.Posts))
	}
	for _, p := range listing.Posts {
		if p.ID == "vidMissing" {
			if p.Value != nil {
				t.Errorf("vidMissing: Value = %v, want nil (must be excluded from the exact baseline)", *p.Value)
			}
			if p.ApproxValue == nil || *p.ApproxValue != 9000000 {
				t.Errorf("vidMissing: ApproxValue = %v, want 9000000 (the rounded flat count, for display only)", p.ApproxValue)
			}
		} else if p.Value == nil {
			t.Errorf("post %s: Value is nil, want the exact enriched count", p.ID)
		}
	}

	n, _, _ := engine.ScoreAccount(listing.Posts)
	if n != 2 {
		t.Errorf("baseline n: got %d, want 2 (vidMissing must not enter the median)", n)
	}
}

// --- T7: statistics.viewCount etc. are JSON STRINGS, not numbers ---
//
// RED mutation: change ViewCount (or LikeCount) parsing from string to a bare
// numeric json field — decode fails against the real captured fixture.
func TestFetchYouTubeShortsPosts_EnrichesFromRealFixture(t *testing.T) {
	videosListBody := readFixtureString(t, "outlier_videos_list.json")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("key") != "" {
			t.Errorf("Data API key must not be sent as a query param, got %q", r.URL.RawQuery)
		}
		if r.Header.Get("X-Goog-Api-Key") == "" {
			t.Error("Data API key must be sent via the X-Goog-Api-Key header")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(videosListBody))
	}))
	defer server.Close()
	origBase := ytDataAPIBase
	ytDataAPIBase = server.URL
	defer func() { ytDataAPIBase = origBase }()

	origExec := execYtDlpFn
	defer func() { execYtDlpFn = origExec }()
	execYtDlpFn = func(_ context.Context, _ []string) ([]byte, string, error) {
		return readFixture(t, "outlier_youtube_shorts_flat.json"), "", nil
	}

	origKey := engine.Cfg.YouTubeAPIKey
	engine.Cfg.YouTubeAPIKey = "test-key"
	defer func() { engine.Cfg.YouTubeAPIKey = origKey }()

	listing, err := FetchYouTubeShortsPosts(context.Background(), "@MrBeast", 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The real captured videos.list fixture only covers 5 of the flat
	// listing's 30 entries (it was captured for 5 specific ids) — the other
	// 25 correctly report as unenriched now that partial enrichment is
	// tracked, so this listing is "partial", not fully clean.
	if listing.Degraded != engine.DegradedYouTubeStatsPartial {
		t.Fatalf("Degraded: got %q, want %q (fixture only covers 5/30 ids)", listing.Degraded, engine.DegradedYouTubeStatsPartial)
	}
	found := 0
	for _, p := range listing.Posts {
		if p.ID != "CEJXqm2eiJ0" {
			continue
		}
		found++
		if p.Value == nil || *p.Value != 14948072 {
			t.Errorf("ID %s Views: got %v, want 14948072", p.ID, p.Value)
		}
		if p.Likes == nil || *p.Likes != 374290 {
			t.Errorf("ID %s Likes: got %v, want 374290", p.ID, p.Likes)
		}
		if p.Comments == nil || *p.Comments != 9487 {
			t.Errorf("ID %s Comments: got %v, want 9487", p.ID, p.Comments)
		}
		if p.DurationS == nil || *p.DurationS != 40 {
			t.Errorf("ID %s DurationS: got %v, want 40 (PT40S)", p.ID, p.DurationS)
		}
		wantPublished := time.Date(2026, 9, 27, 16, 0, 14, 0, time.UTC)
		if !p.PublishedAt.Equal(wantPublished) {
			t.Errorf("ID %s PublishedAt: got %v, want %v", p.ID, p.PublishedAt, wantPublished)
		}
		const wantCaption = "What’s Inside My Briefcase?"
		if p.Caption != wantCaption {
			t.Errorf("ID %s Caption: got %q, want %q (the flat listing's title)", p.ID, p.Caption, wantCaption)
		}
	}
	if found != 1 {
		t.Fatalf("expected exactly 1 match for CEJXqm2eiJ0, found %d", found)
	}
}

func newVideosListFakeServer(t *testing.T, body []byte, status int) *httptest.Server {
	t.Helper()
	if body == nil {
		body = []byte(`{"items":[]}`)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
}

// --- T9: YouTube not_found, probed live today with the production argv ---
//
// RED mutation: remove the not-found marker check in FetchYouTubeShortsPosts
// (fall through to a plain wrapped error for both stderr shapes below).
func TestFetchYouTubeShortsPosts_NotFound_Handle(t *testing.T) {
	origExec := execYtDlpFn
	defer func() { execYtDlpFn = origExec }()
	// Live-probed today (2026-09-28), production argv, rc=1.
	const stderr = "ERROR: [youtube:tab] @definitelynotarealchannelxyz123abc/shorts: " +
		"Unable to download API page: HTTP Error 404: Not Found (caused by <HTTPError 404: Not Found>)"
	execYtDlpFn = func(_ context.Context, _ []string) ([]byte, string, error) {
		return nil, stderr, &fakeExitError{}
	}

	_, err := FetchYouTubeShortsPosts(context.Background(), "@definitelynotarealchannelxyz123abc", 50)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, engine.ErrAccountNotFound) {
		t.Errorf("expected errors.Is(err, engine.ErrAccountNotFound), got: %v", err)
	}
}

func TestFetchYouTubeShortsPosts_NotFound_ChannelID(t *testing.T) {
	origExec := execYtDlpFn
	defer func() { execYtDlpFn = origExec }()
	// Live-probed today (2026-09-28), production argv, rc=1.
	const stderr = "ERROR: [youtube:tab] UCzzzzzzzzzzzzzzzzzzzzzz: YouTube said: This channel does not exist."
	execYtDlpFn = func(_ context.Context, _ []string) ([]byte, string, error) {
		return nil, stderr, &fakeExitError{}
	}

	_, err := FetchYouTubeShortsPosts(context.Background(), "UCzzzzzzzzzzzzzzzzzzzzzz", 50)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, engine.ErrAccountNotFound) {
		t.Errorf("expected errors.Is(err, engine.ErrAccountNotFound), got: %v", err)
	}
}

func TestFetchYouTubeShortsPosts_GenericFailureIsNotAccountNotFound(t *testing.T) {
	origExec := execYtDlpFn
	defer func() { execYtDlpFn = origExec }()
	execYtDlpFn = func(_ context.Context, _ []string) ([]byte, string, error) {
		return nil, "ERROR: [youtube:tab] some unrelated network failure", &fakeExitError{}
	}

	_, err := FetchYouTubeShortsPosts(context.Background(), "@zachking", 50)
	if err == nil {
		t.Fatal("expected an error")
	}
	if errors.Is(err, engine.ErrAccountNotFound) {
		t.Error("a generic failure must not be classified as ErrAccountNotFound")
	}
}

// sanity: fixture is valid JSON (protects the other tests from a corrupted fixture read).
func TestOutlierVideosListFixtureIsValidJSON(t *testing.T) {
	var v struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(readFixture(t, "outlier_videos_list.json"), &v); err != nil {
		t.Fatalf("fixture is not valid JSON: %v", err)
	}
	if len(v.Items) != 5 {
		t.Fatalf("fixture item count: got %d, want 5", len(v.Items))
	}
}
