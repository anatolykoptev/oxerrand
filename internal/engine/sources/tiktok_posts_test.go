package sources

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// --- T9: handle injection must be rejected by the anchors, not by chance ---
//
// RED mutation: drop the ^/$ anchors from tiktokHandleRE. Without anchors,
// regexp.MatchString accepts a match ANYWHERE in the string, so a string
// containing an embedded valid-looking substring (e.g. "tmp" inside
// "-o/tmp/x") would wrongly pass.
func TestCanonTikTokHandle_RejectsInjection(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"flag_like", "-o/tmp/x"},
		{"path_traversal", "@a/../b"},
		{"foreign_url", "https://evil.com/@x"},
		{"too_long", strings.Repeat("a", 25)},
		{"cyrillic_homoglyph", "zаchking"}, // 'а' is Cyrillic U+0430, not ASCII 'a'
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := CanonTikTokHandle(tc.input); err == nil {
				t.Errorf("CanonTikTokHandle(%q): expected rejection, got nil error", tc.input)
			}
		})
	}
}

func TestCanonTikTokHandle_AcceptsValid(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"@zachking", "zachking"},
		{"ZachKing", "zachking"},
		{"khaby.lame", "khaby.lame"},
		{"a_b.c", "a_b.c"},
	}
	for _, tc := range cases {
		got, err := CanonTikTokHandle(tc.input)
		if err != nil {
			t.Fatalf("CanonTikTokHandle(%q): unexpected error: %v", tc.input, err)
		}
		if got != tc.want {
			t.Errorf("CanonTikTokHandle(%q): got %q, want %q", tc.input, got, tc.want)
		}
	}
}

