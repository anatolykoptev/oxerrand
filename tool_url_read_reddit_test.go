package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

const redditArchiveTestThreadURL = "https://www.reddit.com/r/testsub/comments/abc123/example-thread/"

func stubURLReadFallback(t *testing.T) *atomic.Int32 {
	t.Helper()
	orig := fetchURLContentFn
	var hits atomic.Int32
	fetchURLContentFn = func(context.Context, string) (string, string, error) {
		hits.Add(1)
		return "normal title", "normal fetch content with enough useful text to pass the garbage-content floor.", nil
	}
	t.Cleanup(func() { fetchURLContentFn = orig })
	return &hits
}

func setRedditArchiveBaseForTest(t *testing.T, base string) {
	t.Helper()
	orig := engine.Cfg.RedditArchiveURL
	engine.Cfg.RedditArchiveURL = base
	t.Cleanup(func() { engine.Cfg.RedditArchiveURL = orig })
}

func newURLReadArchiveServer(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"archive unavailable"}`))
			return
		}
		switch r.URL.Path {
		case "/api/posts/ids":
			_, _ = w.Write([]byte(`{"data":[{"id":"abc123","title":"Archive title","selftext":"archive selftext","author":"user_a","subreddit":"testsub","created_utc":1700000000,"score":7,"url":"https://example.com/post","num_comments":1,"is_self":true}]}`))
		case "/api/comments/tree":
			_, _ = w.Write([]byte(`{"data":[{"kind":"t1","data":{"author":"user_b","body":"archive comment","score":2,"created_utc":1700000100,"replies":""}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// TestReadURLRedditArchiveRoute drives the real web_url_read fetch helper, not
// the archive client directly. If the archive call site in that path is
// reverted, the normal-fetch stub wins and this test goes RED.
func TestReadURLRedditArchiveRoute(t *testing.T) {
	srv, archiveHits := newURLReadArchiveServer(t, http.StatusOK)
	setRedditArchiveBaseForTest(t, srv.URL)
	fallbackHits := stubURLReadFallback(t)

	out, err := readURL(context.Background(), engine.URLReadInput{URL: redditArchiveTestThreadURL, MaxLength: 4000})
	if err != nil {
		t.Fatalf("readURL: %v", err)
	}
	if out.URL != redditArchiveTestThreadURL {
		t.Fatalf("URL = %q, want original reddit URL", out.URL)
	}
	if out.Title != "Archive title" || !strings.Contains(out.Content, "archive selftext") || !strings.Contains(out.Content, "u/user_b (score 2): archive comment") {
		t.Fatalf("archive output wrong: title=%q content=%q", out.Title, out.Content)
	}
	if archiveHits.Load() != 2 {
		t.Fatalf("archive hits = %d, want 2", archiveHits.Load())
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("normal fetch fallback ran %d times despite archive success", fallbackHits.Load())
	}
}

func TestReadURLRedditArchiveRouteDisabledUsesNormalFetch(t *testing.T) {
	setRedditArchiveBaseForTest(t, "")
	fallbackHits := stubURLReadFallback(t)

	out, err := readURL(context.Background(), engine.URLReadInput{URL: redditArchiveTestThreadURL, MaxLength: 4000})
	if err != nil {
		t.Fatalf("readURL: %v", err)
	}
	if out.Title != "normal title" || !strings.Contains(out.Content, "normal fetch content") {
		t.Fatalf("route disabled output = title %q content %q", out.Title, out.Content)
	}
	if fallbackHits.Load() != 1 {
		t.Fatalf("normal fetch hits = %d, want 1", fallbackHits.Load())
	}
}

func TestReadURLRedditArchive5xxFallsBackToNormalFetch(t *testing.T) {
	srv, archiveHits := newURLReadArchiveServer(t, http.StatusBadGateway)
	setRedditArchiveBaseForTest(t, srv.URL)
	fallbackHits := stubURLReadFallback(t)

	out, err := readURL(context.Background(), engine.URLReadInput{URL: redditArchiveTestThreadURL, MaxLength: 4000})
	if err != nil {
		t.Fatalf("readURL: %v", err)
	}
	if out.Title != "normal title" || !strings.Contains(out.Content, "normal fetch content") {
		t.Fatalf("archive 5xx did not fall through to normal fetch: title %q content %q", out.Title, out.Content)
	}
	if archiveHits.Load() == 0 {
		t.Fatal("archive server was not queried")
	}
	if fallbackHits.Load() != 1 {
		t.Fatalf("normal fetch fallback hits = %d, want 1", fallbackHits.Load())
	}
}

// TestReadURLRedditArchiveFallsBackWhenCommentsDataMissing pins the archive
// fallthrough: a 200 comments reply with no data field or a null data field
// makes the archive route fail so the normal fetch wins.
func TestReadURLRedditArchiveFallsBackWhenCommentsDataMissing(t *testing.T) {
	for _, body := range []string{`{}`, `{"data":null}`} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/posts/ids":
					_, _ = w.Write([]byte(`{"data":[{"id":"abc123","title":"Archive title","selftext":"archive selftext","author":"user_a","subreddit":"testsub","created_utc":1700000000,"score":7,"url":"https://example.com/post","num_comments":1,"is_self":true}]}`))
				case "/api/comments/tree":
					_, _ = w.Write([]byte(body))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			setRedditArchiveBaseForTest(t, srv.URL)
			fallbackHits := stubURLReadFallback(t)

			out, err := readURL(context.Background(), engine.URLReadInput{URL: redditArchiveTestThreadURL, MaxLength: 4000})
			if err != nil {
				t.Fatalf("readURL: %v", err)
			}
			if out.Title != "normal title" || !strings.Contains(out.Content, "normal fetch content") {
				t.Fatalf("archive missing-data did not fall through to normal fetch: title %q content %q", out.Title, out.Content)
			}
			if fallbackHits.Load() != 1 {
				t.Fatalf("normal fetch fallback hits = %d, want 1", fallbackHits.Load())
			}
		})
	}
}
