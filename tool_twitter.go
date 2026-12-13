package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	twitter "github.com/anatolykoptev/go-twitter"
	"github.com/anatolykoptev/go-twitter/social"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

const (
	twitterDefaultLimit = 10
	twitterMaxLimit     = 25

	twitterToolName = "twitter"

	twitterActionSearchTweets = "search_tweets"
	twitterActionSearchUsers  = "search_users"
	twitterActionUser         = "user"
	twitterActionUserTweets   = "user_tweets"
	twitterActionTweet        = "tweet"
)

// twitterAPI is the go-twitter surface the tool uses; socialTwitterAPI is the
// production impl over the social account pool.
type twitterAPI interface {
	SearchTweets(ctx context.Context, query string, product twitter.SearchProduct, limit int) ([]*twitter.Tweet, error)
	SearchUsers(ctx context.Context, query string, limit int) ([]*twitter.TwitterUser, error)
	GetUser(ctx context.Context, handle string) (*twitter.TwitterUser, error)
	GetUserTweets(ctx context.Context, handle string, limit int) ([]*twitter.Tweet, error)
	GetTweetConversation(ctx context.Context, tweetID string) (*twitter.Tweet, []*twitter.Tweet, error)
}

type socialTwitterAPI struct{ sc *social.Client }

func (a socialTwitterAPI) SearchTweets(ctx context.Context, q string, p twitter.SearchProduct, n int) ([]*twitter.Tweet, error) {
	return twitter.SearchTweetsWithSocial(ctx, a.sc, q, p, n)
}
func (a socialTwitterAPI) SearchUsers(ctx context.Context, q string, n int) ([]*twitter.TwitterUser, error) {
	return twitter.SearchUsersWithSocial(ctx, a.sc, q, n)
}
func (a socialTwitterAPI) GetUser(ctx context.Context, h string) (*twitter.TwitterUser, error) {
	return twitter.GetUserWithSocial(ctx, a.sc, h)
}
func (a socialTwitterAPI) GetUserTweets(ctx context.Context, h string, n int) ([]*twitter.Tweet, error) {
	return twitter.GetUserTweetsWithSocial(ctx, a.sc, h, n)
}
func (a socialTwitterAPI) GetTweetConversation(ctx context.Context, id string) (*twitter.Tweet, []*twitter.Tweet, error) {
	return twitter.GetTweetConversationWithSocial(ctx, a.sc, id)
}

