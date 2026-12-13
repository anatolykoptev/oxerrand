package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"
)

func TestRedditThreadIDFromURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
		ok   bool
	}{
		{"www thread", "https://www.reddit.com/r/golang/comments/abc123/some-title/", "abc123", true},
		{"old thread", "https://old.reddit.com/r/golang/comments/abc123", "abc123", true},
		{"np thread", "https://np.reddit.com/r/golang/comments/a1b2c3/title", "a1b2c3", true},
		{"new thread", "https://new.reddit.com/r/golang/comments/a1b2c3/title", "a1b2c3", true},
		{"bare comments", "https://reddit.com/comments/abc123/", "abc123", true},
		{"short link", "https://redd.it/abc123", "abc123", true},
		{"short link trailing slash", "https://redd.it/abc123/", "abc123", true},
		{"subreddit listing is not a thread", "https://www.reddit.com/r/golang/", "", false},
		{"wiki page is not a thread", "https://www.reddit.com/r/golang/wiki/index", "", false},
		{"user page is not a thread", "https://www.reddit.com/user/spezz", "", false},
		{"non-reddit host", "https://example.com/r/golang/comments/abc123/title", "", false},
		{"suffix lookalike host", "https://reddit.com.evil.example/r/golang/comments/abc123/title", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := RedditThreadIDFromURL(tt.raw)
			if ok != tt.ok || got != tt.want {
				t.Fatalf("RedditThreadIDFromURL(%q) = %q, %v; want %q, %v", tt.raw, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func newRedditArchiveFixtureServer(t *testing.T) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	postFixture, err := os.ReadFile("testdata/reddit_archive_post.json")
	if err != nil {
		t.Fatalf("read post fixture: %v", err)
	}
	commentsFixture, err := os.ReadFile("testdata/reddit_archive_comments.json")
	if err != nil {
		t.Fatalf("read comments fixture: %v", err)
	}
	var postHits, commentHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.UserAgent(); !strings.Contains(strings.ToLower(got), "go-search") {
			t.Errorf("User-Agent %q does not name go-search", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/posts/ids":
			postHits.Add(1)
			if got := r.URL.Query().Get("ids"); got != "abc123" {
				t.Errorf("ids query = %q, want abc123", got)
			}
			_, _ = w.Write(postFixture)
		case "/api/comments/tree":
			commentHits.Add(1)
			if got := r.URL.Query().Get("link_id"); got != "abc123" {
				t.Errorf("link_id query = %q, want abc123", got)
			}
			_, _ = w.Write(commentsFixture)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &postHits, &commentHits
}

func useRedditArchiveFixtureConfig(t *testing.T, baseURL string, client *http.Client) {
	t.Helper()
	origCfg, origHTTP := cfg, httpClient
	t.Cleanup(func() { cfg, httpClient = origCfg, origHTTP })
	cfg.RedditArchiveURL = baseURL
	httpClient = client
}

// TestFetchRedditArchiveThreadFixtures drives the archive client and renderer
// through httptest with recorded response shapes for both Arctic Shift endpoints.
// Mutation: remove the Reddit-archive branch in web_url_read's fetch path and
// the higher-level readURL integration test goes RED; this fixture test pins
// the archive client itself.
func TestFetchRedditArchiveThreadFixtures(t *testing.T) {
	srv, postHits, commentHits := newRedditArchiveFixtureServer(t)
	useRedditArchiveFixtureConfig(t, srv.URL, srv.Client())

	got, err := FetchRedditArchiveThread(context.Background(), "abc123", 20000)
	if err != nil {
		t.Fatalf("FetchRedditArchiveThread: %v", err)
	}
	if postHits.Load() != 1 || commentHits.Load() != 1 {
		t.Fatalf("endpoint hits = %d posts/%d comments, want 1/1", postHits.Load(), commentHits.Load())
	}
	if got.Title != "Example thread" {
		t.Fatalf("title = %q", got.Title)
	}
	for _, want := range []string{
		"# Example thread",
		"r/testsub · u/user_a · 2023-11-14 · score 1234 · 5 comments",
		"Content from the Arctic Shift archive",
		"https://example.com/example.png",
		"u/user_a (score 10): synthetic top comment",
		"\n  u/user_b (score 4): synthetic first reply",
		"\n    u/user_c (score 2): synthetic nested reply",
		"u/user_a (score 3): synthetic second top",
	} {
		if !strings.Contains(got.Content, want) {
			t.Errorf("content missing %q:\n%s", want, got.Content)
		}
	}
	if strings.Contains(got.Content, "[removed]") || strings.Contains(got.Content, "[deleted]") {
		t.Errorf("removed comment rendered:\n%s", got.Content)
	}
	top := strings.Index(got.Content, "synthetic top comment")
	reply := strings.Index(got.Content, "synthetic first reply")
	nested := strings.Index(got.Content, "synthetic nested reply")
	second := strings.Index(got.Content, "synthetic second top")
	if top < 0 || top >= reply || reply >= nested || nested >= second {
		t.Fatalf("comment order wrong: top=%d reply=%d nested=%d second=%d\n%s", top, reply, nested, second, got.Content)
	}
	if !strings.HasSuffix(got.Content, "[Comment tree truncated.]") {
		t.Fatalf("more-marker truncation note missing at end:\n%s", got.Content)
	}
	if got.OutputTruncated {
		t.Fatal("OutputTruncated = true with an ample render limit")
	}
}

func TestFetchRedditArchiveThreadOutputLimitKeepsTruncationNote(t *testing.T) {
	srv, _, _ := newRedditArchiveFixtureServer(t)
	useRedditArchiveFixtureConfig(t, srv.URL, srv.Client())

	const limit = 260
	got, err := FetchRedditArchiveThread(context.Background(), "abc123", limit)
	if err != nil {
		t.Fatalf("FetchRedditArchiveThread: %v", err)
	}
	if !got.OutputTruncated {
		t.Fatal("OutputTruncated = false, want true at the small render limit")
	}
	if utf8.RuneCountInString(got.Content) > limit {
		t.Fatalf("content length = %d runes, want <= %d", utf8.RuneCountInString(got.Content), limit)
	}
	if !strings.HasSuffix(got.Content, "[Comment tree truncated.]") {
		t.Fatalf("output truncation note missing at end:\n%s", got.Content)
	}
}

func TestFetchRedditArchiveThreadEmptyPostIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/posts/ids" {
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(srv.Close)
	useRedditArchiveFixtureConfig(t, srv.URL, srv.Client())

	got, err := FetchRedditArchiveThread(context.Background(), "abc123", 20000)
	if err == nil {
		t.Fatalf("empty archive post returned success: %+v", got)
	}
}

func TestFetchRedditArchiveThreadDisabled(t *testing.T) {
	useRedditArchiveFixtureConfig(t, "", nil)
	if _, err := FetchRedditArchiveThread(context.Background(), "abc123", 20000); err == nil {
		t.Fatal("empty REDDIT_ARCHIVE_URL returned success")
	}
}

// TestFetchRedditArchiveThreadRejectsMissingCommentsData pins the 200-with-
// no-data rejection: a 200 whose JSON has no data field or a null data field
// must fail so the caller falls back to the normal fetch. An empty array
// stays valid (a thread with no comments).
func TestFetchRedditArchiveThreadRejectsMissingCommentsData(t *testing.T) {
	for _, body := range []string{`{}`, `{"data":null}`} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/posts/ids":
					_, _ = w.Write([]byte(`{"data":[{"id":"abc123","title":"Example thread","selftext":"","author":"user_a","subreddit":"testsub","created_utc":1700000000,"score":1234,"url":"","num_comments":0,"is_self":true}]}`))
				case "/api/comments/tree":
					_, _ = w.Write([]byte(body))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			useRedditArchiveFixtureConfig(t, srv.URL, srv.Client())

			got, err := FetchRedditArchiveThread(context.Background(), "abc123", 20000)
			if err == nil {
				t.Fatalf("archive route accepted %s comments reply: %+v", body, got)
			}
		})
	}
}

func TestFetchRedditArchiveThreadEmptyCommentsRendersPost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/posts/ids":
			_, _ = w.Write([]byte(`{"data":[{"id":"abc123","title":"Example thread","selftext":"","author":"user_a","subreddit":"testsub","created_utc":1700000000,"score":1234,"url":"","num_comments":0,"is_self":true}]}`))
		case "/api/comments/tree":
			_, _ = w.Write([]byte(`{"data":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	useRedditArchiveFixtureConfig(t, srv.URL, srv.Client())

	got, err := FetchRedditArchiveThread(context.Background(), "abc123", 20000)
	if err != nil {
		t.Fatalf("FetchRedditArchiveThread: %v", err)
	}
	if got.Title != "Example thread" {
		t.Fatalf("title = %q", got.Title)
	}
	if strings.Contains(got.Content, "(score ") {
		t.Errorf("empty comment tree rendered comments:\n%s", got.Content)
	}
	if !strings.Contains(got.Content, "# Example thread") {
		t.Errorf("content missing title:\n%s", got.Content)
	}
}

// TestRedditArchiveGetError_NoUpstreamBody pins that a non-200 archive
// response surfaces only the status code: the upstream body is not copied
// into the error text, so callers logging the error never write upstream
// content to the logs.
func TestRedditArchiveGetError_NoUpstreamBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("UPSTREAM-BODY-MARKER"))
	}))
	t.Cleanup(srv.Close)
	useRedditArchiveFixtureConfig(t, srv.URL, srv.Client())

	var payload struct{}
	err := getRedditArchiveJSON(context.Background(), srv.URL+"/api/posts/ids", &payload)
	if err == nil {
		t.Fatal("500 archive response returned success")
	}
	if !strings.Contains(err.Error(), "status 500") {
		t.Errorf("error %q does not carry the status 500", err)
	}
	if strings.Contains(err.Error(), "UPSTREAM-BODY-MARKER") {
		t.Errorf("error %q carries the upstream body", err)
	}
}
