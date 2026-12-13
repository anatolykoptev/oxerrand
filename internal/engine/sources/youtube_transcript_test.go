package sources

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const vttBasic = "WEBVTT\nKind: captions\nLanguage: en\n\n00:00:00.000 --> 00:00:03.000\nHello everyone welcome to the show\n\n00:00:03.000 --> 00:00:06.000\nToday we talk about Go programming\n\n00:00:06.000 --> 00:00:09.000\nLet us get started right away"

const vttDuplicate = "WEBVTT\nKind: captions\nLanguage: en\n\n00:00:00.000 --> 00:00:03.000\nHello world\n\n00:00:03.000 --> 00:00:06.000\nHello world\n\n00:00:06.000 --> 00:00:09.000\nHello world\n\n00:00:09.000 --> 00:00:12.000\nGoodbye world"

const vttEmpty = "WEBVTT"

const vttMetaOnly = "WEBVTT\nKind: captions\nLanguage: en"

const vttMusic = "WEBVTT\nKind: captions\nLanguage: en\n\n00:00:00.320 --> 00:00:18.790 align:start position:0%\n[Music]\n\n00:00:18.800 --> 00:00:38.790 align:start position:0%\n[Music]"

const vttMixed = "WEBVTT\nKind: captions\nLanguage: en\n\n00:00:00.000 --> 00:00:05.000\n[Music]\n\n00:00:05.000 --> 00:00:08.000\nWelcome to the channel\n\n00:00:08.000 --> 00:00:12.000\n[Music]\n\n00:00:12.000 --> 00:00:15.000\nToday we discuss testing"

const vttNote = "WEBVTT\n\nNOTE This is a comment\n\n00:00:00.000 --> 00:00:03.000\nActual content here"

func TestParseVTT_Basic(t *testing.T) {
	result := parseVTT(vttBasic)
	if result == "" {
		t.Fatal("expected non-empty result")
	}
	if !strings.Contains(result, "Hello everyone welcome to the show") {
		t.Error("expected to find first line text")
	}
	if !strings.Contains(result, "Today we talk about Go programming") {
		t.Error("expected to find second line text")
	}
	if !strings.Contains(result, "Let us get started right away") {
		t.Error("expected to find third line text")
	}
}

func TestParseVTT_DuplicateLines(t *testing.T) {
	result := parseVTT(vttDuplicate)
	count := strings.Count(result, "Hello world")
	if count != 1 {
		t.Errorf("expected Hello world once (dedup), got %d times", count)
	}
	if !strings.Contains(result, "Goodbye world") {
		t.Error("expected Goodbye world in result")
	}
}

func TestParseVTT_Empty(t *testing.T) {
	result := parseVTT(vttEmpty)
	if result != "" {
		t.Errorf("expected empty string for VTT with only header, got %q", result)
	}

	result2 := parseVTT(vttMetaOnly)
	if result2 != "" {
		t.Errorf("expected empty string for VTT with only metadata, got %q", result2)
	}
}

func TestParseVTT_FormattingTags(t *testing.T) {
	// VTT with inline timestamp and formatting tags
	vtt := "WEBVTT\nKind: captions\nLanguage: en\n\n" +
		"00:00:18.800 --> 00:00:21.790 align:start position:0%\n" +
		"We are<00:00:19.039><c> no</c><00:00:19.359><c> strangers</c>\n\n" +
		"00:00:21.800 --> 00:00:25.950 align:start position:0%\n" +
		"We are no strangers to\n" +
		"love.<00:00:22.800><c> You</c><00:00:23.039><c> know</c>"

	result := parseVTT(vtt)
	if result == "" {
		t.Fatal("expected non-empty result")
	}
	if strings.Contains(result, "<c>") {
		t.Error("result should not contain <c> tags")
	}
	if strings.Contains(result, "</c>") {
		t.Error("result should not contain </c> tags")
	}
	if strings.Contains(result, "<00:00:") {
		t.Error("result should not contain timestamp tags")
	}
	if !strings.Contains(result, "no") {
		t.Error("expected no in cleaned text")
	}
	if !strings.Contains(result, "strangers") {
		t.Error("expected strangers in cleaned text")
	}
}

func TestParseVTT_MusicOnly(t *testing.T) {
	result := parseVTT(vttMusic)
	count := strings.Count(result, "[Music]")
	if count > 1 {
		t.Errorf("expected [Music] at most once (dedup), got %d times", count)
	}
}

func TestParseVTT_MixedContent(t *testing.T) {
	result := parseVTT(vttMixed)
	if !strings.Contains(result, "Welcome to the channel") {
		t.Error("expected text content in result")
	}
	if !strings.Contains(result, "Today we discuss testing") {
		t.Error("expected second text content in result")
	}
}

func TestParseVTT_EmptyString(t *testing.T) {
	result := parseVTT("")
	if result != "" {
		t.Errorf("expected empty string for empty input, got %q", result)
	}
}

func TestParseVTT_NOTEBlocks(t *testing.T) {
	result := parseVTT(vttNote)
	if strings.Contains(result, "NOTE") {
		t.Error("result should not contain NOTE lines")
	}
	if !strings.Contains(result, "Actual content here") {
		t.Error("expected actual content")
	}
}

