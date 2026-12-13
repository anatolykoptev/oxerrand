package sources

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestDetectMetadataKind(t *testing.T) {
	tests := []struct {
		input   string
		kind    string
		normURL string
	}{
		// bare 11-char video ID
		{"dQw4w9WgXcQ", "video", "https://www.youtube.com/watch?v=dQw4w9WgXcQ"},
		// watch URL
		{"https://www.youtube.com/watch?v=dQw4w9WgXcQ", "video", "https://www.youtube.com/watch?v=dQw4w9WgXcQ"},
		// youtu.be
		{"https://youtu.be/dQw4w9WgXcQ", "video", "https://youtu.be/dQw4w9WgXcQ"},
		// /shorts/
		{"https://www.youtube.com/shorts/dQw4w9WgXcQ", "video", "https://www.youtube.com/shorts/dQw4w9WgXcQ"},
		// playlist URL
		{"https://www.youtube.com/playlist?list=PLxxx", "playlist", "https://www.youtube.com/playlist?list=PLxxx"},
		// watch URL with list= (playlist takes priority over video)
		{"https://www.youtube.com/watch?v=dQw4w9WgXcQ&list=PLxxx", "playlist", "https://www.youtube.com/watch?v=dQw4w9WgXcQ&list=PLxxx"},
		// /@handle URL
		{"https://www.youtube.com/@RickAstleyYT", "channel", "https://www.youtube.com/@RickAstleyYT"},
		// /channel/
		{"https://www.youtube.com/channel/UCuAXFkgsw1L7xaCfnd5JJOw", "channel", "https://www.youtube.com/channel/UCuAXFkgsw1L7xaCfnd5JJOw"},
		// /c/
		{"https://www.youtube.com/c/RickAstley", "channel", "https://www.youtube.com/c/RickAstley"},
		// /user/
		{"https://www.youtube.com/user/RickAstleyVEVO", "channel", "https://www.youtube.com/user/RickAstleyVEVO"},
		// /videos suffix
		{"https://www.youtube.com/@RickAstleyYT/videos", "channel", "https://www.youtube.com/@RickAstleyYT/videos"},
		// bare @handle
		{"@RickAstleyYT", "channel", "https://www.youtube.com/@RickAstleyYT"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			kind, normURL := detectMetadataKind(tt.input)
			if kind != tt.kind {
				t.Errorf("kind: got %q, want %q", kind, tt.kind)
			}
			if normURL != tt.normURL {
				t.Errorf("normURL: got %q, want %q", normURL, tt.normURL)
			}
		})
	}
}

func TestParseVideoMetadata(t *testing.T) {
	jsonData := []byte(`{
		"_type": "video",
		"id": "dQw4w9WgXcQ",
		"title": "Rick Astley - Never Gonna Give You Up (Official Music Video)",
		"channel": "Rick Astley",
		"channel_id": "UCuAXFkgsw1L7xaCfnd5JJOw",
		"upload_date": "20091025",
		"duration": 213,
		"view_count": 1500000000,
		"like_count": 15000000,
		"description": "The official video for Never Gonna Give You Up by Rick Astley.",
		"tags": ["rick astley", "never gonna give you up"],
		"categories": ["Music"],
		"webpage_url": "https://www.youtube.com/watch?v=dQw4w9WgXcQ"
	}`)

	out, err := parseVideoMetadata(jsonData)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Kind != "video" {
		t.Errorf("Kind: got %q, want %q", out.Kind, "video")
	}
	if out.VideoID != "dQw4w9WgXcQ" {
		t.Errorf("VideoID: got %q", out.VideoID)
	}
	if out.Title != "Rick Astley - Never Gonna Give You Up (Official Music Video)" {
		t.Errorf("Title: got %q", out.Title)
	}
	if out.Channel != "Rick Astley" {
		t.Errorf("Channel: got %q", out.Channel)
	}
	if out.ChannelID != "UCuAXFkgsw1L7xaCfnd5JJOw" {
		t.Errorf("ChannelID: got %q", out.ChannelID)
	}
	if out.UploadDate != "20091025" {
		t.Errorf("UploadDate: got %q", out.UploadDate)
	}
	if out.Duration != 213 {
		t.Errorf("Duration: got %d", out.Duration)
	}
	if out.ViewCount != 1500000000 {
		t.Errorf("ViewCount: got %d", out.ViewCount)
	}
	if out.LikeCount != 15000000 {
		t.Errorf("LikeCount: got %d", out.LikeCount)
	}
	if len(out.Tags) != 2 {
		t.Errorf("Tags: got %v (len %d)", out.Tags, len(out.Tags))
	}
	if len(out.Categories) != 1 || out.Categories[0] != "Music" {
		t.Errorf("Categories: got %v", out.Categories)
	}
	if out.WebpageURL != "https://www.youtube.com/watch?v=dQw4w9WgXcQ" {
		t.Errorf("WebpageURL: got %q", out.WebpageURL)
	}
}

