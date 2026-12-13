package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	engtext "github.com/anatolykoptev/go-engine/text"
	kithttputil "github.com/anatolykoptev/go-kit/httputil"
)

// FetchURLContent extracts main text content from a URL.
// Returns (title, content, error). Runs ox-browser readability in parallel
// with trafilatura; picks the longer result. Falls back to headless Chrome
// for JS-heavy pages when both produce thin content.
func FetchURLContent(ctx context.Context, rawURL string) (title, content string, err error) {
	t0 := time.Now()
	reg.Incr(MetricFetchRequests)
	defer func() {
		if err != nil {
			reg.Incr(MetricFetchErrors)
		}
		if d := time.Since(t0); d > 3*time.Second {
			slog.Info("fetch: slow URL", "url", rawURL, "elapsed", d, "error", err != nil, "len", len(content))
		}
	}()

	// Refuse internal/loopback targets before the cache and before any leg
	// (ox /read, ox /fetch-smart, renderer, go-stealth) can see the URL.
	if gerr := guardFetchURL(ctx, rawURL); gerr != nil {
		return "", "", gerr
	}

	// Check URL content cache.
	if cached, ok := ContentCacheGet(ctx, rawURL); ok {
		return "", cached, nil
	}

	ctx, cancel := context.WithTimeout(ctx, cfg.FetchTimeout)
	defer cancel()

	// Start ox-browser readability in parallel.
	oxCh := startOxRead(ctx, rawURL)

	body, err := fetcherProxy.FetchBody(ctx, rawURL)
	if err != nil {
		return oxFallbackOrError(err, rawURL, cancel, oxCh)
	}

	parsedURL, _ := url.Parse(rawURL)
	result, err := extractorInst.Extract(ctx, body, parsedURL)
	if err != nil {
		return "", "", err
	}

	title = result.Title
	text := strings.TrimSpace(result.Content)

	title, text = mergeOxResult(<-oxCh, title, text)

	maxTokens, cpt := TokenBudget()
	text = sanitizeFetchedText(text)
	text = engtext.TruncateToTokenBudget(text, maxTokens, cpt)
	ContentCacheSet(ctx, rawURL, text)
	return title, text, nil
}

// startOxRead runs ox-browser readability in the background and returns a
// buffered channel that yields exactly one value: the result, or nil when
// ox-browser is not configured, failed or returned no content.
func startOxRead(ctx context.Context, rawURL string) <-chan *oxReadResult {
	oxCh := make(chan *oxReadResult, 1)
	if cfg.OxBrowserURL == "" {
		oxCh <- nil // no ox-browser, unblock immediately
		return oxCh
	}
	go func() {
		res, e := oxReadability(ctx, rawURL)
		if e != nil {
			// F2: emit a distinguishable signal on ErrOpen — previously
			// discarded entirely (no log, no counter). The counter is
			// incremented in oxExecute; this log makes the /read path
			// visible to the operator.
			var oe *oxErrOpen
			if errors.As(e, &oe) {
				slog.Warn("ox-read: breaker open",
					slog.String("url", rawURL),
					slog.String("domain", oe.Domain),
					slog.String("class", oe.Class))
			}
			oxCh <- nil
			return
		}
		if res.Content == "" {
			oxCh <- nil
			return
		}
		oxCh <- &res
	}()
	return oxCh
}

// oxFallbackOrError handles a failed primary fetch: terminal guard refusals
// are returned as-is, otherwise the ox-browser result (if any) substitutes.
func oxFallbackOrError(err error, rawURL string, cancel context.CancelFunc, oxCh <-chan *oxReadResult) (string, string, error) {
	if errors.Is(err, fetch.ErrPermanentlyFailed) {
		reg.Incr(MetricFetchPermanent)
	}
	// A destination-guard refusal is terminal: do not substitute the ox-browser
	// result for a URL go-engine refused to fetch. A name that did not resolve
	// is refused the same way (fail closed): ox-browser could resolve it to
	// somewhere the local lookup never saw.
	if errors.Is(err, fetch.ErrSSRFBlocked) || errors.Is(err, fetch.ErrResolveFailed) {
		cancel()
		<-oxCh // let the parallel /read call finish so nothing outlives the call
		return "", "", err
	}
	// Trafilatura path failed — check if ox-browser succeeded.
	if ox := <-oxCh; ox != nil && len(ox.Content) > 0 {
		maxTokens, cpt := TokenBudget()
		text := sanitizeFetchedText(ox.metaPrefix() + stripLLMFurniture(ox.Content))
		text = engtext.TruncateToTokenBudget(text, maxTokens, cpt)
		return ox.Title, text, nil
	}
	return "", "", httpStatusErr(err, rawURL)
}

// mergeOxResult merges the ox-browser result into the trafilatura extraction:
// pick longer content, but do NOT prefer a gate-fallback
// (extraction_rejected_low_text_ratio) over a clean trafilatura extraction.
// The gate-fallback is the whole document converted to text — it is longer by
// construction but lower quality. When ox wins, its format:"llm" envelope
// (`> ` header, `## Links`, `## Structured Data`) is stripped — it is LLM
// context furniture, not content, and passage CE ranks it on keyword density
// alone. The longer-wins comparison uses the stripped length so the envelope
// cannot bias the pick toward ox. The compact metaPrefix keeps
// published/author/lang context for both extractors' outputs.
func mergeOxResult(ox *oxReadResult, title, text string) (string, string) {
	if ox == nil {
		return title, text
	}
	stripped := stripLLMFurniture(ox.Content)
	if len(stripped) > len(text) && !ox.extractionRejected() {
		text = stripped
		if ox.Title != "" && title == "" {
			title = ox.Title
		}
	}
	if prefix := ox.metaPrefix(); prefix != "" {
		text = prefix + text
	}
	return title, text
}