func TestBuildYtDlpProxy_NoPassword(t *testing.T) {
	t.Setenv("WEBSHARE_PROXY_PASSWORD", "")
	if got := buildYtDlpProxy(); got != "" {
		t.Fatalf("no password should yield empty, got %q", got)
	}
}

func TestBuildYtDlpProxy_NoUsername(t *testing.T) {
	t.Setenv("WEBSHARE_PROXY_PASSWORD", "pw123")
	t.Setenv("WEBSHARE_PROXY_USERNAME", "")
	if got := buildYtDlpProxy(); got != "" {
		t.Fatal("no username should yield empty")
	}
}
func TestBuildYtDlpProxy_CustomUser(t *testing.T) {
	t.Setenv("WEBSHARE_PROXY_PASSWORD", "pw")
	t.Setenv("WEBSHARE_PROXY_USERNAME", "alice")
	got := buildYtDlpProxy()
	want := "http://alice-US-rotate:pw@p.webshare.io:80"
	if got != want {
		t.Fatalf("want %q got %q", want, got)
	}
}

func TestIsYtDlpBotBlocked(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want bool
	}{
		{"empty", "", false},
		{"happy path", "WEBVTT\nsome captions", false},
		{"sign in", "ERROR: [youtube] abc: Sign in to confirm you're not a bot.", true},
		{"429", "WARNING: Unable to download video subtitles for 'ru': HTTP Error 429: Too Many Requests", true},
		{"mixed-case sign in", "ERROR: SIGN IN TO CONFIRM ...", true},
		{"unrelated error", "ERROR: yt-dlp: unable to extract player response", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isYtDlpBotBlocked(c.out); got != c.want {
				t.Fatalf("want %v got %v for %q", c.want, got, c.out)
			}
		})
	}
}

func TestBuildYtDlpLangList(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"empty", nil, []string{"en"}},
		{"en only", []string{"en"}, []string{"en"}},
		{"ru only", []string{"ru"}, []string{"ru", "en"}},
		{"ru+en", []string{"ru", "en"}, []string{"ru", "en"}},
		{"dedup", []string{"ru", "ru", "en", "en"}, []string{"ru", "en"}},
		{"skips empty", []string{"", "ru", ""}, []string{"ru", "en"}},
		{"preserves order", []string{"ja", "ko"}, []string{"ja", "ko", "en"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := buildYtDlpLangList(c.in)
			if len(got) != len(c.want) {
				t.Fatalf("len: want %v got %v", c.want, got)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("idx %d: want %v got %v", i, c.want, got)
				}
			}
		})
	}
}

func TestResolveYtDlpCookies_PrefersHTTP(t *testing.T) {
	orig := ytCookieFetcherFn
	t.Cleanup(func() { ytCookieFetcherFn = orig })

	ytCookieFetcherFn = func(_ context.Context) (string, error) {
		return "/tmp/from-http.txt", nil
	}
	t.Setenv("YTDLP_COOKIES_FILE", "/tmp/some-local-file.txt")
	_ = os.WriteFile("/tmp/some-local-file.txt", []byte("x"), 0o600)
	defer os.Remove("/tmp/some-local-file.txt")

	got := resolveYtDlpCookies(context.Background())
	if got != "/tmp/from-http.txt" {
		t.Fatalf("expected HTTP path, got %q", got)
	}
}

func TestResolveYtDlpCookies_FallbackToEnvFile(t *testing.T) {
	orig := ytCookieFetcherFn
	t.Cleanup(func() { ytCookieFetcherFn = orig })

	ytCookieFetcherFn = func(_ context.Context) (string, error) {
		return "", errors.New("not provisioned")
	}
	tmp := filepath.Join(t.TempDir(), "cookies.txt")
	if err := os.WriteFile(tmp, []byte("# Netscape"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YTDLP_COOKIES_FILE", tmp)

	got := resolveYtDlpCookies(context.Background())
	if got != tmp {
		t.Fatalf("expected env fallback path %q, got %q", tmp, got)
	}
}

func TestResolveYtDlpCookies_EnvFileMissing(t *testing.T) {
	orig := ytCookieFetcherFn
	t.Cleanup(func() { ytCookieFetcherFn = orig })

	ytCookieFetcherFn = func(_ context.Context) (string, error) { return "", nil }
	t.Setenv("YTDLP_COOKIES_FILE", "/definitely/does/not/exist")

	got := resolveYtDlpCookies(context.Background())
	if got != "" {
		t.Fatalf("expected empty path, got %q", got)
	}
}

func TestResolveYtDlpCookies_AllEmpty(t *testing.T) {
	orig := ytCookieFetcherFn
	t.Cleanup(func() { ytCookieFetcherFn = orig })

	ytCookieFetcherFn = func(_ context.Context) (string, error) { return "", nil }
	t.Setenv("YTDLP_COOKIES_FILE", "")

	got := resolveYtDlpCookies(context.Background())
	if got != "" {
		t.Fatalf("expected empty path, got %q", got)
	}
}
