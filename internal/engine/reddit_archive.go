package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// Two requests per read, no retry loop: Arctic Shift is a free public
	// service. The tree limit is enough to fill web_url_read's hard cap on
	// typical threads without turning one page read into a bulk export.
	redditArchiveCommentLimit = 200
	redditArchiveStartBreadth = 20
	redditArchiveStartDepth   = 10

	redditArchiveTruncationNote = "[Comment tree truncated.]"
	redditArchiveMaxResponseLen = 8 << 20
	redditArchiveUserAgent      = "go-search/1.0 (+https://github.com/anatolykoptev/go-search)"

	redditCommentsPathSegment = "comments"
	redditMoreKind            = "more"
	redditHTTPScheme          = "http"
	redditHTTPSScheme         = "https"
)

var (
	errRedditArchiveDisabled  = errors.New("reddit archive is not configured")
	errRedditArchiveEmptyPost = errors.New("reddit archive returned no post")
	errRedditArchiveEmptyData = errors.New("reddit archive returned no comments data")
)

// RedditArchiveThread is the rendered result of one archived Reddit thread.
type RedditArchiveThread struct {
	Title           string
	Content         string
	OutputTruncated bool
}

// RedditArchiveEnabled reports whether web_url_read may use the archive route.
func RedditArchiveEnabled() bool {
	return strings.TrimSpace(cfg.RedditArchiveURL) != ""
}

// RedditThreadIDFromURL extracts the base36 post ID from a Reddit thread URL.
// Only thread-shaped reddit.com URLs and redd.it short links match.
func RedditThreadIDFromURL(rawURL string) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", false
	}
	if !isHTTPOrHTTPSScheme(u.Scheme) {
		return "", false
	}
	host := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
	switch host {
	case "reddit.com", "www.reddit.com", "old.reddit.com", "np.reddit.com", "new.reddit.com":
		return redditThreadIDFromPath(u.Path)
	case "redd.it", "www.redd.it":
		if id, ok := redditThreadIDFromPath(u.Path); ok {
			return id, true
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) == 1 && validBase36ID(parts[0]) {
			return strings.ToLower(parts[0]), true
		}
	}
	return "", false
}

func redditThreadIDFromPath(path string) (string, bool) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) >= 4 && parts[0] == "r" && parts[2] == redditCommentsPathSegment && validBase36ID(parts[3]) {
		return strings.ToLower(parts[3]), true
	}
	if len(parts) >= 2 && parts[0] == redditCommentsPathSegment && validBase36ID(parts[1]) {
		return strings.ToLower(parts[1]), true
	}
	return "", false
}

func isHTTPOrHTTPSScheme(scheme string) bool {
	s := strings.ToLower(scheme)
	return s == redditHTTPScheme || s == redditHTTPSScheme
}

func validBase36ID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return false
		}
	}
	return true
}

// FetchRedditArchiveThread fetches one post and its comment tree from the
// configured Arctic Shift archive and renders it for an agent. maxRunes is the
// caller's output budget; <=0 means no rendering cap.
func FetchRedditArchiveThread(ctx context.Context, postID string, maxRunes int) (*RedditArchiveThread, error) {
	base := strings.TrimSpace(cfg.RedditArchiveURL)
	if base == "" {
		return nil, errRedditArchiveDisabled
	}
	if !validBase36ID(postID) {
		return nil, fmt.Errorf("invalid reddit post id %q", postID)
	}
	post, err := fetchRedditArchivePost(ctx, base, postID)
	if err != nil {
		return nil, err
	}
	comments, err := fetchRedditArchiveComments(ctx, base, postID)
	if err != nil {
		return nil, err
	}
	return renderRedditArchiveThread(post, comments, maxRunes), nil
}

type redditArchivePost struct {
	Title       string `json:"title"`
	Selftext    string `json:"selftext"`
	Author      string `json:"author"`
	Subreddit   string `json:"subreddit"`
	CreatedUTC  int64  `json:"created_utc"`
	Score       int    `json:"score"`
	URL         string `json:"url"`
	NumComments int    `json:"num_comments"`
	IsSelf      bool   `json:"is_self"`
}

type redditArchiveCommentNode struct {
	Kind string                   `json:"kind"`
	Data redditArchiveCommentData `json:"data"`
}

type redditArchiveCommentData struct {
	Body       string               `json:"body"`
	Author     string               `json:"author"`
	Score      int                  `json:"score"`
	CreatedUTC int64                `json:"created_utc"`
	Replies    redditArchiveReplies `json:"replies"`
	Children   []string             `json:"children"`
	Count      int                  `json:"count"`
}

// redditArchiveReplies is either a Reddit Listing object or the empty string
// Reddit uses for a leaf comment.
type redditArchiveReplies struct {
	Children []redditArchiveCommentNode
}