// fetchPageContentsForQuery fetches URL contents (skipping on depth=fast,
// though pipeline returns early for fast before reaching fetch anyway) and
// fires the research-library persist hook: fetched+sanitized source content
// is exactly the material worth keeping for recurring topics (issue #268).
// The returned map is retrieval-only (CE passages, answer extraction):
// Markdown link destinations are stripped so chunk boundaries never slice
// mid-URL. The cached text itself keeps links for web_url_read.
func fetchPageContentsForQuery(ctx context.Context, query string, top []SearxngResult, opts PipelineOpts) map[string]string {
	if opts.Depth == depthFast {
		return make(map[string]string)
	}
	contents := fetchContentsWithRewriter(ctx, top, opts.URLRewriter)
	for u, c := range contents {
		contents[u] = sanitizeRetrievalText(c)
	}
	if libStore != nil && query != "" && len(contents) > 0 {
		go func() {
			pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), libraryPersistWait)
			defer cancel()
			libraryPersist(pctx, query, top, contents)
		}()
	}
	return contents
}

// fetchContentsWithRewriter fetches URL contents, optionally rewriting URLs before fetch.
func fetchContentsWithRewriter(ctx context.Context, results []SearxngResult, rewriter func(string) string) map[string]string {
	if rewriter == nil {
		return fetchContentsParallel(ctx, results)
	}
	urls := make([]string, len(results))
	for i, r := range results {
		urls[i] = r.URL
	}
	return ParallelFetch(ctx, urls, func(ctx context.Context, originalURL string) (string, error) {
		fetchURL := rewriter(originalURL)
		if strings.Contains(fetchURL, "raw.githubusercontent.com") {
			return FetchRawContent(ctx, fetchURL)
		}
		_, text, err := FetchURLContent(ctx, fetchURL)
		return text, err
	})
}

// fetchContentsParallel fetches text content from URLs in parallel.
func fetchContentsParallel(ctx context.Context, results []SearxngResult) map[string]string {
	urls := make([]string, len(results))
	for i, r := range results {
		urls[i] = r.URL
	}
	return ParallelFetch(ctx, urls, func(ctx context.Context, u string) (string, error) {
		_, t, err := FetchURLContent(ctx, u)
		return t, err
	})
}

// ProxyRequest sends an HTTP request through the residential proxy with retry.
// Falls back to a destination-guarded direct client if no proxy is configured.
func ProxyRequest(ctx context.Context, method, rawURL string, headers map[string]string, body io.Reader) ([]byte, error) {
	bc := fetcherProxy.BrowserClient()
	if bc == nil {
		return proxyRequestDirect(ctx, method, rawURL, headers, body)
	}
	return fetch.RetryDo(ctx, fetch.DefaultRetryConfig, func() ([]byte, error) {
		data, _, status, err := bc.Do(method, rawURL, headers, body)
		if err != nil {
			return nil, err
		}
		if status >= http.StatusBadRequest {
			return nil, fmt.Errorf("proxy request %s: HTTP %d", rawURL, status)
		}
		return data, nil
	})
}

// proxyDirectClient serves ProxyRequest when no proxy is configured. Its callers
// pass URLs that come from a response (a caption URL YouTube returns), so it
// carries the same destination policy as go-engine's fetcher: connect-time dial
// control, every redirect hop, and a pre-request URL check. The shared httpClient
// stays unguarded because it also reaches configured internal services; tests
// that need a loopback server swap this variable.
var proxyDirectClient = newProxyDirectClient()

// newProxyDirectClient builds the guarded client. opts exist for tests, which
// pass a resolver to simulate DNS rebinding; production passes none.
func newProxyDirectClient(opts ...kithttputil.SSRFOption) *http.Client {
	return kithttputil.NewSSRFGuardedClient(&http.Client{Timeout: 15 * time.Second}, opts...)
}

func proxyRequestDirect(ctx context.Context, method, rawURL string, headers map[string]string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := proxyDirectClient.Do(req) //nolint:gosec // URL is caller-provided; guarded client
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
	}
	return io.ReadAll(resp.Body)
}

// garbagePatterns are substrings that indicate the page returned an error page
// disguised as HTTP 200 (soft 404, paywall redirect, etc.).
var garbagePatterns = []string{
	"PAGE NOT FOUND",
	"page not found",
	"404 Not Found",
	"Access Denied",
	"Please enable JavaScript",
	"Enable JavaScript and cookies to continue",
}

const minUsefulContentLen = 50

// IsGarbageContent returns true if content is empty or looks like a soft-404 / error page.
func IsGarbageContent(content string) bool {
	trimmed := strings.TrimSpace(content)
	if len(trimmed) < minUsefulContentLen {
		return true
	}
	for _, p := range garbagePatterns {
		if strings.Contains(trimmed, p) {
			return true
		}
	}
	return false
}

// httpStatusErr wraps HttpStatusError into a human-readable message.
// Other errors are returned as-is.
func httpStatusErr(err error, rawURL string) error {
	var httpErr *fetch.HttpStatusError
	if !errors.As(err, &httpErr) {
		return err
	}
	switch {
	case httpErr.StatusCode == http.StatusNotFound:
		return fmt.Errorf("page not found (404): %s", rawURL)
	case httpErr.StatusCode == http.StatusForbidden:
		return fmt.Errorf("access denied (403): %s", rawURL)
	case httpErr.StatusCode >= http.StatusInternalServerError:
		return fmt.Errorf("server error (%d): %s", httpErr.StatusCode, rawURL)
	default:
		return fmt.Errorf("HTTP %d: %s", httpErr.StatusCode, rawURL)
	}
}
