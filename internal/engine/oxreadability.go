package engine

import (
	"context"
	"fmt"
	"strings"
)

// oxReadResult mirrors ox-browser's ReadOutput (crates/http/src/content.rs).
// Updated to the full field set so go-search can use metadata and extraction
// quality signals — not just title/content.

const (
	// oxFormatLLM is the token-optimized output format for /read — strips
	// decorative images/emphasis, moves links to a deduplicated footer,
	// prepends a metadata header.
	oxFormatLLM = "llm"
	// oxExtractionRejectedNote is the extraction_note value ox-browser sets
	// when its post-extraction sanity gate rejects the extracted subtree and
	// returns the whole document instead.
	oxExtractionRejectedNote = "extraction_rejected_low_text_ratio"
)

type oxReadResult struct {
	Title          string   `json:"title"`
	Content        string   `json:"content"`
	Author         string   `json:"author"`
	Excerpt        string   `json:"excerpt"`
	Length         int      `json:"length"`
	ElapsedMs      int      `json:"elapsed_ms"`
	PublishedAt    string   `json:"published_at"`
	ModifiedAt     string   `json:"modified_at"`
	Section        string   `json:"section"`
	SiteName       string   `json:"site_name"`
	Tags           []string `json:"tags"`
	Language       string   `json:"language"`
	ExtractionNote string   `json:"extraction_note"`
	Error          string   `json:"error,omitempty"`
}

// extractionRejected reports whether ox-browser's post-extraction sanity gate
// rejected the extracted subtree and returned the whole document instead.
// When true, the content is NOT a clean extraction — it's a fallback. Callers
// should not prefer it over a clean trafilatura extraction based on length.
func (r oxReadResult) extractionRejected() bool {
	return r.ExtractionNote == oxExtractionRejectedNote
}

// metaPrefix builds a compact metadata prefix for content that does not already
// include one (e.g. trafilatura output). format:"llm" content from ox-browser
// already has a > -prefixed metadata header, so this is only used when
// trafilatura content wins the merge and ox-browser metadata would otherwise
// be lost. The prefix is kept to a single line to minimize token overhead.
func (r oxReadResult) metaPrefix() string {
	var parts []string
	if r.PublishedAt != "" {
		parts = append(parts, "Published: "+r.PublishedAt)
	}
	if r.Author != "" {
		parts = append(parts, "Author: "+r.Author)
	}
	if r.Language != "" {
		parts = append(parts, "Lang: "+r.Language)
	}
	if len(parts) == 0 {
		return ""
	}
	return "[" + strings.Join(parts, " | ") + "]\n"
}

// oxReadability calls ox-browser /read endpoint (unified content extraction).
// Returns the full oxReadResult. Nil error + empty content = extraction failed.
//
// Uses format:"llm" — ox-browser's token-optimized output that strips
// decorative images/emphasis, moves links to a deduplicated footer, and
// prepends a > -prefixed metadata header (URL, title, author, published,
// language). This directly reduces token consumption when go-search feeds
// the content to an LLM for summarization.
//
// The call goes through oxExecute (per-domain breaker pair + pacer), keyed by
// the article URL's host — NOT a single shared constant. Finding F3: /read
// hosts are thousands over weeks; a single shared key means one consistently-
// failing article host trips the shared breaker and fast-fails /read for every
// other host (the over-correction from the first fix round). Per-host keying
// means a bad host affects only itself. The breaker pool and pacer registry
// are LRU-capped (oxBreakerPoolCap, see ox_circuit.go) so the map cannot grow
// forever — go-kit's breaker.Pool has no bounded variant (no Delete/eviction),
// so a boundedBreakerPool wrapper provides the cap. That is a go-kit gap
// worth naming.
//
// FINDING: ox-browser /read does not surface the target page's HTTP status
// numerically (only an Error string), so a target 429 on /read is not
// distinguishable from other extraction failures and falls in the transport
// (short-cooldown) bucket. Only an ox-browser-service-level 429/403 (its own HTTP
// response) classifies as rate-limit. Surfacing the target status in the /read
// JSON is a go-engine/ox-browser gap.
func oxReadability(ctx context.Context, pageURL string) (oxReadResult, error) {
	if cfg.OxBrowserURL == "" {
		return oxReadResult{}, nil
	}

	var result oxReadResult
	_, err := oxExecute(ctx, pageURL, func() (string, error) {
		r, e := fetchViaOxReadability(ctx, pageURL)
		result = r
		return r.Content, e
	})
	if err != nil {
		return oxReadResult{}, err
	}
	return result, nil
}

// fetchViaOxReadability is the raw ox-browser /read transport (no breaker/pacer).
// Transport, body limit and truncation policy are shared via oxPost (#234).
func fetchViaOxReadability(ctx context.Context, pageURL string) (oxReadResult, error) {
	// Per-call timeout bounds the WHOLE read pipeline on the ox-browser side
	// (fetch + extract + solver escalation + rate-limit wait), not just the
	// HTTP client. Derived from the context deadline so a cancelled go-search
	// context also bounds ox-browser's internal work.
	reqBody := map[string]any{
		"url":    pageURL,
		"format": oxFormatLLM,
	}
	if t := oxTimeoutParam(ctx); t > 0 {
		reqBody["timeout"] = t
	}

	var result oxReadResult
	if err := oxPost(ctx, "/read", pageURL, reqBody, &result); err != nil {
		return oxReadResult{}, err
	}
	if result.Error != "" {
		return oxReadResult{}, fmt.Errorf("ox-read: %s", result.Error)
	}
	return result, nil
}
