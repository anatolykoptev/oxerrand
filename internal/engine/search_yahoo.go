package engine

// Yahoo direct engine: scrapes the HTML results page of search.yahoo.com.
//
// Unlike the vendored go-engine scrapers this adapter lives in go-search, so
// it is wired in Collect (see collectDirectLegs) rather than in go-engine's
// SearchDirect fan-out.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-engine/websearch"
)

const (
	yahooEndpoint = "https://search.yahoo.com/search"
	yahooReferer  = "https://search.yahoo.com/"
	yahooHost     = "yahoo.com"
	// yahooRedirectHost serves the click-tracking wrapper around every organic
	// result link: .../RU=<percent-encoded target>/RK=.../RS=...
	yahooRedirectHost = "r.search.yahoo.com"
	yahooRedirectKey  = "/RU="
	// yahooBlockedStatus is the non-standard status Yahoo answers to clients it
	// has flagged as automated.
	yahooBlockedStatus = 999
	// yahooMaxBodyBytes bounds the SERP we parse. Captured pages are 245-455 KB
	// (decoded); 2 MiB leaves headroom for a rich results page.
	yahooMaxBodyBytes = 2 << 20
	// yahooPrefCookie carries the result language (vl) and the number of
	// results per page (pn). "any" lets Yahoo pick; "ru" is used for Russian
	// queries so the SERP is not an English fallback.
	yahooPrefCookie = "v=1&vm=p&fl=1&vl=lang_%s&pn=10&rw=new&userset=1"
	yahooLangAny    = "any"
	yahooLangRU     = "ru"
	// bingAdClickPath marks Bing-served sponsored links that Yahoo syndicates.
	bingAdHost       = "bing.com"
	bingAdClickPath  = "/aclick"
	bingAdClickPath2 = "/aclk"
	engineYahoo      = "yahoo"
)

// yahooBTF maps our time_range values to Yahoo's btf parameter. Yahoo has no
// year bucket, so "year" is absent and the Yahoo leg is skipped for it.
var yahooBTF = map[string]string{"day": "d", "week": "w", "month": "m"}

// yahooSupportsTimeRange reports whether Yahoo can honour the recency filter.
func yahooSupportsTimeRange(timeRange string) bool {
	if timeRange == "" {
		return true
	}
	_, ok := yahooBTF[timeRange]
	return ok
}

// yahooSearchURL builds the SERP URL for a query.
func yahooSearchURL(query, timeRange string) string {
	args := url.Values{"p": {query}, "iscqry": {""}}
	if btf, ok := yahooBTF[timeRange]; ok {
		args.Set("btf", btf)
	}
	return yahooEndpoint + "?" + args.Encode()
}

// searchYahooDirect fetches and parses one Yahoo results page through d.
// HTTP 429/403/999 and a 200 page carrying no results block at all (consent or
// anti-bot interstitial) are errors; a results page with zero organic hits is
// a legitimate empty.
func searchYahooDirect(ctx context.Context, d search.BrowserDoer, query, language, timeRange string) ([]SearxngResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lang, acceptLang := yahooLangAny, "en-US,en;q=0.9"
	if isRussianQuery(query, language) {
		lang, acceptLang = yahooLangRU, "ru-RU,ru;q=0.9,en;q=0.8"
	}
	headers := websearch.ChromeHeadersFor(d)
	headers["referer"] = yahooReferer
	headers["accept-language"] = acceptLang
	headers["cookie"] = "sB=" + fmt.Sprintf(yahooPrefCookie, lang)

	data, _, status, err := d.Do(http.MethodGet, yahooSearchURL(query, timeRange), headers, nil)
	if err != nil {
		return nil, fmt.Errorf("yahoo request: %w", err)
	}
	switch {
	case status == http.StatusTooManyRequests:
		return nil, tooManyRequests(engineYahoo)
	case status == http.StatusForbidden, status == yahooBlockedStatus:
		return nil, &websearch.ErrRateLimited{Engine: engineYahoo}
	case status != http.StatusOK:
		return nil, fmt.Errorf("yahoo status %d", status)
	case len(data) > yahooMaxBodyBytes:
		// A truncated SERP would parse as a short result list; fail loudly.
		return nil, fmt.Errorf("yahoo body %d bytes exceeds %d", len(data), yahooMaxBodyBytes)
	}
	return parseYahooHTML(data)
}