func TestParsePlaylistMetadata(t *testing.T) {
	jsonData := []byte(`{
		"_type": "playlist",
		"entries": [
			{"id": "vid1xxxxxxx", "title": "Video 1", "url": "https://www.youtube.com/watch?v=vid1xxxxxxx", "duration": 120},
			{"id": "vid2xxxxxxx", "title": "Video 2", "url": "https://www.youtube.com/watch?v=vid2xxxxxxx", "duration": 240},
			{"id": "vid3xxxxxxx", "title": "Video 3", "url": "https://www.youtube.com/watch?v=vid3xxxxxxx", "duration": 360}
		]
	}`)

	// no limit (0 = unlimited)
	out, err := parsePlaylistMetadata(jsonData, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Kind != "playlist" {
		t.Errorf("Kind: got %q, want %q", out.Kind, "playlist")
	}
	if len(out.Entries) != 3 {
		t.Errorf("Entries: got %d, want 3", len(out.Entries))
	}
	if out.Entries[0].ID != "vid1xxxxxxx" {
		t.Errorf("Entries[0].ID: got %q", out.Entries[0].ID)
	}
	if out.Entries[0].Duration != 120 {
		t.Errorf("Entries[0].Duration: got %d, want 120", out.Entries[0].Duration)
	}

	// with limit=2 (entries should be truncated)
	out2, err := parsePlaylistMetadata(jsonData, 2)
	if err != nil {
		t.Fatalf("unexpected error with limit=2: %v", err)
	}
	if len(out2.Entries) != 2 {
		t.Errorf("Entries with limit=2: got %d, want 2", len(out2.Entries))
	}
	if out2.Entries[1].ID != "vid2xxxxxxx" {
		t.Errorf("Entries[1].ID: got %q, want vid2xxxxxxx", out2.Entries[1].ID)
	}
	if out2.Entries[1].Duration != 240 {
		t.Errorf("Entries[1].Duration: got %d, want 240", out2.Entries[1].Duration)
	}
	if out2.Kind != "playlist" {
		t.Errorf("Kind with limit: got %q, want %q", out2.Kind, "playlist")
	}
}

// --- Security regression tests (RED on 04a4f32; GREEN after fixes) ---

// TestNormalizeTarget_RejectsInjection guards against argument-injection (flag
// strings passed as target) and SSRF (arbitrary URLs reaching yt-dlp's generic
// extractor from the server's network position).
// Every case below MUST return a non-nil error.
func TestNormalizeTarget_RejectsInjection(t *testing.T) {
	rejectCases := []struct {
		name   string
		target string
	}{
		{"flag_exec", "--exec=touch /tmp/pwned"},
		{"flag_short", "-f"},
		{"flag_config", "--config-location=/etc/x"},
		{"ssrf_169", "http://169.254.169.254/latest/meta-data/"},
		{"ssrf_evil", "https://evil.com/video"},
		{"file_scheme", "file:///etc/passwd"},
		{"empty", ""},
	}
	for _, tc := range rejectCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := normalizeTarget(tc.target)
			if err == nil {
				t.Errorf("normalizeTarget(%q): expected error (injection/SSRF), got nil", tc.target)
			}
		})
	}
}

