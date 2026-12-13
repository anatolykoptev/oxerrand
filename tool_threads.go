package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	threads "github.com/anatolykoptev/go-threads"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

const (
	threadsDefaultLimit = 10
	threadsMaxLimit     = 25

	threadsActionSearchPosts = "search_posts"
	threadsActionSearchUsers = "search_users"
	threadsActionUser        = "user"
	threadsActionUserThreads = "user_threads"
	threadsActionThread      = "thread"
)

// threadsAPI is the go-threads surface the tool uses; *threads.Client satisfies it.
type threadsAPI interface {
	SearchPosts(ctx context.Context, query string, opts threads.SearchPostsOpts) ([]*threads.Thread, error)
	SearchUsers(ctx context.Context, query string, count int) ([]*threads.ThreadsUser, error)
	GetUser(ctx context.Context, username string) (*threads.ThreadsUser, error)
	GetUserThreads(ctx context.Context, username string, count int) ([]*threads.Thread, error)
	GetThread(ctx context.Context, username, postCode string) (*threads.Thread, []*threads.Thread, error)
}

var threadsPostURLRe = regexp.MustCompile(`(?i)^https?://(?:www\.)?threads\.(?:net|com)/@([A-Za-z0-9._]+)/post/([A-Za-z0-9_-]+)`)

// threadsInitErr records a threads.NewClient failure from initEngine so the
// tool error can blame the real cause instead of "THREADS_WOWA_URL not set".
var threadsInitErr error

func registerThreads(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "threads",
		Description: "Threads (threads.com, Meta) toolkit, dispatched via `action`: " +
			"search_posts: keyword search over posts, mode=top (default) or recent — what people are saying about a topic. " +
			"search_users: find accounts by name. user: profile of a handle. user_threads: a handle's recent posts. " +
			"thread: a post and its replies by URL. Runs through a logged-in browser session; read-only.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, threadsHandler)
}

func threadsHandler(ctx context.Context, _ *mcp.CallToolRequest, in engine.ThreadsInput) (*mcp.CallToolResult, engine.ThreadsOutput, error) {
	// Check the concrete pointer BEFORE converting to the interface: a nil
	// *threads.Client inside a threadsAPI is a non-nil interface.
	if engine.Cfg.Threads == nil {
		if threadsInitErr != nil {
			return nil, engine.ThreadsOutput{}, fmt.Errorf("threads unavailable: client init failed: %w", threadsInitErr)
		}
		return nil, engine.ThreadsOutput{}, errors.New("threads not configured: THREADS_WOWA_URL not set")
	}
	out, err := runThreads(ctx, engine.Cfg.Threads, in)
	return nil, out, err
}

func runThreads(ctx context.Context, api threadsAPI, in engine.ThreadsInput) (engine.ThreadsOutput, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = threadsDefaultLimit
	}
	limit = min(limit, threadsMaxLimit)
	out := engine.ThreadsOutput{Action: in.Action}
	var err error
	switch in.Action {
	case threadsActionSearchPosts:
		err = threadsSearchPosts(ctx, api, in, limit, &out)
	case threadsActionSearchUsers:
		err = threadsSearchUsers(ctx, api, in, limit, &out)
	case threadsActionUser:
		err = threadsUser(ctx, api, in, &out)
	case threadsActionUserThreads:
		err = threadsUserThreads(ctx, api, in, limit, &out)
	case threadsActionThread:
		err = threadsThread(ctx, api, in, limit, &out)
	default:
		return out, fmt.Errorf("unknown action %q: want %s, %s, %s, %s, %s", in.Action,
			threadsActionSearchPosts, threadsActionSearchUsers, threadsActionUser, threadsActionUserThreads, threadsActionThread)
	}
	return out, err
}

func threadsSearchPosts(ctx context.Context, api threadsAPI, in engine.ThreadsInput, limit int, out *engine.ThreadsOutput) error {
	if in.Query == "" {
		return fmt.Errorf(`action=%q requires "query"`, threadsActionSearchPosts)
	}
	// Intentional strictness (deviates from plan spec, council-authorized):
	// pass mode through so go-threads rejects unknown values instead of the
	// spec's silent-coerce-to-top — same bug class fixed in go-threads#52.
	mode := threads.SearchMode(in.Mode)
	if mode == "" {
		mode = threads.SearchTop
	}
	res, err := api.SearchPosts(ctx, in.Query, threads.SearchPostsOpts{Mode: mode, Count: limit})
	if err != nil {
		return fmt.Errorf("threads %s: %w", threadsActionSearchPosts, err)
	}
	out.Posts = mapThreads(res)
	return nil
}