var (
	// mobile./m. subdomains and the /i/web/status/ embed path are common
	// real-world tweet URL shapes; the handle segment itself is optional.
	tweetURLRe    = regexp.MustCompile(`(?i)^https?://(?:(?:www|mobile|m)\.)?(?:x|twitter)\.com/(?:i/web/)?(?:[A-Za-z0-9_]+/)?status(?:es)?/(\d+)`)
	tweetIDRe     = regexp.MustCompile(`^\d+$`)
	twitterUserRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,15}$`)
)

// cleanHandle normalizes a handle input ("@user" → "user") and rejects
// anything that isn't a valid X handle — a malformed username would surface
// as a generic GraphQL error and burn pool-health retries on healthy
// accounts.
func cleanHandle(s string) (string, error) {
	h := strings.TrimPrefix(strings.TrimSpace(s), "@")
	if !twitterUserRe.MatchString(h) {
		return "", fmt.Errorf("invalid twitter handle %q", s)
	}
	return h, nil
}

// flushReports is go-twitter's flush, a var so a test can observe the call.
var flushReports = twitter.FlushSocialReports

// socialFlushTimeout bounds the shutdown wait for queued usage reports.
const socialFlushTimeout = 5 * time.Second

// flushSocialReports delivers the account service usage reports that the *WithSocial
// helpers queue in the background (go-twitter >= v0.8.4). Without it, the
// reports of the last calls before SIGTERM are lost and the pool never hears
// about a banned or rate-limited lease. Called from main on shutdown.
func flushSocialReports(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := flushReports(ctx); err != nil {
		slog.Warn("twitter: usage reports still in flight at shutdown", slog.Any("error", err))
	}
}

func registerTwitter(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: twitterToolName,
		Description: "Twitter/X toolkit, dispatched via `action`: " +
			"search_tweets: keyword search over tweets, mode=latest (default) or top. " +
			"search_users: find accounts by name. user: profile of a handle. " +
			"user_tweets: a handle's recent tweets. tweet: a tweet and its replies by URL or tweet_id. " +
			"Backed by the social account pool; read-only.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, twitterHandler)
}

func twitterHandler(ctx context.Context, _ *mcp.CallToolRequest, in engine.TwitterInput) (*mcp.CallToolResult, engine.TwitterOutput, error) {
	if engine.Cfg.SocialClient == nil {
		return nil, engine.TwitterOutput{}, errors.New("twitter not configured: GO_SOCIAL_URL not set")
	}
	out, err := runTwitter(ctx, socialTwitterAPI{sc: engine.Cfg.SocialClient}, in)
	return nil, out, err
}

func runTwitter(ctx context.Context, api twitterAPI, in engine.TwitterInput) (engine.TwitterOutput, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = twitterDefaultLimit
	}
	limit = min(limit, twitterMaxLimit)
	out := engine.TwitterOutput{Action: in.Action}
	var err error
	switch in.Action {
	case twitterActionSearchTweets:
		err = twitterSearchTweets(ctx, api, in, limit, &out)
	case twitterActionSearchUsers:
		err = twitterSearchUsers(ctx, api, in, limit, &out)
	case twitterActionUser:
		err = twitterUser(ctx, api, in, &out)
	case twitterActionUserTweets:
		err = twitterUserTweets(ctx, api, in, limit, &out)
	case twitterActionTweet:
		err = twitterTweet(ctx, api, in, limit, &out)
	default:
		return out, fmt.Errorf("unknown action %q: want %s, %s, %s, %s, %s", in.Action,
			twitterActionSearchTweets, twitterActionSearchUsers, twitterActionUser, twitterActionUserTweets, twitterActionTweet)
	}
	return out, err
}

func twitterSearchTweets(ctx context.Context, api twitterAPI, in engine.TwitterInput, limit int, out *engine.TwitterOutput) error {
	if in.Query == "" {
		return fmt.Errorf(`action=%q requires "query"`, twitterActionSearchTweets)
	}
	// Map lowercase tool modes onto the typed products; unknown values pass
	// through so go-twitter rejects them instead of a silent coerce — same
	// strictness as the threads tool.
	var product twitter.SearchProduct
	switch in.Mode {
	case "", "latest":
		product = twitter.SearchLatest
	case "top":
		product = twitter.SearchTop
	default:
		product = twitter.SearchProduct(in.Mode)
	}
	tweets, err := api.SearchTweets(ctx, in.Query, product, limit)
	if err != nil {
		return twitterErr(twitterActionSearchTweets, err)
	}
	slog.Info("twitter.search_tweets", slog.Int("tweets", len(tweets)), slog.String("query", in.Query))
	out.Tweets = mapTweets(truncate(dropPromoted(tweets), limit))
	return nil
}

func twitterSearchUsers(ctx context.Context, api twitterAPI, in engine.TwitterInput, limit int, out *engine.TwitterOutput) error {
	if in.Query == "" {
		return fmt.Errorf(`action=%q requires "query"`, twitterActionSearchUsers)
	}
	users, err := api.SearchUsers(ctx, in.Query, limit)
	if err != nil {
		return twitterErr(twitterActionSearchUsers, err)
	}
	for _, u := range truncate(users, limit) {
		out.Users = append(out.Users, mapTwitterUser(u))
	}
	return nil
}

func twitterUser(ctx context.Context, api twitterAPI, in engine.TwitterInput, out *engine.TwitterOutput) error {
	h, err := cleanHandle(in.Username)
	if err != nil {
		return fmt.Errorf(`action=%q: %w`, twitterActionUser, err)
	}
	u, err := api.GetUser(ctx, h)
	if err != nil {
		return twitterErr(twitterActionUser, err)
	}
	mu := mapTwitterUser(u)
	out.User = &mu
	return nil
}

func twitterUserTweets(ctx context.Context, api twitterAPI, in engine.TwitterInput, limit int, out *engine.TwitterOutput) error {
	h, err := cleanHandle(in.Username)
	if err != nil {
		return fmt.Errorf(`action=%q: %w`, twitterActionUserTweets, err)
	}
	tweets, err := api.GetUserTweets(ctx, h, limit)
	if err != nil {
		return twitterErr(twitterActionUserTweets, err)
	}
	out.Tweets = mapTweets(truncate(userTimeline(tweets, h), limit))
	return nil
}

func twitterTweet(ctx context.Context, api twitterAPI, in engine.TwitterInput, limit int, out *engine.TwitterOutput) error {
	tweetID := strings.TrimSpace(in.TweetID)
	if tweetID == "" {
		m := tweetURLRe.FindStringSubmatch(in.URL)
		if m == nil {
			return fmt.Errorf(`action=%q needs "tweet_id" or a status URL (https://x.com/user/status/ID), got url=%q`, twitterActionTweet, in.URL)
		}
		tweetID = m[1]
	}
	if !tweetIDRe.MatchString(tweetID) {
		return fmt.Errorf(`action=%q: invalid tweet_id %q (want digits)`, twitterActionTweet, tweetID)
	}
	focal, replies, err := api.GetTweetConversation(ctx, tweetID)
	if err != nil {
		return twitterErr(twitterActionTweet, err)
	}
	if focal == nil {
		return fmt.Errorf("twitter %s: empty focal tweet for %s", twitterActionTweet, tweetID)
	}
	if len(replies) > limit {
		replies = replies[:limit]
	}
	out.Tweets = mapTweets([]*twitter.Tweet{focal})
	out.Replies = mapTweets(replies)
	return nil
}