// TestNormalizeTarget_AcceptsValid verifies that well-formed YouTube inputs are
// accepted and correctly normalised.
func TestNormalizeTarget_AcceptsValid(t *testing.T) {
	tests := []struct {
		input   string
		kind    string
		normURL string
	}{
		// bare 11-char video ID → normalised watch URL
		{"dQw4w9WgXcQ", "video", "https://www.youtube.com/watch?v=dQw4w9WgXcQ"},
		// bare @handle → normalised channel URL with /videos tab (BUG-1 fix)
		{"@handle", "channel", "https://www.youtube.com/@handle/videos"},
		// youtu.be short URL
		{"https://youtu.be/dQw4w9WgXcQ", "video", "https://youtu.be/dQw4w9WgXcQ"},
		// full watch URL
		{"https://www.youtube.com/watch?v=dQw4w9WgXcQ", "video", "https://www.youtube.com/watch?v=dQw4w9WgXcQ"},
		// playlist URL → unmodified (not a channel)
		{"https://www.youtube.com/playlist?list=PLxxx", "playlist", "https://www.youtube.com/playlist?list=PLxxx"},
		// channel @handle path already with /videos → no duplication
		{"https://www.youtube.com/@ch/videos", "channel", "https://www.youtube.com/@ch/videos"},
		// channel/UC... → /videos appended (BUG-1 fix)
		{"https://www.youtube.com/channel/UCuAXFkgsw1L7xaCfnd5JJOw", "channel", "https://www.youtube.com/channel/UCuAXFkgsw1L7xaCfnd5JJOw/videos"},
		// music subdomain video → unmodified
		{"https://music.youtube.com/watch?v=dQw4w9WgXcQ", "video", "https://music.youtube.com/watch?v=dQw4w9WgXcQ"},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.input, func(t *testing.T) {
			kind, normURL, err := normalizeTarget(tt.input)
			if err != nil {
				t.Fatalf("normalizeTarget(%q) unexpected error: %v", tt.input, err)
			}
			if kind != tt.kind {
				t.Errorf("kind: got %q, want %q", kind, tt.kind)
			}
			if normURL != tt.normURL {
				t.Errorf("normURL: got %q, want %q", normURL, tt.normURL)
			}
		})
	}
}

// TestBuildYtDlpMetadataArgs_EndOfOptionsPresent verifies that "--" is inserted
// immediately before the URL in both video and list modes, preventing yt-dlp
// from interpreting a URL starting with "-" as a flag.
func TestBuildYtDlpMetadataArgs_EndOfOptionsPresent(t *testing.T) {
	const url = "https://www.youtube.com/watch?v=dQw4w9WgXcQ"

	t.Run("video_mode", func(t *testing.T) {
		args := buildYtDlpMetadataArgs(url, false, 0, "", "")
		assertEndOfOptionsSeparator(t, args, url)
	})
	t.Run("list_mode", func(t *testing.T) {
		args := buildYtDlpMetadataArgs(url, true, 10, "", "")
		assertEndOfOptionsSeparator(t, args, url)
	})
}

func assertEndOfOptionsSeparator(t *testing.T, args []string, url string) {
	t.Helper()
	for i, arg := range args {
		if arg == url {
			if i == 0 || args[i-1] != "--" {
				t.Errorf("url %q at args[%d] not preceded by \"--\"; full args: %v", url, i, args)
			}
			return
		}
	}
	t.Errorf("url %q not found in args %v", url, args)
}

// --- BUG-2: float duration RED tests (fail on d73e04b, green after fix) ---