func (r *redditArchiveReplies) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte(`""`)) || bytes.Equal(trimmed, []byte(`null`)) {
		return nil
	}
	var listing struct {
		Data struct {
			Children []redditArchiveCommentNode `json:"children"`
		} `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &listing); err != nil {
		return err
	}
	r.Children = listing.Data.Children
	return nil
}

func fetchRedditArchivePost(ctx context.Context, base, postID string) (redditArchivePost, error) {
	q := url.Values{}
	q.Set("ids", postID)
	endpoint, err := redditArchiveEndpoint(base, q, "api", "posts", "ids")
	if err != nil {
		return redditArchivePost{}, err
	}
	var payload struct {
		Data []redditArchivePost `json:"data"`
	}
	if err := getRedditArchiveJSON(ctx, endpoint, &payload); err != nil {
		return redditArchivePost{}, err
	}
	if len(payload.Data) == 0 {
		return redditArchivePost{}, errRedditArchiveEmptyPost
	}
	return payload.Data[0], nil
}

func fetchRedditArchiveComments(ctx context.Context, base, postID string) ([]redditArchiveCommentNode, error) {
	q := url.Values{}
	q.Set("link_id", postID)
	q.Set("limit", strconv.Itoa(redditArchiveCommentLimit))
	q.Set("start_breadth", strconv.Itoa(redditArchiveStartBreadth))
	q.Set("start_depth", strconv.Itoa(redditArchiveStartDepth))
	endpoint, err := redditArchiveEndpoint(base, q, "api", "comments", "tree")
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data *[]redditArchiveCommentNode `json:"data"`
	}
	if err := getRedditArchiveJSON(ctx, endpoint, &payload); err != nil {
		return nil, err
	}
	if payload.Data == nil {
		return nil, errRedditArchiveEmptyData
	}
	return *payload.Data, nil
}

func redditArchiveEndpoint(base string, q url.Values, elems ...string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("reddit archive base URL: %w", err)
	}
	if !isHTTPOrHTTPSScheme(u.Scheme) {
		return "", fmt.Errorf("reddit archive base URL scheme %q is not http(s)", u.Scheme)
	}
	endpoint := u.JoinPath(elems...)
	endpoint.RawQuery = q.Encode()
	return endpoint.String(), nil
}

func getRedditArchiveJSON(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", redditArchiveUserAgent)
	client := httpClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("reddit archive status %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, redditArchiveMaxResponseLen)).Decode(out)
}

func renderRedditArchiveThread(post redditArchivePost, nodes []redditArchiveCommentNode, maxRunes int) *RedditArchiveThread {
	var b strings.Builder
	title := strings.Join(strings.Fields(html.UnescapeString(post.Title)), " ")
	fmt.Fprintf(&b, "# %s\n\n", title)
	fmt.Fprintf(&b, "r/%s · u/%s · %s · score %d · %d comments\n\n",
		post.Subreddit, archiveAuthor(post.Author), archiveUTCDate(post.CreatedUTC), post.Score, post.NumComments)
	b.WriteString("_Content from the Arctic Shift archive; it may lag live Reddit._\n\n")

	selftext := strings.TrimSpace(strings.ReplaceAll(html.UnescapeString(post.Selftext), "\r\n", "\n"))
	if selftext != "" {
		b.WriteString(selftext)
		b.WriteString("\n\n")
	} else if !post.IsSelf && strings.TrimSpace(post.URL) != "" {
		b.WriteString(strings.TrimSpace(post.URL))
		b.WriteString("\n\n")
	}

	treeTruncated := false
	var walk func([]redditArchiveCommentNode, int)
	walk = func(level []redditArchiveCommentNode, depth int) {
		for _, node := range level {
			if node.Kind == redditMoreKind {
				if node.Data.Count > 0 || len(node.Data.Children) > 0 {
					treeTruncated = true
				}
				continue
			}
			if node.Kind != "t1" {
				continue
			}
			body := cleanArchiveCommentBody(node.Data.Body)
			if body != "" && !isRemovedArchiveComment(body) {
				fmt.Fprintf(&b, "%su/%s (score %d): %s\n", strings.Repeat("  ", depth), archiveAuthor(node.Data.Author), node.Data.Score, body)
			}
			walk(node.Data.Replies.Children, depth+1)
		}
	}
	walk(nodes, 0)

	base := strings.TrimRight(b.String(), "\n")
	content, outputTruncated := fitRedditArchiveContent(base, maxRunes, treeTruncated)
	return &RedditArchiveThread{Title: title, Content: content, OutputTruncated: outputTruncated}
}

func fitRedditArchiveContent(base string, maxRunes int, treeTruncated bool) (string, bool) {
	if maxRunes <= 0 {
		if treeTruncated {
			return base + "\n\n" + redditArchiveTruncationNote, false
		}
		return base, false
	}
	note := "\n\n" + redditArchiveTruncationNote
	baseRunes := len([]rune(base))
	noteRunes := len([]rune(note))
	if !treeTruncated && baseRunes <= maxRunes {
		return base, false
	}
	if treeTruncated && baseRunes+noteRunes <= maxRunes {
		return base + note, false
	}
	if noteRunes >= maxRunes {
		return truncateRunes(base, maxRunes), true
	}
	return truncateRunes(base, maxRunes-noteRunes) + note, true
}

func archiveUTCDate(unix int64) string {
	if unix <= 0 {
		return "unknown date"
	}
	return time.Unix(unix, 0).UTC().Format("2006-01-02")
}

func archiveAuthor(author string) string {
	if strings.TrimSpace(author) == "" {
		return "[deleted]"
	}
	return author
}

func cleanArchiveCommentBody(body string) string {
	body = html.UnescapeString(strings.ReplaceAll(body, "\r\n", "\n"))
	return strings.Join(strings.Fields(body), " ")
}

func isRemovedArchiveComment(body string) bool {
	lower := strings.ToLower(strings.TrimSpace(body))
	return lower == "[removed]" || lower == "[deleted]"
}