// dropPromoted removes ads. go-twitter (>= v0.8.3) keeps promoted timeline
// entries and marks them instead of dropping them.
func dropPromoted(ts []*twitter.Tweet) []*twitter.Tweet {
	out := make([]*twitter.Tweet, 0, len(ts))
	for _, t := range ts {
		if t != nil && !t.Promoted {
			out = append(out, t)
		}
	}
	return out
}

// userTimeline restores the v0.7.2 content of a handle's tweet list, which go-twitter
// (>= v0.8.3) widened: promoted entries are dropped; conversation-module members by
// other authors are dropped (retweets carry the retweeter as author and stay); and
// the pinned tweet is dropped only when it is older than the page's chronological
// window. go-twitter marks a tweet Pinned even when the same id also arrives in the
// stream, so an unconditional drop would lose the newest tweet when it is pinned.
// Ground truth for the window is CreatedAt; a pinned tweet with no time, or with no
// non-pinned tweet to compare against, is kept.
func userTimeline(ts []*twitter.Tweet, handle string) []*twitter.Tweet {
	var oldest time.Time
	for _, t := range ts {
		if t != nil && !t.Pinned && !t.CreatedAt.IsZero() && (oldest.IsZero() || t.CreatedAt.Before(oldest)) {
			oldest = t.CreatedAt
		}
	}
	out := make([]*twitter.Tweet, 0, len(ts))
	for _, t := range dropPromoted(ts) {
		if t.AuthorHandle != "" && !strings.EqualFold(t.AuthorHandle, handle) {
			continue
		}
		if t.Pinned && !oldest.IsZero() && !t.CreatedAt.IsZero() && t.CreatedAt.Before(oldest) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// twitterErr wraps a go-twitter error for the tool result. An ErrLeaseIdentity
// means the account service stated a TLS profile name this build's go-stealth does
// not know: every lease is skipped, so every X call fails. That is a version skew
// between services, invisible in the tool error alone, so it is logged with its fix.
func twitterErr(action string, err error) error {
	if errors.Is(err, twitter.ErrLeaseIdentity) {
		slog.Warn("twitter: account service states a browser identity this build cannot present; "+
			"every lease is skipped until go-stealth behind the account service and go-search agree on the TLS profile names",
			slog.String("action", action), slog.Any("error", err))
	}
	return fmt.Errorf("twitter %s: %w", action, err)
}

// truncate caps xs at limit; go-twitter treats limit as a page-size hint.
func truncate[T any](xs []T, limit int) []T {
	if limit >= 0 && len(xs) > limit {
		return xs[:limit]
	}
	return xs
}

func mapTweets(ts []*twitter.Tweet) []engine.TweetItem {
	items := make([]engine.TweetItem, 0, len(ts))
	for _, t := range ts {
		if t == nil {
			continue
		}
		var created string
		if !t.CreatedAt.IsZero() {
			created = t.CreatedAt.UTC().Format(time.RFC3339)
		}
		items = append(items, engine.TweetItem{
			ID:        t.ID,
			AuthorID:  t.AuthorID,
			Author:    t.AuthorHandle,
			Text:      t.Text,
			URL:       "https://x.com/i/status/" + t.ID,
			Likes:     t.Likes,
			Retweets:  t.Retweets,
			Replies:   t.ReplyCount,
			Views:     t.Views,
			CreatedAt: created,
		})
	}
	return items
}

func mapTwitterUser(u *twitter.TwitterUser) engine.TwitterUserItem {
	if u == nil {
		return engine.TwitterUserItem{}
	}
	return engine.TwitterUserItem{
		ID:        u.ID,
		Handle:    u.Handle,
		Name:      u.DisplayName,
		Bio:       u.Bio,
		Followers: u.Followers,
		Following: u.Following,
		Tweets:    u.TweetCount,
		Verified:  u.IsVerified,
		URL:       "https://x.com/" + u.Handle,
	}
}