// TestParseVideoMetadata_FloatDuration guards BUG-2: yt-dlp emits
// "duration": 212.0 (float) but Go struct had Duration int —
// json.Unmarshal returns "cannot unmarshal number 212.0 into int".
// RED on d73e04b (unmarshal error); GREEN after float64 fix.
func TestParseVideoMetadata_FloatDuration(t *testing.T) {
	jsonData := []byte(`{
		"id": "abc12345678",
		"title": "Test Float Duration",
		"duration": 212.0
	}`)
	out, err := parseVideoMetadata(jsonData)
	if err != nil {
		t.Fatalf("float duration must not fail unmarshal, got: %v", err)
	}
	if out.Duration != 212 {
		t.Errorf("Duration: got %d, want 212", out.Duration)
	}
}

// TestParsePlaylistMetadata_FloatDuration guards BUG-2 in the flat-playlist
// path: entry "duration": 1402.0 crashed the live harvest on
// @veritasium/videos. RED on d73e04b; GREEN after float64 fix.
func TestParsePlaylistMetadata_FloatDuration(t *testing.T) {
	jsonData := []byte(`{
		"_type": "playlist",
		"entries": [
			{"id": "abc12345678", "title": "t", "url": "https://www.youtube.com/watch?v=abc12345678", "duration": 1402.0}
		]
	}`)
	out, err := parsePlaylistMetadata(jsonData, 0)
	if err != nil {
		t.Fatalf("float duration must not fail unmarshal, got: %v", err)
	}
	if len(out.Entries) != 1 {
		t.Fatalf("Entries: got %d, want 1", len(out.Entries))
	}
	if out.Entries[0].Duration != 1402 {
		t.Errorf("Duration: got %d, want 1402", out.Entries[0].Duration)
	}
}

// --- BUG-1: channel root /videos RED tests (fail on d73e04b, green after fix) ---

// TestNormalizeTarget_ChannelAppendsVideos guards BUG-1: yt-dlp on a bare
// channel root (@handle, /channel/UC..., /c/X, /user/X) returns tab entries
// ("Veritasium - Videos", "Veritasium - Shorts"), not the video list.
// Appending /videos forces flat-playlist to enumerate actual uploads.
// RED on d73e04b (bare handle/channel returned without /videos); GREEN after fix.
func TestNormalizeTarget_ChannelAppendsVideos(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		wantURL string
	}{
		{"bare_handle", "@veritasium", "https://www.youtube.com/@veritasium/videos"},
		{"channel_url", "https://www.youtube.com/channel/UCHnyfMqiRRG1u-2MsSQLbXA", "https://www.youtube.com/channel/UCHnyfMqiRRG1u-2MsSQLbXA/videos"},
		{"c_url", "https://www.youtube.com/c/Veritasium", "https://www.youtube.com/c/Veritasium/videos"},
		{"user_url", "https://www.youtube.com/user/Veritasium", "https://www.youtube.com/user/Veritasium/videos"},
		// already-suffixed → no duplication
		{"already_videos", "https://www.youtube.com/@veritasium/videos", "https://www.youtube.com/@veritasium/videos"},
		{"already_shorts", "https://www.youtube.com/@veritasium/shorts", "https://www.youtube.com/@veritasium/shorts"},
		{"already_streams", "https://www.youtube.com/@veritasium/streams", "https://www.youtube.com/@veritasium/streams"},
		{"already_playlists", "https://www.youtube.com/@veritasium/playlists", "https://www.youtube.com/@veritasium/playlists"},
		// playlist (list= query) → not a channel, never gets /videos
		{"playlist_unchanged", "https://www.youtube.com/playlist?list=PLxxx", "https://www.youtube.com/playlist?list=PLxxx"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			_, normURL, err := normalizeTarget(tc.input)
			if err != nil {
				t.Fatalf("normalizeTarget(%q) unexpected error: %v", tc.input, err)
			}
			if normURL != tc.wantURL {
				t.Errorf("normURL: got %q, want %q", normURL, tc.wantURL)
			}
		})
	}
}

