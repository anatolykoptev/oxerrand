package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	twitter "github.com/anatolykoptev/go-twitter"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

type fakeTwitter struct {
	tweets      []*twitter.Tweet
	gotProduct  twitter.SearchProduct
	gotHandle   string
	gotTweetID  string
	replies     []*twitter.Tweet
	searchUsers []*twitter.TwitterUser
}

func (f *fakeTwitter) SearchTweets(_ context.Context, _ string, p twitter.SearchProduct, _ int) ([]*twitter.Tweet, error) {
	f.gotProduct = p
	return f.tweets, nil
}

func (f *fakeTwitter) SearchUsers(context.Context, string, int) ([]*twitter.TwitterUser, error) {
	return f.searchUsers, nil
}

func (f *fakeTwitter) GetUser(_ context.Context, h string) (*twitter.TwitterUser, error) {
	f.gotHandle = h
	return &twitter.TwitterUser{ID: "1", Handle: h, DisplayName: "User " + h, Followers: 42}, nil
}

func (f *fakeTwitter) GetUserTweets(_ context.Context, h string, _ int) ([]*twitter.Tweet, error) {
	f.gotHandle = h
	return f.tweets, nil
}

func (f *fakeTwitter) GetTweetConversation(_ context.Context, id string) (*twitter.Tweet, []*twitter.Tweet, error) {
	f.gotTweetID = id
	if len(f.tweets) == 0 {
		return nil, nil, errors.New("no tweets")
	}
	return f.tweets[0], f.replies, nil
}

func sampleTweets() []*twitter.Tweet {
	return []*twitter.Tweet{{
		ID: "123", AuthorID: "u1", AuthorHandle: "karpathy", Text: "hello x",
		CreatedAt: time.Unix(1700000000, 0), Likes: 9, Retweets: 2, ReplyCount: 4, Views: 1000,
	}}
}

func TestTwitter_NotConfigured_IsError(t *testing.T) {
	orig := engine.Cfg.SocialClient
	engine.Cfg.SocialClient = nil
	t.Cleanup(func() { engine.Cfg.SocialClient = orig })
	_, _, err := twitterHandler(context.Background(), nil, engine.TwitterInput{Action: "search_tweets", Query: "x"})
	if err == nil || !strings.Contains(err.Error(), "GO_SOCIAL_URL") {
		t.Fatalf("want not-configured error naming GO_SOCIAL_URL, got %v", err)
	}
}