// --- T1: a missing view_count must decode as nil, never 0 ---
//
// RED mutation: ViewCount *int64 -> int64 in the tiktokEntryJSON local struct
// (this test constructs the mutant inline by asserting on a fixture-derived
// count that would silently become 0 if the field were a bare int64 — see
// FetchTikTokPosts_test's fixture-driven variant below for the real fixture
// path; this unit test isolates the decode itself).
func TestFetchTikTokPosts_MissingViewCountIsNilNotZero(t *testing.T) {
	orig := execYtDlpFn
	defer func() { execYtDlpFn = orig }()

	data := readFixture(t, "outlier_tiktok_flat.json")
	// Remove view_count from 3 entries in memory (never edit the fixture file).
	mutated := removeViewCountFromNEntries(t, data, 3)

	execYtDlpFn = func(_ context.Context, _ []string) ([]byte, string, error) {
		return mutated, "", nil
	}

	listing, err := FetchTikTokPosts(context.Background(), "zachking", 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	total := len(listing.Posts)
	if total != 30 {
		t.Fatalf("want 30 posts from fixture, got %d", total)
	}
	nilCount := 0
	for _, p := range listing.Posts {
		if p.Value == nil {
			nilCount++
		} else if *p.Value == 0 {
			t.Errorf("post %s: Value == 0, want nil for a missing view_count (never a false zero)", p.ID)
		}
	}
	if nilCount != 3 {
		t.Errorf("nil Value count: got %d, want 3 (the entries with view_count removed)", nilCount)
	}

	n, median, _ := engine.ScoreAccount(listing.Posts)
	if n != 27 {
		t.Errorf("baseline n: got %d, want 27 (30 posts - 3 missing)", n)
	}
	if median == nil {
		t.Error("median is nil, want a value (27 posts remain)")
	}
}

// --- not_found: the real captured stderr marker must survive --quiet ---
// tiktokBannedUserSnippet mirrors the webapp.user-detail blob captured live
// from https://www.tiktok.com/@definitely-not-a-real-user-xyz123 on
// 2026-09-28 (plain HTTPS GET, desktop Chrome UA, no impersonation, HTTP 200,
// ~370KB page containing __UNIVERSAL_DATA_FOR_REHYDRATION__). Trimmed to the
// one substring the parser looks for.
const tiktokBannedUserSnippet = `<script id="__UNIVERSAL_DATA_FOR_REHYDRATION__">{"__DEFAULT_SCOPE__":{"webapp.user-detail":{"statusCode":10221,"statusMsg":"user banned","userInfo":null}}}</script>`

// tiktokExistingUserSnippet mirrors the webapp.user-detail blob captured live
// from https://www.tiktok.com/@zachking (and @khaby.lame) on 2026-09-29: an
// existing, unblocked profile opens straight into userInfo — there is NO
// statusCode field right after the brace.
const tiktokExistingUserSnippet = `<script id="__UNIVERSAL_DATA_FOR_REHYDRATION__">{"__DEFAULT_SCOPE__":{"webapp.user-detail":{"userInfo":{"user":{"id":"68616495085350913","shortId":"","uniqueId":"zachking"}}}}}</script>`

// TestClassifyTikTokNotFoundMarker_OnlyAllowlistedCodesMeanGone: only 10202
// ("user not exist") and 10221 ("user banned") prove the account is gone. A
// private account (10222) or any other non-zero code must stay a plain error,
// never the not_found sentinel.
//
// RED mutation: in classifyTikTokNotFoundMarker (tiktok_posts.go), collapse
// the switch back to "any non-zero code wraps engine.ErrAccountNotFound".
func TestClassifyTikTokNotFoundMarker_OnlyAllowlistedCodesMeanGone(t *testing.T) {
	origProbe := tiktokProfilePageFn
	defer func() { tiktokProfilePageFn = origProbe }()

	cases := []struct {
		name         string
		code         string
		msg          string
		wantNotFound bool
		wantInErr    string
		notWantInErr string
	}{
		{"not exist", "10202", "user not exist", true, "user not exist", ""},
		{"banned", "10221", "user banned", true, "user banned", ""},
		{"empty status message", "10202", "", true, "TikTok statusCode 10202", ": : account not found"},
		{"private", "10222", "", false, "private", ""},
		{"unknown code", "10231", "something else", false, "statusCode 10231", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := `{"webapp.user-detail":{"statusCode":` + tc.code + `,"statusMsg":"` + tc.msg + `","userInfo":null}}`
			tiktokProfilePageFn = func(_ context.Context, _ string) ([]byte, error) {
				return []byte(page), nil
			}
			err := classifyTikTokNotFoundMarker(context.Background(), "someone")
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := errors.Is(err, engine.ErrAccountNotFound); got != tc.wantNotFound {
				t.Errorf("errors.Is(err, ErrAccountNotFound) = %v, want %v (err: %v)", got, tc.wantNotFound, err)
			}
			if !strings.Contains(err.Error(), tc.wantInErr) {
				t.Errorf("error %q should mention %q", err.Error(), tc.wantInErr)
			}
			if tc.notWantInErr != "" && strings.Contains(err.Error(), tc.notWantInErr) {
				t.Errorf("error %q should not contain empty statusMsg segment %q", err.Error(), tc.notWantInErr)
			}
		})
	}
}

func TestFetchTikTokPosts_NotFound(t *testing.T) {
	origExec, origProbe := execYtDlpFn, tiktokProfilePageFn
	defer func() { execYtDlpFn, tiktokProfilePageFn = origExec, origProbe }()

	stderr := readFixtureString(t, "outlier_tiktok_notfound.stderr")
	execYtDlpFn = func(_ context.Context, _ []string) ([]byte, string, error) {
		return nil, stderr, &fakeExitError{}
	}
	// Positive evidence: TikTok's own page says the account is banned/gone.
	tiktokProfilePageFn = func(_ context.Context, _ string) ([]byte, error) {
		return []byte(tiktokBannedUserSnippet), nil
	}

	_, err := FetchTikTokPosts(context.Background(), "definitely-not-a-real-user-xyz123", 50)
	if err == nil {
		t.Fatal("expected an error for a missing TikTok user")
	}
	if !errors.Is(err, engine.ErrAccountNotFound) {
		t.Errorf("expected errors.Is(err, engine.ErrAccountNotFound), got: %v", err)
	}
}