func threadsSearchUsers(ctx context.Context, api threadsAPI, in engine.ThreadsInput, limit int, out *engine.ThreadsOutput) error {
	if in.Query == "" {
		return fmt.Errorf(`action=%q requires "query"`, threadsActionSearchUsers)
	}
	res, err := api.SearchUsers(ctx, in.Query, limit)
	if err != nil {
		return fmt.Errorf("threads %s: %w", threadsActionSearchUsers, err)
	}
	for _, u := range res {
		out.Users = append(out.Users, mapUser(u))
	}
	return nil
}

func threadsUser(ctx context.Context, api threadsAPI, in engine.ThreadsInput, out *engine.ThreadsOutput) error {
	if in.Username == "" {
		return fmt.Errorf(`action=%q requires "username"`, threadsActionUser)
	}
	u, err := api.GetUser(ctx, in.Username)
	if err != nil {
		return fmt.Errorf("threads %s: %w", threadsActionUser, err)
	}
	mu := mapUser(u)
	out.User = &mu
	return nil
}

func threadsUserThreads(ctx context.Context, api threadsAPI, in engine.ThreadsInput, limit int, out *engine.ThreadsOutput) error {
	if in.Username == "" {
		return fmt.Errorf(`action=%q requires "username"`, threadsActionUserThreads)
	}
	// Not GetUserWithThreads: it swallows the threads error (go-threads#30).
	res, err := api.GetUserThreads(ctx, in.Username, limit)
	if err != nil {
		return fmt.Errorf("threads %s: %w", threadsActionUserThreads, err)
	}
	out.Posts = mapThreads(res)
	return nil
}

func threadsThread(ctx context.Context, api threadsAPI, in engine.ThreadsInput, limit int, out *engine.ThreadsOutput) error {
	m := threadsPostURLRe.FindStringSubmatch(in.URL)
	if m == nil {
		return fmt.Errorf(`action=%q needs a threads post URL (https://www.threads.com/@user/post/CODE), got %q`, threadsActionThread, in.URL)
	}
	mainThread, replies, err := api.GetThread(ctx, m[1], m[2])
	if err != nil {
		return fmt.Errorf("threads %s: %w", threadsActionThread, err)
	}
	if len(replies) > limit {
		replies = replies[:limit]
	}
	out.Posts = mapThreads([]*threads.Thread{mainThread})
	out.Replies = mapThreads(replies)
	return nil
}

func mapThreads(ts []*threads.Thread) []engine.ThreadsPostItem {
	items := make([]engine.ThreadsPostItem, 0, len(ts))
	for _, t := range ts {
		if t == nil || len(t.Items) == 0 {
			continue
		}
		p := t.Items[0]
		// SSR thread items can lack taken_at — emit "" rather than a fake
		// year-0001 timestamp that clients cannot distinguish from real data.
		var created string
		if !p.CreatedAt.IsZero() {
			created = p.CreatedAt.UTC().Format(time.RFC3339)
		}
		items = append(items, engine.ThreadsPostItem{
			URL:         fmt.Sprintf("https://www.threads.com/@%s/post/%s", p.Author.Username, p.Code),
			Author:      p.Author.Username,
			Text:        p.Text,
			CreatedAt:   created,
			Likes:       p.LikeCount,
			Replies:     p.ReplyCount,
			Reposts:     p.RepostCount,
			ChainLength: len(t.Items),
		})
	}
	return items
}

func mapUser(u *threads.ThreadsUser) engine.ThreadsUserItem {
	return engine.ThreadsUserItem{
		Username:  u.Username,
		FullName:  u.FullName,
		Bio:       u.Bio,
		Followers: u.FollowerCount,
		Verified:  u.IsVerified,
		URL:       "https://www.threads.com/@" + u.Username,
	}
}
