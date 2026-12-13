package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	stealth "github.com/anatolykoptev/go-stealth"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

const (
	defaultPerPage   = 10               // default per_page for GitHub search APIs
	ghErrorBodyLimit = 1024             // max bytes to read from error response
	maxRateLimitWait = 30 * time.Second // do not block longer than this for a rate limit reset
)

// githubAPIError reads the response body and builds a descriptive error.
func githubAPIError(resp *http.Response, context string) error {
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, ghErrorBodyLimit))
	var parsed struct {
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Message != "" {
		detail := parsed.Message
		if len(parsed.Errors) > 0 && parsed.Errors[0].Message != "" {
			detail += ": " + parsed.Errors[0].Message
		}
		return fmt.Errorf("%s: HTTP %d — %s", context, resp.StatusCode, detail)
	}
	return fmt.Errorf("%s: HTTP %d", context, resp.StatusCode)
}

// newGitHubRequest creates an HTTP request with standard GitHub API headers.
func newGitHubRequest(ctx context.Context, method, url string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", engine.UserAgentBot)
	if engine.Cfg.GithubToken != "" {
		req.Header.Set("Authorization", "Bearer "+engine.Cfg.GithubToken)
	}
	return req, nil
}

// newGitHubCodeSearchRequest creates an HTTP request with text-match Accept header.
func newGitHubCodeSearchRequest(ctx context.Context, url string) (*http.Request, error) {
	req, err := newGitHubRequest(ctx, http.MethodGet, url)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github.text-match+json")
	return req, nil
}

// ghCodeSearchResponse is the GitHub Code Search API response.
type ghCodeSearchResponse struct {
	TotalCount        int                `json:"total_count"`
	IncompleteResults bool               `json:"incomplete_results"`
	Items             []ghCodeSearchItem `json:"items"`
}