// parseYahooHTML extracts organic results from a Yahoo SERP. Only blocks
// carrying the algo-sr class are organic: ad modules, "also try" suggestions,
// video/image strips and AI panels are separate modules and never match.
// A page with no result container at all is reported as an error so a
// consent/captcha interstitial is not read as "no results".
func parseYahooHTML(data []byte) ([]SearxngResult, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(data)))
	if err != nil {
		return nil, fmt.Errorf("yahoo parse: %w", err)
	}
	if doc.Find("#results, #web, ol.searchCenterMiddle").Length() == 0 {
		return nil, errors.New("yahoo parse: no results container (consent or anti-bot page)")
	}
	var out []SearxngResult
	doc.Find("div.algo-sr").Each(func(_ int, s *goquery.Selection) {
		if r, ok := parseYahooBlock(s); ok {
			out = append(out, r)
		}
	})
	return out, nil
}

// parseYahooBlock turns one div.algo-sr block into a result. Blocks without a
// usable title, an external http(s) target, or pointing at Yahoo itself or a
// Bing ad click are dropped.
func parseYahooBlock(s *goquery.Selection) (SearxngResult, bool) {
	link := s.Find("div.compTitle a[href]").First()
	href, _ := link.Attr("href")
	target, ok := unwrapYahooURL(href)
	if !ok || isYahooInternalOrAd(target) {
		return SearxngResult{}, false
	}
	title := collapseSpace(link.Find("h3").First().Text())
	if title == "" {
		return SearxngResult{}, false
	}
	return SearxngResult{
		Title:    title,
		URL:      target,
		Content:  collapseSpace(s.Find("div.compText").First().Text()),
		Score:    directScore,
		Metadata: map[string]string{"engine": engineYahoo},
	}, true
}

// unwrapYahooURL returns the real target of a Yahoo result link. Redirect
// wrappers carry the target percent-encoded in the RU= path segment, which is
// decoded exactly once (a target that itself contains escapes, such as a
// Cyrillic Wikipedia path, keeps them). A link that is not a wrapper is
// returned as is when it is http(s). ok is false for anything else.
func unwrapYahooURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	if !strings.EqualFold(u.Hostname(), yahooRedirectHost) {
		return raw, true
	}
	i := strings.Index(raw, yahooRedirectKey)
	if i < 0 {
		return "", false
	}
	enc := raw[i+len(yahooRedirectKey):]
	if end := strings.IndexByte(enc, '/'); end >= 0 {
		enc = enc[:end]
	}
	target, err := url.PathUnescape(enc)
	if err != nil || !isHTTPURL(target) {
		return "", false
	}
	return target, true
}

// isYahooInternalOrAd reports whether a result target is a Yahoo property or a
// Bing sponsored click-through, neither of which is an organic web result.
func isYahooInternalOrAd(target string) bool {
	u, err := url.Parse(target)
	if err != nil {
		return true
	}
	host := strings.ToLower(u.Hostname())
	if host == yahooHost || strings.HasSuffix(host, "."+yahooHost) {
		return true
	}
	if host == bingAdHost || strings.HasSuffix(host, "."+bingAdHost) {
		p := strings.ToLower(u.Path)
		return strings.HasPrefix(p, bingAdClickPath) || strings.HasPrefix(p, bingAdClickPath2)
	}
	return false
}

// isHTTPURL reports whether s starts with an http:// or https:// scheme.
func isHTTPURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// collapseSpace trims s and folds every whitespace run into one space.
func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
