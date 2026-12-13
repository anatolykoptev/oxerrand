//nolint:goconst
package fetch

import (
	"bytes"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"unicode"

	"github.com/PuerkitoBio/goquery"
)

// blockSig classifies the blocking signal from an HTTP response.
type blockSig int

const (
	sigNone blockSig = iota
	sigHard          // 403/429/503, CF challenge, PerimeterX/DataDome/Imperva markers
	sigSoft          // 200 OK + body < 512 bytes + text/html (suspect minimal block page)
	sigTLS           // connection-level error (often anti-bot TCP reset)
)

// softBlockBodyThreshold is the maximum body size (bytes) for a 200 OK response
// to be considered a soft block page. Real HTML pages are typically >1KB.
const softBlockBodyThreshold = 512

const (
	interstitialMaxBodyBytes    = 16 * 1024
	interstitialMaxVisibleChars = 400
)

var ErrInterstitial = errors.New("fetch: anti-bot interstitial")

var interstitialHeadings = map[string]struct{}{
	normalizeInterstitialText("Prove your humanity"):                     {},
	normalizeInterstitialText("You've been blocked by network security"): {},
}

func interstitialError(rawURL string, status int, body []byte, contentType string) error {
	if !isInterstitialHTML(body, contentType) {
		return nil
	}
	return fmt.Errorf("%w (HTTP %d): %s", ErrInterstitial, status, rawURL)
}

func isInterstitialHTML(body []byte, contentType string) bool {
	if len(body) == 0 || len(body) > interstitialMaxBodyBytes || !isHTMLResponse(contentType, body) {
		return false
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return false
	}
	doc.Find("script,style,noscript,template").Remove()
	if visibleInterstitialTextLen(doc.Text()) > interstitialMaxVisibleChars {
		return false
	}
	matched := false
	doc.Find("title,h1,h2,h3,h4,h5,h6").EachWithBreak(func(_ int, sel *goquery.Selection) bool {
		_, matched = interstitialHeadings[normalizeInterstitialText(sel.Text())]
		return !matched
	})
	return matched
}

func visibleInterstitialTextLen(text string) int {
	count := 0
	for _, r := range text {
		if !unicode.IsSpace(r) {
			count++
		}
	}
	return count
}

func normalizeInterstitialText(s string) string {
	var b strings.Builder
	pendingSpace := false
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			pendingSpace = false
			b.WriteRune(r)
		case unicode.IsSpace(r):
			pendingSpace = true
		}
	}
	return b.String()
}

const htmlMediaType = "text/html"

// isHTMLResponse reports whether the interstitial heuristic may parse this
// body as HTML. An absent content type is treated as possible HTML: the
// caller bounds the body and visible-text sizes, and parsing a non-HTML body
// finds no heading. Explicit non-HTML media types are authoritative.
func isHTMLResponse(contentType string, body []byte) bool {
	contentType = strings.TrimSpace(contentType)
	if contentType == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	switch strings.ToLower(mediaType) {
	case htmlMediaType, "application/xhtml+xml":
		return true
	default:
		return false
	}
}

// label returns the prometheus label value for the block signal.
// Used by fetchDirectFirst to avoid switch-on-sig duplication.
func (s blockSig) label() string {
	switch s {
	case sigHard:
		return "hard"
	case sigSoft:
		return "soft"
	case sigTLS:
		return "tls"
	default:
		return "unknown"
	}
}

func hasAntiBotBodyMarker(hdrs http.Header, bodyLower []byte) bool {
	// Cloudflare: challenge body markers
	if hdrs.Get("server") == "cloudflare" && bytes.Contains(bodyLower, []byte("__cf_chl")) {
		return true
	}

	// PerimeterX: px-captcha, _pxappid. DataDome: datadome. Imperva:
	// _incapsula_resource. Akamai: akamai-bot-manager.
	for _, marker := range [][]byte{
		[]byte("just a moment"),
		[]byte("px-captcha"),
		[]byte("_pxappid"),
		[]byte("datadome"),
		[]byte("_incapsula_resource"),
		[]byte("akamai-bot-manager"),
	} {
		if bytes.Contains(bodyLower, marker) {
			return true
		}
	}
	return false
}

// classifyBlock inspects a response and returns the appropriate block signal.
// Called after a direct (no-proxy) fetch to decide whether to escalate to proxy.
//
// Body marker checks are performed on a lowercased copy to handle mixed-case
// anti-bot HTML (e.g. "DataDome", "_pxAppId", "Just A Moment").
func classifyBlock(status int, hdrs http.Header, body []byte, err error) blockSig {
	if err != nil {
		return sigTLS
	}

	switch status {
	case http.StatusUnauthorized, // 401
		http.StatusForbidden,          // 403
		http.StatusTooManyRequests,    // 429
		http.StatusServiceUnavailable: // 503
		return sigHard
	}

	// Cloudflare: explicit mitigation header
	if hdrs.Get("cf-mitigated") != "" {
		return sigHard
	}

	// Body checks: lowercase once, reuse for all marker comparisons.
	bodyLower := bytes.ToLower(body)
	if hasAntiBotBodyMarker(hdrs, bodyLower) {
		return sigHard
	}

	if isInterstitialHTML(body, hdrs.Get("content-type")) {
		return sigHard
	}

	// Soft block: 200 OK + tiny HTML body (real pages are typically larger)
	ct := hdrs.Get("content-type")
	if status == http.StatusOK &&
		len(body) < softBlockBodyThreshold &&
		strings.Contains(ct, "text/html") {
		return sigSoft
	}

	return sigNone
}
