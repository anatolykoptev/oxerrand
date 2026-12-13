package sources

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	ytCookieMaxSize     = 128 * 1024 // 128KB — Netscape files are small
	ytCookieDefaultTTL  = 1 * time.Hour
	ytCookieFileMode    = 0o600
	ytCookieHTTPTimeout = 15 * time.Second
	ytCookieLocalFile   = "yt-cookies.txt"
)

// YTCookieFetcher pulls a Netscape cookies.txt from account service and caches it
// on local disk with a TTL. Thread-safe. A zero-value URL disables the fetcher
// (Path returns "", nil).
type YTCookieFetcher struct {
	url    string
	token  string
	ttl    time.Duration
	client *http.Client

	mu         sync.Mutex
	cachedPath string
	cachedAt   time.Time
}

// NewYTCookieFetcher creates a fetcher. When url is empty the fetcher is
// disabled — Path always returns ("", nil).
func NewYTCookieFetcher(url, token string, ttl time.Duration) *YTCookieFetcher {
	if ttl <= 0 {
		ttl = ytCookieDefaultTTL
	}
	return &YTCookieFetcher{
		url:    url,
		token:  token,
		ttl:    ttl,
		client: &http.Client{Timeout: ytCookieHTTPTimeout},
	}
}

// Path returns the local path to a cookies.txt file usable with yt-dlp.
//   - ("", nil) when the fetcher is disabled (url empty).
//   - (path, nil) on a cache hit or successful fetch.
//   - ("", err) when the fetch fails after the cache has expired.
func (f *YTCookieFetcher) Path(ctx context.Context) (string, error) {
	if f.url == "" {
		return "", nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.cachedPath != "" && time.Since(f.cachedAt) < f.ttl {
		if _, err := os.Stat(f.cachedPath); err == nil {
			return f.cachedPath, nil
		}
		// Cache file gone — fall through to refetch.
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url, nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	if f.token != "" {
		req.Header.Set("Authorization", "Bearer "+f.token)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch cookies: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return "", errors.New("cookies not provisioned")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("cookies fetch: status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, ytCookieMaxSize))
	if err != nil {
		return "", fmt.Errorf("read body: %w", err)
	}
	path := filepath.Join(os.TempDir(), ytCookieLocalFile)
	if err := os.WriteFile(path, data, ytCookieFileMode); err != nil {
		return "", fmt.Errorf("write cache: %w", err)
	}
	f.cachedPath = path
	f.cachedAt = time.Now()
	return path, nil
}

// defaultYTCookieFetcher is the package-level singleton used by
// resolveYtDlpCookies (Task B2). Lazy-init via sync.Once to avoid running env
// lookups at package init.
var (
	defaultYTCookieFetcherOnce sync.Once
	defaultYTCookieFetcher     *YTCookieFetcher
)

// DefaultYTCookieFetcher returns a lazily-initialised fetcher that reads its
// config from YT_COOKIES_URL and GO_SOCIAL_TOKEN env vars at first call.
func DefaultYTCookieFetcher() *YTCookieFetcher {
	defaultYTCookieFetcherOnce.Do(func() {
		defaultYTCookieFetcher = NewYTCookieFetcher(
			os.Getenv("YT_COOKIES_URL"),
			os.Getenv("GO_SOCIAL_TOKEN"),
			ytCookieDefaultTTL,
		)
	})
	return defaultYTCookieFetcher
}
