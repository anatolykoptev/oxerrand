package sources

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/anatolykoptev/go-engine/websearch"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

const (
	stackExchangeResultLimit = 10
	stackExchangeAPIBase     = "https://api.stackexchange.com/2.3"
	stackExchangeDailyLimit  = 300
	stackExchangeOrderByDesc = "desc"
)

// stackExchangeDaily tracks daily request count across all Stack Exchange
// sites (the unauthenticated quota is shared per caller IP).
var stackExchangeDaily struct {
	count atomic.Int64
	day   atomic.Int32
}

func stackExchangeCheckLimit() bool {
	today := int32(time.Now().UTC().YearDay()) //nolint:gosec // YearDay ≤366, safe int32
	if stored := stackExchangeDaily.day.Load(); stored != today {
		stackExchangeDaily.day.CompareAndSwap(stored, today)
		stackExchangeDaily.count.Store(0)
	}
	return stackExchangeDaily.count.Add(1) <= stackExchangeDailyLimit
}

// SearchStackOverflow queries the Stack Exchange API for Stack Overflow.
func SearchStackOverflow(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	return searchStackExchange(ctx, query, "stackoverflow")
}

// SearchAskUbuntu queries the Stack Exchange API for Ask Ubuntu.
func SearchAskUbuntu(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	return searchStackExchange(ctx, query, "askubuntu")
}

// SearchSuperUser queries the Stack Exchange API for Super User.
func SearchSuperUser(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	return searchStackExchange(ctx, query, "superuser")
}

// searchStackExchange queries the Stack Exchange API v2.3 directly (no proxy
// needed). Returns results converted to engine.SearxngResult for pipeline
// integration.
func searchStackExchange(ctx context.Context, query, site string) ([]engine.SearxngResult, error) {
	if !stackExchangeCheckLimit() {
		return nil, nil
	}

	u := fmt.Sprintf("%s/search/advanced?%s", stackExchangeAPIBase, url.Values{
		"q":        {query},
		"site":     {site},
		"order":    {stackExchangeOrderByDesc},
		"sort":     {"relevance"},
		"pagesize": {strconv.Itoa(stackExchangeResultLimit)},
		"filter":   {"withbody"},
	}.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: build request: %w", site, err)
	}
	req.Header.Set("User-Agent", engine.UserAgentBot)

	resp, err := engine.HTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: request: %w", site, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: status %d", site, resp.StatusCode)
	}

	body, err := stackExchangeReadBody(resp)
	if err != nil {
		return nil, fmt.Errorf("%s: read body: %w", site, err)
	}

	results, err := websearch.ParseStackOverflowJSON(body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", site, err)
	}
	if len(results) > stackExchangeResultLimit {
		results = results[:stackExchangeResultLimit]
	}

	out := make([]engine.SearxngResult, 0, len(results))
	for _, r := range results {
		out = append(out, engine.SearxngResult{
			Title:   r.Title,
			URL:     r.URL,
			Content: r.Content,
			Score:   r.Score,
		})
	}

	slog.Debug(site+": search complete",
		slog.String("query", query),
		slog.Int("results", len(out)),
	)
	return out, nil
}

// stackExchangeReadBody handles gzip-compressed responses (the Stack Exchange
// API always gzips).
func stackExchangeReadBody(resp *http.Response) ([]byte, error) {
	if resp.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("gzip open: %w", err)
		}
		defer gz.Close()
		return io.ReadAll(gz)
	}
	return io.ReadAll(resp.Body)
}