// TestFetchTikTokPosts_MarkerFiresOnBlockNotAbsence guards against the real
// false-positive: yt-dlp's tiktok:user extractor's page fetches are
// fatal=False, so "Unable to extract secondary user ID" ALSO fires when
// TikTok blocks/challenges the box, not only when the account is genuinely
// missing. Without positive evidence from TikTok's own page, a block must
// never be reported as not_found.
//
// RED mutation: map the yt-dlp marker straight to not_found (skip the probe).
func TestFetchTikTokPosts_MarkerFiresOnBlockNotAbsence(t *testing.T) {
	origExec, origProbe := execYtDlpFn, tiktokProfilePageFn
	defer func() { execYtDlpFn, tiktokProfilePageFn = origExec, origProbe }()

	stderr := readFixtureString(t, "outlier_tiktok_notfound.stderr")
	execYtDlpFn = func(_ context.Context, _ []string) ([]byte, string, error) {
		return nil, stderr, &fakeExitError{}
	}
	// The account actually exists — TikTok's page shows no non-zero status.
	// This simulates the box being blocked/challenged, not the account
	// being gone.
	tiktokProfilePageFn = func(_ context.Context, _ string) ([]byte, error) {
		return []byte(tiktokExistingUserSnippet), nil
	}

	_, err := FetchTikTokPosts(context.Background(), "zachking", 50)
	if err == nil {
		t.Fatal("expected an error")
	}
	if errors.Is(err, engine.ErrAccountNotFound) {
		t.Fatalf("a block/challenge must NOT be classified as not_found: %v", err)
	}
	if !strings.Contains(err.Error(), "upstream may be blocking") {
		t.Errorf("error should say the upstream may be blocking, got: %v", err)
	}
	// RED mutation: drop the tiktokExistingUserMarker branch in
	// classifyTikTokNotFoundMarker — a reachable live profile must be named as
	// existing, not as "no user data".
	if !strings.Contains(err.Error(), "account exists") {
		t.Errorf("a reachable existing profile should be reported as existing, got: %v", err)
	}
}

// TestFetchTikTokPosts_MarkerButProbeFails: the positive-evidence probe
// itself fails (network error) — must not default to not_found either.
func TestFetchTikTokPosts_MarkerButProbeFails(t *testing.T) {
	origExec, origProbe := execYtDlpFn, tiktokProfilePageFn
	defer func() { execYtDlpFn, tiktokProfilePageFn = origExec, origProbe }()

	stderr := readFixtureString(t, "outlier_tiktok_notfound.stderr")
	execYtDlpFn = func(_ context.Context, _ []string) ([]byte, string, error) {
		return nil, stderr, &fakeExitError{}
	}
	tiktokProfilePageFn = func(_ context.Context, _ string) ([]byte, error) {
		return nil, errors.New("dial tcp: connection refused")
	}

	_, err := FetchTikTokPosts(context.Background(), "zachking", 50)
	if err == nil {
		t.Fatal("expected an error")
	}
	if errors.Is(err, engine.ErrAccountNotFound) {
		t.Fatalf("a failed probe must NOT be classified as not_found: %v", err)
	}
}

// --- parseTikTokUserDetailStatus ---

func TestParseTikTokUserDetailStatus_BannedUser(t *testing.T) {
	code, msg, ok := parseTikTokUserDetailStatus([]byte(tiktokBannedUserSnippet))
	if !ok {
		t.Fatal("expected ok=true")
	}
	if code != 10221 {
		t.Errorf("code: got %d, want 10221", code)
	}
	if msg != "user banned" {
		t.Errorf("msg: got %q, want %q", msg, "user banned")
	}
}