func TestTwitter_SearchTweets_DefaultsToLatest(t *testing.T) {
	f := &fakeTwitter{tweets: sampleTweets()}
	out, err := runTwitter(context.Background(), f, engine.TwitterInput{Action: "search_tweets", Query: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if f.gotProduct != twitter.SearchLatest {
		t.Errorf("product = %q, want latest (old twitter_search behavior)", f.gotProduct)
	}
	tw := out.Tweets[0]
	if tw.URL != "https://x.com/i/status/123" || tw.Author != "karpathy" || tw.CreatedAt == "" || tw.Views != 1000 {
		t.Errorf("bad mapping: %+v", tw)
	}
}

func TestTwitter_SearchTweets_TopMode(t *testing.T) {
	f := &fakeTwitter{tweets: sampleTweets()}
	_, err := runTwitter(context.Background(), f, engine.TwitterInput{Action: "search_tweets", Query: "x", Mode: "top"})
	if err != nil {
		t.Fatal(err)
	}
	if f.gotProduct != twitter.SearchTop {
		t.Errorf("product = %q, want top", f.gotProduct)
	}
}

func TestTwitter_TweetAction_ParsesURLAndID(t *testing.T) {
	f := &fakeTwitter{tweets: sampleTweets(), replies: []*twitter.Tweet{{ID: "124", Text: "reply"}}}
	for _, in := range []engine.TwitterInput{
		{Action: "tweet", URL: "https://x.com/karpathy/status/1234567890"},
		{Action: "tweet", URL: "https://twitter.com/karpathy/status/1234567890?s=20"},
		{Action: "tweet", URL: "https://mobile.twitter.com/karpathy/status/555"},
		{Action: "tweet", URL: "https://x.com/i/web/status/999"},
		{Action: "tweet", URL: "HTTPS://X.COM/Karpathy/Status/321"},
		{Action: "tweet", URL: "https://Mobile.Twitter.Com/karpathy/status/322"},
		{Action: "tweet", TweetID: "777"},
	} {
		if _, err := runTwitter(context.Background(), f, in); err != nil {
			t.Fatalf("%+v: %v", in, err)
		}
	}
	if f.gotTweetID != "777" {
		t.Errorf("last tweetID = %q, want 777", f.gotTweetID)
	}
	if _, err := runTwitter(context.Background(), f, engine.TwitterInput{Action: "tweet", URL: "https://threads.com/a"}); err == nil {
		t.Error("want error for non-twitter URL")
	}
}

func TestTwitter_TweetAction_RepliesMapped(t *testing.T) {
	f := &fakeTwitter{tweets: sampleTweets(), replies: []*twitter.Tweet{{ID: "200", Text: "r1"}, {ID: "201", Text: "r2"}}}
	out, err := runTwitter(context.Background(), f, engine.TwitterInput{Action: "tweet", TweetID: "123"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Tweets[0].ID != "123" {
		t.Fatalf("focal = %q, want 123", out.Tweets[0].ID)
	}
	if len(out.Replies) != 2 || out.Replies[1].ID != "201" {
		t.Errorf("bad replies: %+v", out.Replies)
	}
}

func TestTwitter_UserAction(t *testing.T) {
	f := &fakeTwitter{}
	out, err := runTwitter(context.Background(), f, engine.TwitterInput{Action: "user", Username: "@karpathy"})
	if err != nil {
		t.Fatal(err)
	}
	// @-prefixed handles normalize before hitting the pool.
	if f.gotHandle != "karpathy" || out.User == nil || out.User.URL != "https://x.com/karpathy" {
		t.Errorf("bad user mapping: handle=%q user=%+v", f.gotHandle, out.User)
	}
}

// TestTwitter_InputValidation: malformed username/tweet_id must error at the
// tool boundary — a generic GraphQL failure would retry across the whole
// account pool and mark healthy accounts auth_error.
func TestTwitter_InputValidation(t *testing.T) {
	f := &fakeTwitter{}
	for _, in := range []engine.TwitterInput{
		{Action: "user", Username: "not a handle!"},
		{Action: "user_tweets", Username: ""},
		{Action: "tweet", TweetID: "abc123"},
	} {
		if _, err := runTwitter(context.Background(), f, in); err == nil {
			t.Errorf("%+v: want validation error", in)
		}
	}
	if f.gotHandle != "" || f.gotTweetID != "" {
		t.Errorf("validation leaks to api: handle=%q tweetID=%q", f.gotHandle, f.gotTweetID)
	}
}

func TestTwitter_SearchUsersAction(t *testing.T) {
	f := &fakeTwitter{searchUsers: []*twitter.TwitterUser{{ID: "9", Handle: "janedev", DisplayName: "Jane", Followers: 987}}}
	out, err := runTwitter(context.Background(), f, engine.TwitterInput{Action: "search_users", Query: "jane"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Users) != 1 || out.Users[0].Handle != "janedev" || out.Users[0].Followers != 987 {
		t.Errorf("bad users: %+v", out.Users)
	}
}

// TestTwitter_ToolTimeoutPresent guards the silent mid-flight abort: pooled
// social calls retry across accounts, so the 90s default can kill a
// slow-but-healthy call.
func TestTwitter_ToolTimeoutPresent(t *testing.T) {
	timeout, ok := toolTimeouts[twitterToolName]
	if !ok {
		t.Fatal(`toolTimeouts missing "twitter" entry; pooled retries can exceed the 90s default`)
	}
	const minRequired = 120 * time.Second
	if timeout < minRequired {
		t.Errorf("twitter timeout %v < required minimum %v", timeout, minRequired)
	}
}

func TestTwitter_UnknownAction_NamesValidSet(t *testing.T) {
	_, err := runTwitter(context.Background(), &fakeTwitter{}, engine.TwitterInput{Action: "bogus"})
	if err == nil {
		t.Fatal("want error")
	}
	for _, w := range []string{"bogus", "search_tweets", "search_users", "user", "user_tweets", "tweet"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q missing %q", err, w)
		}
	}
}

// TestTwitterSearch_LegacyAlias — the old flat tool still answers through the
// shared search path (regression: keep the MCP name alive for callers).
func TestTwitterSearch_LegacyAlias(t *testing.T) {
	if engine.Cfg.SocialClient != nil {
		t.Skip("CI has no social pool; mapping is covered by runTwitter tests")
	}
	_, err := handleTwitterSearch(context.Background(), engine.TwitterSearchInput{Query: "x"})
	if err == nil || !strings.Contains(err.Error(), "GO_SOCIAL_URL") {
		t.Fatalf("want not-configured error, got %v", err)
	}
}

// go-twitter >= v0.8.3 keeps pinned, promoted and conversation-module entries
// and marks (pinned, promoted) or does not mark (module members) them; v0.7.2
// returned neither pins nor module members. go-search restores that output.

var tlBase = time.Unix(1700000000, 0)

func tw(id, author string, ageHours int) *twitter.Tweet {
	return &twitter.Tweet{ID: id, AuthorHandle: author, Text: "t" + id, CreatedAt: tlBase.Add(-time.Duration(ageHours) * time.Hour)}
}

func tweetIDs(items []engine.TweetItem) []string {
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	return ids
}

func tweetIDsOf(t *testing.T, in engine.TwitterInput, tweets []*twitter.Tweet) string {
	t.Helper()
	out, err := runTwitter(context.Background(), &fakeTwitter{tweets: tweets}, in)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(tweetIDs(out.Tweets), ",")
}

var userTweetsIn = engine.TwitterInput{Action: "user_tweets", Username: "u"}

func TestTwitter_UserTweets_DropsOldPinnedOutsideWindow(t *testing.T) {
	old := tw("1", "u", 5000)
	old.Pinned = true
	ad := tw("3", "adv", 2)
	ad.Promoted = true
	got := tweetIDsOf(t, userTweetsIn, []*twitter.Tweet{old, tw("2", "u", 1), ad, tw("4", "u", 3)})
	if got != "2,4" {
		t.Fatalf("ids = %q, want %q (old pinned outside the page window and promoted dropped)", got, "2,4")
	}
}

// go-twitter marks a tweet Pinned even when the same id also arrives in the
// chronological stream (pin entry first, dedupe by id keeps the pinned copy).
// The newest tweet being pinned must not make "latest tweet" come back empty.
func TestTwitter_UserTweets_KeepsPinnedThatIsInStream(t *testing.T) {
	newest := tw("5", "u", 1)
	newest.Pinned = true
	if got := tweetIDsOf(t, userTweetsIn, []*twitter.Tweet{newest, tw("4", "u", 2)}); got != "5,4" {
		t.Fatalf("ids = %q, want %q", got, "5,4")
	}
	only := tw("5", "u", 1)
	only.Pinned = true
	if got := tweetIDsOf(t, userTweetsIn, []*twitter.Tweet{only}); got != "5" {
		t.Fatalf("sole pinned tweet: ids = %q, want %q", got, "5")
	}
}

func TestTwitter_UserTweets_DropsForeignModuleAuthors(t *testing.T) {
	rt := tw("6", "U", 2) // retweet: the retweeter is the author (case differs)
	rt.RetweetOfID = "99"
	got := tweetIDsOf(t, userTweetsIn, []*twitter.Tweet{tw("2", "u", 1), tw("3", "someone_else", 1), rt})
	if got != "2,6" {
		t.Fatalf("ids = %q, want %q (foreign-author module member dropped, retweet kept)", got, "2,6")
	}
}

func TestTwitter_SearchTweets_DropsPromotedOnly(t *testing.T) {
	ad := tw("3", "adv", 2)
	ad.Promoted = true
	pinned := tw("1", "other", 9)
	pinned.Pinned = true
	got := tweetIDsOf(t, engine.TwitterInput{Action: "search_tweets", Query: "x"}, []*twitter.Tweet{pinned, tw("2", "a", 1), ad})
	if got != "1,2" {
		t.Fatalf("ids = %q, want %q (promoted dropped; authors and pin flag are irrelevant in search)", got, "1,2")
	}
}

func TestTwitter_LimitEnforcedAfterFiltering(t *testing.T) {
	ad := tw("0", "adv", 0)
	ad.Promoted = true
	tweets := []*twitter.Tweet{ad, tw("1", "u", 1), tw("2", "u", 2), tw("3", "u", 3)}
	for _, in := range []engine.TwitterInput{
		{Action: "user_tweets", Username: "u", Limit: 2},
		{Action: "search_tweets", Query: "x", Limit: 2},
	} {
		if got := tweetIDsOf(t, in, tweets); got != "1,2" {
			t.Errorf("%s: ids = %q, want %q (filter first, then truncate to limit)", in.Action, got, "1,2")
		}
	}
	f := &fakeTwitter{searchUsers: []*twitter.TwitterUser{{ID: "1", Handle: "a"}, {ID: "2", Handle: "b"}, {ID: "3", Handle: "c"}}}
	out, err := runTwitter(context.Background(), f, engine.TwitterInput{Action: "search_users", Query: "x", Limit: 2})
	if err != nil || len(out.Users) != 2 {
		t.Fatalf("search_users: users=%d err=%v, want 2", len(out.Users), err)
	}
}

func TestTwitter_NotFoundKeepsSentinelThroughWrap(t *testing.T) {
	api := &notFoundTwitter{}
	_, err := runTwitter(context.Background(), api, engine.TwitterInput{Action: "user", Username: "ghost"})
	if !errors.Is(err, twitter.ErrNotFound) {
		t.Fatalf("user not-found error lost its sentinel: %v", err)
	}
	_, err = runTwitter(context.Background(), api, engine.TwitterInput{Action: "user_tweets", Username: "ghost"})
	if !errors.Is(err, twitter.ErrNotFound) {
		t.Fatalf("user_tweets not-found error lost its sentinel: %v", err)
	}
}

type notFoundTwitter struct{ fakeTwitter }

func (*notFoundTwitter) GetUser(context.Context, string) (*twitter.TwitterUser, error) {
	return nil, twitter.ErrNotFound
}

func (*notFoundTwitter) GetUserTweets(context.Context, string, int) ([]*twitter.Tweet, error) {
	return nil, twitter.ErrNotFound
}

// A lease identity the build cannot present fails every call; the cause must be
// in the log, not only in the tool error. Mutation: replace twitterErr's
// ErrLeaseIdentity branch condition with false => no warning => RED.
func TestTwitter_LeaseIdentityErrorIsLogged(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	api := &leaseIdentityTwitter{}
	_, err := runTwitter(context.Background(), api, engine.TwitterInput{Action: "search_tweets", Query: "x"})
	if !errors.Is(err, twitter.ErrLeaseIdentity) {
		t.Fatalf("sentinel lost: %v", err)
	}
	if log := buf.String(); !strings.Contains(log, "go-stealth") || !strings.Contains(log, "level=WARN") {
		t.Fatalf("no warning naming go-stealth in log: %q", log)
	}
}

type leaseIdentityTwitter struct{ fakeTwitter }

func (*leaseIdentityTwitter) SearchTweets(context.Context, string, twitter.SearchProduct, int) ([]*twitter.Tweet, error) {
	return nil, fmt.Errorf("acc: %w: tls_profile %q", twitter.ErrLeaseIdentity, "chrome_999")
}