// TestNormalizeTarget_SecurityGuardsUnchanged is a regression guard:
// the channel /videos fix must not weaken the host allowlist or
// flag-injection guards shipped in P0.
func TestNormalizeTarget_SecurityGuardsUnchanged(t *testing.T) {
	rejects := []string{
		"--exec=x",
		"-f",
		"http://169.254.169.254/latest/meta-data/",
		"https://evil.com/video",
		"file:///etc/passwd",
		"",
	}
	for _, tc := range rejects {
		if _, _, err := normalizeTarget(tc); err == nil {
			t.Errorf("normalizeTarget(%q): want rejection (security guard), got nil", tc)
		}
	}
}

// TestBuildYtDlpMetadataArgs_UnconditionalPlaylistEnd verifies that
// --playlist-end is emitted for both video and list modes whenever limit>0,
// so that a misdetected channel/playlist cannot produce an unbounded dump.
func TestBuildYtDlpMetadataArgs_UnconditionalPlaylistEnd(t *testing.T) {
	const url = "https://www.youtube.com/watch?v=dQw4w9WgXcQ"
	const limit = 5

	t.Run("video_mode_has_playlist_end", func(t *testing.T) {
		args := buildYtDlpMetadataArgs(url, false, limit, "", "")
		assertContainsPlaylistEnd(t, args, limit)
	})
	t.Run("list_mode_has_playlist_end", func(t *testing.T) {
		args := buildYtDlpMetadataArgs(url, true, limit, "", "")
		assertContainsPlaylistEnd(t, args, limit)
	})
	t.Run("zero_limit_no_playlist_end", func(t *testing.T) {
		args := buildYtDlpMetadataArgs(url, false, 0, "", "")
		for i, arg := range args {
			if arg == "--playlist-end" {
				t.Errorf("unexpected --playlist-end at args[%d] with limit=0; args: %v", i, args)
			}
		}
	})
}

func assertContainsPlaylistEnd(t *testing.T, args []string, limit int) {
	t.Helper()
	wantVal := fmt.Sprintf("%d", limit)
	for i, arg := range args {
		if arg == "--playlist-end" {
			if i+1 >= len(args) {
				t.Errorf("--playlist-end at args[%d] has no following value; args: %v", i, args)
				return
			}
			if args[i+1] != wantVal {
				t.Errorf("--playlist-end value: got %q, want %q; args: %v", args[i+1], wantVal, args)
			}
			return
		}
	}
	t.Errorf("--playlist-end not found in args %v", args)
}

// --- BUG-3: --ignore-no-formats-error missing from metadata args ---

// TestBuildYtDlpMetadataArgs_IgnoreNoFormats guards BUG-3: yt-dlp
// --dump-single-json aborts with "Requested format is not available" on
// videos served under a degraded player even though --skip-download is set.
// The transcript path already carries --ignore-no-formats-error (added in the
// "tv/downgraded player" fix); the metadata path was missing it.
//
// RED on current code (flag absent); GREEN after buildYtDlpMetadataArgs adds
// "--ignore-no-formats-error".
//
// Also re-asserts the P0-security invariants (end-of-options separator "--"
// present, host-allowlist not touched) to catch accidental regression.
func TestBuildYtDlpMetadataArgs_IgnoreNoFormats(t *testing.T) {
	const url = "https://www.youtube.com/watch?v=dQw4w9WgXcQ"

	t.Run("video_mode_has_ignore_no_formats", func(t *testing.T) {
		args := buildYtDlpMetadataArgs(url, false, 0, "", "")
		assertContainsFlag(t, args, "--ignore-no-formats-error")
	})
	t.Run("list_mode_has_ignore_no_formats", func(t *testing.T) {
		args := buildYtDlpMetadataArgs(url, true, 10, "", "")
		assertContainsFlag(t, args, "--ignore-no-formats-error")
	})
	// Security regression guards: "--" separator and host-allowlist must survive.
	t.Run("video_mode_end_of_options_still_present", func(t *testing.T) {
		args := buildYtDlpMetadataArgs(url, false, 0, "", "")
		assertEndOfOptionsSeparator(t, args, url)
	})
	t.Run("list_mode_end_of_options_still_present", func(t *testing.T) {
		args := buildYtDlpMetadataArgs(url, true, 10, "", "")
		assertEndOfOptionsSeparator(t, args, url)
	})
}

