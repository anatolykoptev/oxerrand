package sources

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// renderSiteDefaultTimeoutSecs is the default render timeout for configured
// regional render sites. Client-side search result widgets often need longer
// than the 8s default used for SERP escalation.
const renderSiteDefaultTimeoutSecs = 15

// renderSitePerSource is the per-site result cap for rendered regional sites.
// Three per site keeps the merged payload balanced alongside API legs and SERP.
const renderSitePerSource = 3

// renderSiteMinTitleLen is the default minimum title length to accept a result.
const renderSiteMinTitleLen = 5

// RenderSiteResultGroups is the number of capture groups a result_re must
// carry: group 1 is the href, group 2 the title HTML. The loader validates
// against the same constant the parser indexes with.
const RenderSiteResultGroups = 2

// Metadata keys and values stamped on every rendered result.
const (
	renderMetaSourceKey   = "source"
	renderMetaSourceValue = "render_site"
)

// Render-site score constants position rendered results below registry API
// results (0.45→0.15) but above SERP RRF results (~0.01-0.05).
const (
	renderSiteTopScore  = 0.35
	renderSiteScoreStep = 0.03
	renderSiteMinScore  = 0.10
)

// Circuit breaker constants. If a site fails renderSiteCBThreshold consecutive
// times, it is skipped for renderSiteCBCooldown to avoid wasting render budget
// on broken sites. The breaker is per-site, in-memory, and resets on success.
const (
	renderSiteCBThreshold = 3
	renderSiteCBCooldown  = 5 * time.Minute
)

// RenderSite describes one configurable site whose search results are
// accessible through browser render. Regexps are compiled once when the
// deployment's vertical data file is loaded.
type RenderSite struct {
	Domain             string
	SearchURL          string
	ResultRe           *regexp.Regexp
	BlockRe            *regexp.Regexp
	HrefRe             *regexp.Regexp
	TitleRe            *regexp.Regexp
	AcceptPathPrefixes []string
	AcceptContains     string
	RejectSuffixes     []string
	StripQueryParams   []string
	MinTitleLen        int
	RenderTimeoutSecs  int
}

// renderSiteCircuitBreaker tracks per-site consecutive failures and skips
// broken sites for a cooldown. Thread-safe via a single mutex.
type renderSiteCircuitBreaker struct {
	mu        sync.Mutex
	failures  map[string]int
	openUntil map[string]time.Time
}

var renderSiteCB = &renderSiteCircuitBreaker{
	failures:  make(map[string]int),
	openUntil: make(map[string]time.Time),
}

const schemeHTTPS = "https"

func (cb *renderSiteCircuitBreaker) allow(domain string) bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if until, ok := cb.openUntil[domain]; ok {
		if time.Now().Before(until) {
			return false
		}
		delete(cb.openUntil, domain)
		delete(cb.failures, domain)
	}
	return true
}

func (cb *renderSiteCircuitBreaker) recordSuccess(domain string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	delete(cb.failures, domain)
	delete(cb.openUntil, domain)
}

func (cb *renderSiteCircuitBreaker) recordFailure(domain string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.failures[domain]++
	if cb.failures[domain] >= renderSiteCBThreshold {
		cb.openUntil[domain] = time.Now().Add(renderSiteCBCooldown)
		slog.Warn("regional render: circuit breaker opened",
			slog.String("site", domain),
			slog.Int("failures", cb.failures[domain]),
			slog.Duration("cooldown", renderSiteCBCooldown))
	}
}

// SearchRenderSites renders the search page of each configured site via
// renderer and extracts search results from the rendered HTML. Sites are
// queried in parallel; errors are logged but do not cancel the group.
func SearchRenderSites(ctx context.Context, query string, sites []RenderSite) []engine.SearxngResult {
	var active []RenderSite
	for _, site := range sites {
		if renderSiteCB.allow(site.Domain) {
			active = append(active, site)
		}
	}
	if len(active) == 0 {
		return nil
	}

	slots := make([][]engine.SearxngResult, len(active))
	var wg sync.WaitGroup
	wg.Add(len(active))
	for i, site := range active {
		go func(idx int, site RenderSite) {
			defer wg.Done()
			results, err := searchOneRenderSite(ctx, site, query)
			if err != nil {
				slog.Warn("regional render: render error",
					slog.String("site", site.Domain),
					slog.Any("error", err))
				renderSiteCB.recordFailure(site.Domain)
				return
			}
			renderSiteCB.recordSuccess(site.Domain)
			slots[idx] = results
		}(i, site)
	}
	wg.Wait()

	var all []engine.SearxngResult
	for _, results := range slots {
		all = append(all, results...)
	}
	return all
}

// searchOneRenderSite renders one site's search page via renderer and extracts
// results using the site's configured regexps.
func searchOneRenderSite(ctx context.Context, site RenderSite, query string) ([]engine.SearxngResult, error) {
	searchURL := strings.ReplaceAll(site.SearchURL, "{q}", url.QueryEscape(query))
	timeoutSecs := site.RenderTimeoutSecs
	if timeoutSecs <= 0 {
		timeoutSecs = renderSiteDefaultTimeoutSecs
	}

	html, err := engine.FetchWithWowaRenderTimeoutWait(ctx, searchURL, timeoutSecs, "networkidle")
	if err != nil {
		return nil, fmt.Errorf("regional render %s: %w", site.Domain, err)
	}
	if html == "" {
		return nil, fmt.Errorf("regional render %s: empty html", site.Domain)
	}
	return parseRenderSiteResults(html, site), nil
}