// An existing profile (live shape, 2026-09-29) carries no statusCode at all,
// so the parser reports "no status" — which the classifier treats as "no
// evidence of absence", never as not_found.
func TestParseTikTokUserDetailStatus_ExistingUser(t *testing.T) {
	if _, _, ok := parseTikTokUserDetailStatus([]byte(tiktokExistingUserSnippet)); ok {
		t.Fatal("expected ok=false: a live existing-user page has no statusCode field")
	}
}

func TestParseTikTokUserDetailStatus_BlobMissing(t *testing.T) {
	_, _, ok := parseTikTokUserDetailStatus([]byte(`<html><body>totally unrelated page</body></html>`))
	if ok {
		t.Fatal("expected ok=false when the blob is absent")
	}
}

// TestFetchTikTokPosts_GenericFailureIsNotAccountNotFound guards the other
// side: a yt-dlp failure that is NOT the "secondary user ID" marker must not
// be misclassified as not_found.
func TestFetchTikTokPosts_GenericFailureIsNotAccountNotFound(t *testing.T) {
	orig := execYtDlpFn
	defer func() { execYtDlpFn = orig }()

	execYtDlpFn = func(_ context.Context, _ []string) ([]byte, string, error) {
		return nil, "ERROR: [tiktok] some unrelated network failure", &fakeExitError{}
	}

	_, err := FetchTikTokPosts(context.Background(), "zachking", 50)
	if err == nil {
		t.Fatal("expected an error")
	}
	if errors.Is(err, engine.ErrAccountNotFound) {
		t.Error("a generic failure must not be classified as ErrAccountNotFound")
	}
}

// TestFetchTikTokPosts_UsesExtractorPin verifies the tiktok:user extractor is
// pinned in argv (operator-verified extractor name), so a misrouted URL can
// never silently fall through to a different yt-dlp extractor.
func TestFetchTikTokPosts_UsesExtractorPin(t *testing.T) {
	orig := execYtDlpFn
	defer func() { execYtDlpFn = orig }()

	var gotArgs []string
	execYtDlpFn = func(_ context.Context, args []string) ([]byte, string, error) {
		gotArgs = args
		return readFixture(t, "outlier_tiktok_flat.json"), "", nil
	}

	if _, err := FetchTikTokPosts(context.Background(), "zachking", 50); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	joined := strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "--use-extractors tiktok:user") {
		t.Errorf("argv missing pinned extractor: %v", gotArgs)
	}
	if !strings.Contains(joined, "https://www.tiktok.com/@zachking") {
		t.Errorf("argv missing built profile URL: %v", gotArgs)
	}
}

// --- helpers ---

type fakeExitError struct{}

func (e *fakeExitError) Error() string { return "exit status 1" }

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func readFixtureString(t *testing.T, name string) string {
	t.Helper()
	return string(readFixture(t, name))
}

// removeViewCountFromNEntries parses the flat-playlist JSON, strips
// "view_count" from the first n entries' raw JSON objects, and re-encodes.
// Operates purely on the JSON text (no library re-encoding of the whole
// document) so every other field is byte-identical to the captured fixture.
func removeViewCountFromNEntries(t *testing.T, data []byte, n int) []byte {
	t.Helper()
	s := string(data)
	removed := 0
	out := s
	// Each entry has exactly one "view_count": <digits>, line in this fixture.
	for removed < n {
		idx := strings.Index(out, `"view_count":`)
		if idx < 0 {
			t.Fatalf("only removed %d/%d view_count fields before running out", removed, n)
		}
		end := strings.IndexByte(out[idx:], ',')
		if end < 0 {
			t.Fatalf("malformed fixture: no comma after view_count at %d", idx)
		}
		out = out[:idx] + out[idx+end+1:]
		removed++
	}
	return []byte(out)
}