// --- T14: yt-dlp must never read a config file from its working directory ---

// TestBuildYtDlpMetadataArgs_IgnoreConfig guards against a config-file
// injection surface: yt-dlp reads yt-dlp.conf from its working directory
// (/app in the container) by default, and a config file there could carry
// --exec or other dangerous flags. --ignore-config must be unconditional.
//
// RED mutation: drop "--ignore-config" from buildYtDlpMetadataArgs.
func TestBuildYtDlpMetadataArgs_IgnoreConfig(t *testing.T) {
	const url = "https://www.youtube.com/watch?v=dQw4w9WgXcQ"
	t.Run("video_mode", func(t *testing.T) {
		args := buildYtDlpMetadataArgs(url, false, 0, "", "")
		assertContainsFlag(t, args, "--ignore-config")
	})
	t.Run("list_mode", func(t *testing.T) {
		args := buildYtDlpMetadataArgs(url, true, 10, "", "")
		assertContainsFlag(t, args, "--ignore-config")
	})
}

// TestBuildYtDlpMetadataArgs_ExtraArgsBeforeSeparator verifies the variadic
// extraArgs (used by outlier_posts to pin --use-extractors) land before the
// "--" end-of-options separator, never after the URL.
func TestBuildYtDlpMetadataArgs_ExtraArgsBeforeSeparator(t *testing.T) {
	const url = "https://www.tiktok.com/@zachking"
	args := buildYtDlpMetadataArgs(url, true, 50, "", "", "--use-extractors", "tiktok:user")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--use-extractors tiktok:user -- "+url) {
		t.Fatalf("expected \"--use-extractors tiktok:user -- %s\" in args, got: %v", url, args)
	}
}

// --- T8b: view_count must survive the YouTube flat-playlist decode ---

// TestParsePlaylistMetadata_ViewCount guards a silent-failure surface for the
// new outlier_posts tool: FetchYouTubeShortsPosts needs exact-ish view counts
// out of the flat listing before Data-API enrichment runs. Fixture is a real
// captured `yt-dlp --flat-playlist -J` listing of a YouTube Shorts tab.
//
// RED mutation: remove the ViewCount mapping in parsePlaylistMetadata (or drop
// the ViewCount field from ytDlpEntryJSON) — every entry's ViewCount comes
// back nil and this test fails.
func TestParsePlaylistMetadata_ViewCount(t *testing.T) {
	data, err := os.ReadFile("testdata/outlier_youtube_shorts_flat.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	out, err := parsePlaylistMetadata(data, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out.Entries) == 0 {
		t.Fatalf("fixture produced 0 entries")
	}
	for i, e := range out.Entries {
		if e.ViewCount == nil {
			t.Fatalf("entries[%d] (id=%s): ViewCount is nil, want a value from the fixture", i, e.ID)
		}
	}
	// Spot-check the first entry's known value from the fixture.
	if got := *out.Entries[0].ViewCount; got != 14000000 {
		t.Errorf("entries[0].ViewCount: got %d, want 14000000", got)
	}
}

func assertContainsFlag(t *testing.T, args []string, flag string) {
	t.Helper()
	for _, arg := range args {
		if arg == flag {
			return
		}
	}
	t.Errorf("flag %q not found in args %v", flag, args)
}