type ghCodeSearchItem struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	HTMLURL    string `json:"html_url"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	TextMatches []struct {
		Fragment string `json:"fragment"`
	} `json:"text_matches"`
}

// GitHubCodeSearchResponse is the result of a GitHub Code Search API call.
type GitHubCodeSearchResponse struct {
	Results           []engine.SearxngResult
	TotalCount        int
	IncompleteResults bool
	Query             string
}

// normalizePerPage clamps per_page to the GitHub-allowed range 1..100.
func normalizePerPage(perPage int) int {
	if perPage <= 0 {
		return defaultPerPage
	}
	if perPage > 100 {
		return 100
	}
	return perPage
}

// normalizePage ensures GitHub API pages start at 1.
func normalizePage(page int) int {
	if page <= 0 {
		return 1
	}
	return page
}

// buildGitHubCodeSearchQuery constructs the q parameter for the GitHub Code Search API.
// It normalizes repo identifiers, validates them, and appends repo:/language:
// qualifiers only when they are not already present in the user-supplied query.
func buildGitHubCodeSearchQuery(query string, repos []string, language string) (string, error) {
	q, err := addRepoQualifiers(query, repos)
	if err != nil {
		return "", err
	}
	q = addLanguageQualifier(q, language)
	return q, nil
}

// addRepoQualifiers appends repo: qualifiers for included repos.
func addRepoQualifiers(q string, repos []string) (string, error) {
	for _, r := range repos {
		normalized, err := NormalizeGitHubRepo(r)
		if err != nil {
			return "", fmt.Errorf("invalid repo %q: %w", r, err)
		}
		if hasRepoQualifier(q, normalized) {
			continue
		}
		q = appendQualifier(q, "repo", normalized)
	}
	return q, nil
}

// addLanguageQualifier appends a language: qualifier if not already present.
func addLanguageQualifier(q, language string) string {
	if language != "" && !hasLanguageQualifier(q, language) {
		q = appendQualifier(q, "language", language)
	}
	return q
}

// appendQualifier appends a qualifier to a query string, handling empty query.
func appendQualifier(q, qualifier, value string) string {
	if q == "" {
		return qualifier + ":" + value
	}
	return q + " " + qualifier + ":" + value
}

// validateGitHubCodeSearchSortOrder validates sort/order for the GitHub Code Search API.
// Code search supports only sort=indexed; order must be asc or desc.
func validateGitHubCodeSearchSortOrder(sort, order string) (string, string, error) {
	if sort != "" && sort != "indexed" {
		return "", "", fmt.Errorf("invalid sort %q: code search supports only 'indexed'", sort)
	}
	order = strings.ToLower(order)
	if order != "" && order != "asc" && order != "desc" {
		return "", "", fmt.Errorf("invalid order %q: must be 'asc' or 'desc'", order)
	}
	if order != "" && sort == "" {
		return "", "", fmt.Errorf("order %q requires sort to be set", order)
	}
	return sort, order, nil
}

// buildGitHubCodeSearchURL builds the GitHub Code Search API URL with the given parameters.
func buildGitHubCodeSearchURL(q, sort, order string, perPage, page int) string {
	values := url.Values{
		"q":        {q},
		"per_page": {strconv.Itoa(perPage)},
		"page":     {strconv.Itoa(page)},
	}
	if sort != "" {
		values.Set("sort", sort)
	}
	if order != "" {
		values.Set("order", order)
	}
	return "https://api.github.com/search/code?" + values.Encode()
}

// SearchGitHubCode searches code within the given repos using the GitHub Code Search API.
// Results are cached for CacheTTL to avoid repeated GitHub API calls for the same query.
func SearchGitHubCode(ctx context.Context, query string, repos []string, sort, order, language string, perPage, page int) (GitHubCodeSearchResponse, error) {
	page = normalizePage(page)
	perPage = normalizePerPage(perPage)

	q, err := buildGitHubCodeSearchQuery(query, repos, language)
	if err != nil {
		return GitHubCodeSearchResponse{}, err
	}

	sort, order, err = validateGitHubCodeSearchSortOrder(sort, order)
	if err != nil {
		return GitHubCodeSearchResponse{}, err
	}

	key := githubCodeSearchCacheKey(q, sort, order, perPage, page)
	return engine.CacheGetOrLoadJSON(ctx, key, func(ctx context.Context) (GitHubCodeSearchResponse, error) {
		data, err := fetchCodeSearchPage(ctx, q, sort, order, perPage, page)
		if err != nil {
			return GitHubCodeSearchResponse{}, err
		}
		return GitHubCodeSearchResponse{
			Results:           convertCodeSearchItems(data.Items),
			TotalCount:        data.TotalCount,
			IncompleteResults: data.IncompleteResults,
			Query:             q,
		}, nil
	})
}

// githubCodeSearchCacheKey builds a deterministic cache key from the resolved query.
func githubCodeSearchCacheKey(q, sort, order string, perPage, page int) string {
	return engine.CacheKey(
		"github:code:search",
		q,
		sort,
		order,
		strconv.Itoa(perPage),
		strconv.Itoa(page),
	)
}

// fetchCodeSearchPage calls the GitHub Code Search API for a single page.
func fetchCodeSearchPage(ctx context.Context, q, sort, order string, perPage, page int) (ghCodeSearchResponse, error) {
	apiURL := buildGitHubCodeSearchURL(q, sort, order, perPage, page)

	pageCtx, cancel := context.WithTimeout(ctx, engine.Cfg.FetchTimeout)
	defer cancel()

	req, err := newGitHubCodeSearchRequest(pageCtx, apiURL)
	if err != nil {
		return ghCodeSearchResponse{}, err
	}

	resp, err := doGitHubCodeSearchRequest(pageCtx, req)
	if err != nil {
		return ghCodeSearchResponse{}, err
	}
	defer resp.Body.Close()

	var data ghCodeSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return ghCodeSearchResponse{}, err
	}
	return data, nil
}

// convertCodeSearchItems converts API items into results.
func convertCodeSearchItems(items []ghCodeSearchItem) []engine.SearxngResult {
	pageResults := make([]engine.SearxngResult, 0, len(items))
	for _, item := range items {
		if item.HTMLURL == "" {
			continue
		}
		pageResults = append(pageResults, itemToSearxngResult(item))
	}
	return pageResults
}

// itemToSearxngResult converts a GitHub code search API item into a SearxngResult.
func itemToSearxngResult(item ghCodeSearchItem) engine.SearxngResult {
	return engine.SearxngResult{
		Title:   buildCodeSearchTitle(item),
		URL:     item.HTMLURL,
		Content: buildCodeSearchContent(item),
		Metadata: map[string]string{
			"repo": item.Repository.FullName,
			"path": item.Path,
		},
	}
}

// doGitHubCodeSearchRequest executes the GitHub Code Search request with
// rate-limit-aware retrying. It respects Retry-After and X-RateLimit-Reset
// headers, avoids waiting for far-future resets, and falls back to the
// standard retry policy for transient network/server errors.
func doGitHubCodeSearchRequest(ctx context.Context, req *http.Request) (*http.Response, error) {
	cfg := fetch.DefaultRetryConfig
	backoff := cfg.InitialWait

	for attempt := 0; attempt <= cfg.MaxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		resp, err := engine.HTTPClient().Do(req)
		var d ghRetryDecision
		if err != nil {
			d = decideGitHubTransportError(err, attempt, cfg.MaxRetries)
		} else {
			d = decideGitHubResponse(resp, attempt, cfg.MaxRetries)
		}
		if d.err != nil {
			return nil, d.err
		}
		if d.done {
			return resp, nil
		}

		wait := d.wait
		if d.useBackoff {
			wait = backoff
		}
		// A zero rate-limit wait retries at once, without a ctx check.
		if wait > 0 || d.useBackoff {
			if err := waitOrDone(ctx, wait); err != nil {
				return nil, err
			}
		}
		if d.useBackoff {
			backoff = nextBackoff(backoff, cfg)
		}
	}

	return nil, errors.New("github code search: max retries exceeded")
}

// ghRetryDecision is the outcome of one GitHub Code Search attempt: return the
// response (done), fail (err), or retry after wait / the exponential backoff.
type ghRetryDecision struct {
	done       bool
	err        error
	wait       time.Duration
	useBackoff bool
}

// decideGitHubTransportError retries retryable transport errors until the
// budget is spent; anything else is returned as is.
func decideGitHubTransportError(err error, attempt, maxRetries int) ghRetryDecision {
	if attempt == maxRetries || !stealth.IsRetryable(err) {
		return ghRetryDecision{err: err}
	}
	return ghRetryDecision{useBackoff: true}
}

// decideGitHubResponse classifies a response. It closes the body when the
// request is retried; terminal API errors consume it.
func decideGitHubResponse(resp *http.Response, attempt, maxRetries int) ghRetryDecision {
	if resp.StatusCode == http.StatusOK {
		return ghRetryDecision{done: true}
	}

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		wait, ok := githubRateLimitWait(resp)
		if !ok {
			return ghRetryDecision{err: githubAPIError(resp, "github code search")}
		}
		resp.Body.Close()

		if attempt == maxRetries || wait > maxRateLimitWait {
			return ghRetryDecision{err: githubRateLimitError(resp)}
		}
		return ghRetryDecision{wait: max(wait, 0)}
	}

	if stealth.IsRetryableStatus(resp.StatusCode) {
		if attempt == maxRetries {
			return ghRetryDecision{err: githubAPIError(resp, "github code search")}
		}
		resp.Body.Close()
		return ghRetryDecision{useBackoff: true}
	}

	return ghRetryDecision{err: githubAPIError(resp, "github code search")}
}

// githubRateLimitWait extracts the suggested wait from a rate-limited response.
// It returns (wait, true) if Retry-After or X-RateLimit-Reset are present.
func githubRateLimitWait(resp *http.Response) (time.Duration, bool) {
	if resp.Header.Get("Retry-After") != "" {
		return stealth.ParseRetryAfter(resp), true
	}
	if h := resp.Header.Get("X-RateLimit-Reset"); h != "" {
		ts, err := strconv.ParseInt(h, 10, 64)
		if err == nil {
			return time.Until(time.Unix(ts, 0)), true
		}
	}
	return 0, false
}

// githubRateLimitError builds a descriptive error for 403/429 rate-limit responses.
func githubRateLimitError(resp *http.Response) error {
	var details []string
	wait := stealth.ParseRetryAfter(resp)
	if wait > 0 {
		details = append(details, fmt.Sprintf("retry after %s", wait))
	}
	if h := resp.Header.Get("X-RateLimit-Reset"); h != "" {
		ts, err := strconv.ParseInt(h, 10, 64)
		if err == nil {
			details = append(details, fmt.Sprintf("rate limit resets at %s", time.Unix(ts, 0).Format(time.RFC3339)))
		}
	}
	msg := "rate limit exceeded"
	if len(details) > 0 {
		msg += " (" + strings.Join(details, ", ") + ")"
	}
	return fmt.Errorf("github code search: HTTP %d — %s", resp.StatusCode, msg)
}

// waitOrDone sleeps for d or until ctx is cancelled.
func waitOrDone(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// nextBackoff computes the next exponential backoff, capped at cfg.MaxWait.
func nextBackoff(current time.Duration, cfg fetch.RetryConfig) time.Duration {
	next := time.Duration(float64(current) * cfg.Multiplier)
	if next > cfg.MaxWait {
		return cfg.MaxWait
	}
	return next
}

// buildCodeSearchTitle builds a display title for a GitHub code search result.
// Format: "filename — repo/path" with path shortening if the title exceeds 120 chars.
func buildCodeSearchTitle(item ghCodeSearchItem) string {
	const maxTitleLen = 120
	title := fmt.Sprintf("%s — %s/%s", item.Name, item.Repository.FullName, item.Path)
	if len(title) <= maxTitleLen {
		return title
	}
	pathParts := strings.Split(item.Path, "/")
	if len(pathParts) > 2 {
		return fmt.Sprintf("%s — .../%s", item.Name, strings.Join(pathParts[len(pathParts)-2:], "/"))
	}
	return title
}

// buildCodeSearchContent joins text-match fragments into a content snippet.
func buildCodeSearchContent(item ghCodeSearchItem) string {
	const maxFragLen = 300
	const maxContentLen = 600

	var fragments []string
	for _, tm := range item.TextMatches {
		frag := strings.TrimSpace(tm.Fragment)
		if frag == "" {
			continue
		}
		if len(frag) > maxFragLen {
			frag = frag[:maxFragLen-3] + "..."
		}
		fragments = append(fragments, frag)
	}
	content := strings.Join(fragments, " | ")
	if content == "" {
		return "File: " + item.Path
	}
	if len(content) > maxContentLen {
		return content[:maxContentLen-3] + "..."
	}
	return content
}

// ghRepoSearchPerPage is the per-page cap for the /search/repositories endpoint.
const ghRepoSearchPerPage = 30

// Score assignment for GitHub repo search results: top repo gets ghRepoTopScore,
// declining by ghRepoScoreStep per position, floored at ghRepoMinScore.
// These rank above SERP results (RRF scores ~0.01-0.05) so repos appear in
// the top of raw_web_search source=code output after the sort-by-score merge.
const (
	ghRepoTopScore  = 0.5
	ghRepoScoreStep = 0.01
	ghRepoMinScore  = 0.1
)

// SearchGitHubRepos searches GitHub for repositories matching query and returns
// them as SearxngResult (title=full_name, url=html_url, content=description).
// Unlike SearchGitHubCode (which returns file-level code fragments), this returns
// repository-level links — what raw_web_search needs for source=code, since an
// agent using raw wants repo links to explore, not code snippets to read inline.
//
// sort may be "stars", "forks", "updated", or "" for relevance (GitHub default).
// Results are NOT cached (repo search is low-volume; code search cache covers
// the high-volume research path).
func SearchGitHubRepos(ctx context.Context, query, sort string) ([]engine.SearxngResult, error) {
	values := url.Values{
		"q":        {query},
		"per_page": {strconv.Itoa(ghRepoSearchPerPage)},
	}
	if sort != "" {
		values.Set("sort", sort)
	}
	apiURL := "https://api.github.com/search/repositories?" + values.Encode()

	pageCtx, cancel := context.WithTimeout(ctx, engine.Cfg.FetchTimeout)
	defer cancel()

	req, err := newGitHubRequest(pageCtx, http.MethodGet, apiURL)
	if err != nil {
		return nil, err
	}

	// doGitHubCodeSearchRequest is generic GitHub-API retry/rate-limit handling
	// (despite the name, it works for any GitHub API endpoint).
	resp, err := doGitHubCodeSearchRequest(pageCtx, req)
	if err != nil {
		return nil, fmt.Errorf("github repo search: %w", err)
	}
	defer resp.Body.Close()

	var raw struct {
		TotalCount int `json:"total_count"`
		Items      []struct {
			FullName    string `json:"full_name"`
			Description string `json:"description"`
			Stars       int    `json:"stargazers_count"`
			Language    string `json:"language"`
			HTMLURL     string `json:"html_url"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("github repo search: decode: %w", err)
	}

	results := make([]engine.SearxngResult, 0, len(raw.Items))
	// Assign a descending score so repos rank above SERP results (RRF scores
	// are typically 0.01-0.05). GitHub API returns items already sorted by
	// the requested sort key (stars/forks/updated), so a linearly-decreasing
	// score preserves that order in a sort-by-score merge. Top repo = 0.5,
	// declining by 0.01 per position, floor at 0.1.
	for i, item := range raw.Items {
		if item.HTMLURL == "" {
			continue
		}
		title := item.FullName
		content := item.Description
		if content == "" {
			content = item.Language
		}
		score := ghRepoTopScore - float64(i)*ghRepoScoreStep
		if score < ghRepoMinScore {
			score = ghRepoMinScore
		}
		results = append(results, engine.SearxngResult{
			Title:   title,
			URL:     item.HTMLURL,
			Content: content,
			Score:   score,
			Metadata: map[string]string{
				"repo":   item.FullName,
				"stars":  strconv.Itoa(item.Stars),
				"source": "github_repo_search",
			},
		})
	}
	return results, nil
}