// renderSiteMatch holds a raw URL and title HTML extracted from search results
// by a configured regexp.
type renderSiteMatch struct {
	url       string
	titleHTML string
}

// parseRenderSiteResults extracts matches with either the single-result
// regexp form or the block/href/title three-regexp form, then applies the
// shared collection pipeline.
func parseRenderSiteResults(html string, site RenderSite) []engine.SearxngResult {
	var matches []renderSiteMatch
	if site.ResultRe != nil {
		raw := site.ResultRe.FindAllStringSubmatch(html, -1)
		matches = make([]renderSiteMatch, 0, len(raw))
		for _, match := range raw {
			if len(match) <= RenderSiteResultGroups {
				continue
			}
			matches = append(matches, renderSiteMatch{url: match[1], titleHTML: match[2]})
		}
	} else if site.BlockRe != nil && site.HrefRe != nil && site.TitleRe != nil {
		blocks := site.BlockRe.FindAllString(html, -1)
		matches = make([]renderSiteMatch, 0, len(blocks))
		for _, block := range blocks {
			hrefMatch := site.HrefRe.FindStringSubmatch(block)
			titleMatch := site.TitleRe.FindStringSubmatch(block)
			if len(hrefMatch) < 2 || len(titleMatch) < 2 {
				continue
			}
			matches = append(matches, renderSiteMatch{url: hrefMatch[1], titleHTML: titleMatch[1]})
		}
	}
	return collectRenderSiteResults(matches, site)
}

// collectRenderSiteResults converts raw regexp matches into scored,
// deduplicated SearxngResult entries. Processing steps per match:
//  1. Decode HTML entities (&amp; → &)
//  2. Resolve the URL against https://<domain> (relative paths become absolute)
//  3. Reject URLs that are not HTTP(S) or whose hostname is not exactly the
//     configured domain — a substring anywhere in the URL must not earn
//     attribution
//  4. Apply configured accept filters
//  5. Apply configured URL normalization
//  6. Deduplicate by final URL
//  7. Strip HTML tags from title, trim, check min length
//  8. Assign descending score, append result with standard metadata
//
// Caps at renderSitePerSource results.
func collectRenderSiteResults(matches []renderSiteMatch, site RenderSite) []engine.SearxngResult {
	if len(matches) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(matches))
	results := make([]engine.SearxngResult, 0, renderSitePerSource)
	minTitleLen := site.MinTitleLen
	if minTitleLen <= 0 {
		minTitleLen = renderSiteMinTitleLen
	}

	base := url.URL{Scheme: schemeHTTPS, Host: site.Domain}
	for _, match := range matches {
		if len(results) >= renderSitePerSource {
			break
		}

		rawURL := strings.ReplaceAll(match.url, "&amp;", "&")
		u, err := base.Parse(rawURL)
		if err != nil {
			continue
		}
		if u.Scheme != "http" && u.Scheme != schemeHTTPS {
			continue
		}
		if !strings.EqualFold(u.Hostname(), site.Domain) {
			continue
		}
		rawURL = u.String()
		if !acceptRenderSiteURL(site, rawURL) {
			continue
		}
		rawURL = normalizeRenderSiteURL(site, rawURL)

		if seen[rawURL] {
			continue
		}
		seen[rawURL] = true

		title := strings.TrimSpace(stripRenderSiteTags(match.titleHTML))
		if len(title) < minTitleLen {
			continue
		}

		pos := len(results)
		score := renderSiteTopScore - float64(pos)*renderSiteScoreStep
		if score < renderSiteMinScore {
			score = renderSiteMinScore
		}
		results = append(results, engine.SearxngResult{
			Title:   title,
			URL:     rawURL,
			Content: fmt.Sprintf("%s: %s", site.Domain, title),
			Score:   score,
			Metadata: map[string]string{
				renderMetaSourceKey: renderMetaSourceValue,
				"site":              site.Domain,
			},
		})
	}
	return results
}

func acceptRenderSiteURL(site RenderSite, rawURL string) bool {
	lower := strings.ToLower(rawURL)
	for _, suffix := range site.RejectSuffixes {
		if strings.HasSuffix(lower, strings.ToLower(suffix)) {
			return false
		}
	}
	if site.AcceptContains != "" && !strings.Contains(rawURL, site.AcceptContains) {
		return false
	}
	if len(site.AcceptPathPrefixes) == 0 {
		return true
	}
	for _, prefix := range site.AcceptPathPrefixes {
		if strings.HasPrefix(rawURL, "https://"+site.Domain+prefix) {
			return true
		}
	}
	return false
}

func normalizeRenderSiteURL(site RenderSite, rawURL string) string {
	if len(site.StripQueryParams) == 0 {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	query := u.Query()
	changed := false
	for _, param := range site.StripQueryParams {
		if query.Has(param) {
			query.Del(param)
			changed = true
		}
	}
	if !changed {
		return rawURL
	}
	u.RawQuery = query.Encode()
	return u.String()
}

// stripRenderSiteTags removes all HTML tags from a string, leaving only text.
func stripRenderSiteTags(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch r {
		case '<':
			inTag = true
		case '>':
			inTag = false
		default:
			if !inTag {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}
