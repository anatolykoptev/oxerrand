package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	threads "github.com/anatolykoptev/go-threads"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

type fakeThreads struct {
	posts   []*threads.Thread
	gotMode threads.SearchMode
	gotUser string
	gotCode string
}

func (f *fakeThreads) SearchPosts(_ context.Context, _ string, o threads.SearchPostsOpts) ([]*threads.Thread, error) {
	f.gotMode = o.Mode
	return f.posts, nil
}

func (f *fakeThreads) SearchUsers(context.Context, string, int) ([]*threads.ThreadsUser, error) {
	return []*threads.ThreadsUser{{Username: "openai", FollowerCount: 7}}, nil
}

func (f *fakeThreads) GetUser(_ context.Context, u string) (*threads.ThreadsUser, error) {
	f.gotUser = u
	return &threads.ThreadsUser{Username: u}, nil
}

func (f *fakeThreads) GetUserThreads(context.Context, string, int) ([]*threads.Thread, error) {
	return f.posts, nil
}

func (f *fakeThreads) GetThread(_ context.Context, u, code string) (*threads.Thread, []*threads.Thread, error) {
	f.gotUser, f.gotCode = u, code
	if len(f.posts) == 0 {
		return nil, nil, errors.New("no posts")
	}
	return f.posts[0], nil, nil
}

func samplePosts() []*threads.Thread {
	return []*threads.Thread{{Items: []threads.Post{{
		Code: "ABC", Text: "hello", LikeCount: 3, CreatedAt: time.Unix(1700000000, 0),
		Author: threads.ThreadsUser{Username: "zuck"},
	}}}}
}

func TestThreads_NotConfigured_IsError(t *testing.T) {
	orig := engine.Cfg.Threads
	engine.Cfg.Threads = nil
	t.Cleanup(func() { engine.Cfg.Threads = orig })
	_, _, err := threadsHandler(context.Background(), nil, engine.ThreadsInput{Action: "search_posts", Query: "x"})
	if err == nil || !strings.Contains(err.Error(), "THREADS_WOWA_URL") {
		t.Fatalf("want not-configured error naming THREADS_WOWA_URL, got %v", err)
	}
}

func TestThreads_SearchPosts_MapsAndDefaultsToTop(t *testing.T) {
	f := &fakeThreads{posts: samplePosts()}
	out, err := runThreads(context.Background(), f, engine.ThreadsInput{Action: "search_posts", Query: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if f.gotMode != threads.SearchTop {
		t.Errorf("mode = %q, want top", f.gotMode)
	}
	p := out.Posts[0]
	if p.URL != "https://www.threads.com/@zuck/post/ABC" || p.Likes != 3 || p.CreatedAt == "" {
		t.Errorf("bad mapping: %+v", p)
	}
}

func TestThreads_ThreadAction_ParsesURL(t *testing.T) {
	f := &fakeThreads{posts: samplePosts()}
	for _, u := range []string{
		"https://www.threads.com/@zuck/post/ABC",
		"https://threads.net/@zuck/post/ABC?xmt=1",
		"HTTPS://WWW.THREADS.COM/@zuck/post/ABC",
		"https://Threads.Net/@zuck/post/ABC",
	} {
		if _, err := runThreads(context.Background(), f, engine.ThreadsInput{Action: "thread", URL: u}); err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		if f.gotUser != "zuck" || f.gotCode != "ABC" {
			t.Errorf("%s: parsed user=%q code=%q", u, f.gotUser, f.gotCode)
		}
	}
	if _, err := runThreads(context.Background(), f, engine.ThreadsInput{Action: "thread", URL: "https://x.com/a"}); err == nil {
		t.Error("want error for non-threads URL")
	}
}

// TestThreads_ToolTimeoutPresent guards against the silent mid-flight abort:
// threads actions chain sequential renderer chrome/interact calls (cold LSD
// ensure + fetch + redirect-retry ≈ up to 3×60s), so the 90s default tool
// timeout can kill a slow-but-healthy call. The entry must cover that path.
func TestThreads_ToolTimeoutPresent(t *testing.T) {
	timeout, ok := toolTimeouts["threads"]
	if !ok {
		t.Fatal(`toolTimeouts missing "threads" entry; multi-interact actions can exceed the 90s default`)
	}
	const minRequired = 120 * time.Second
	if timeout < minRequired {
		t.Errorf("threads timeout %v < required minimum %v", timeout, minRequired)
	}
}

func TestThreads_UnknownAction_NamesValidSet(t *testing.T) {
	_, err := runThreads(context.Background(), &fakeThreads{}, engine.ThreadsInput{Action: "bogus"})
	if err == nil {
		t.Fatal("want error")
	}
	for _, w := range []string{"bogus", "search_posts", "search_users", "user", "user_threads", "thread"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q missing %q", err, w)
		}
	}
}
