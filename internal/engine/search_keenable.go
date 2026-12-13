package engine

// Keenable direct engine: POST to the keyless public search endpoint and map
// its JSON. Wired in Collect alongside Yahoo (see direct_extra.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-engine/websearch"
)

const (
	keenableEndpoint = "https://api.keenable.ai/v1/search/public"
	keenableMode     = "pro"
	engineKeenable   = "keenable"
	// keenableAppTitle names this client. The public (token-less) endpoint
	// answers 400 missing_app_title without it.
	keenableAppTitle = "go-search"
	// keenableSnippetMaxRunes bounds Content. Keenable's "snippet" is extracted
	// page text (observed up to ~20 KB per hit), not a search-result teaser, so
	// uncapped it would balloon raw_web_search output.
	keenableSnippetMaxRunes = 1000
	// keenableMaxBodyBytes bounds the JSON we decode. A full response is ~70 KB
	// (10 hits, snippets up to ~20 KB each); 1 MiB leaves headroom.
	keenableMaxBodyBytes = 1 << 20
)

// keenableResponse is the subset of the public search response we read.
type keenableResponse struct {
	Results []struct {
		Title       string `json:"title"`
		URL         string `json:"url"`
		Description string `json:"description"`
		Snippet     string `json:"snippet"`
	} `json:"results"`
}

// searchKeenableDirect queries Keenable through d. A non-2xx status, a body
// that is not the expected JSON object, or a missing "results" array is an
// error; a well-formed response with no usable hits is a legitimate empty.
func searchKeenableDirect(ctx context.Context, d search.BrowserDoer, query string) ([]SearxngResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]string{"query": query, "mode": keenableMode})
	if err != nil {
		return nil, fmt.Errorf("keenable encode: %w", err)
	}
	headers := websearch.ChromeHeadersFor(d)
	headers["accept"] = "application/json"
	headers["content-type"] = "application/json"
	headers["x-keenable-title"] = keenableAppTitle

	data, _, status, err := d.Do(http.MethodPost, keenableEndpoint, headers, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("keenable request: %w", err)
	}
	if status == http.StatusTooManyRequests {
		return nil, tooManyRequests(engineKeenable)
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("keenable status %d", status)
	}
	if len(data) > keenableMaxBodyBytes {
		return nil, fmt.Errorf("keenable body %d bytes exceeds %d", len(data), keenableMaxBodyBytes)
	}
	return parseKeenableJSON(data)
}

// parseKeenableJSON maps the response to results. Hits without a title or an
// http(s) URL are skipped. Content is "description" when present, otherwise
// "snippet", whitespace-collapsed and capped at keenableSnippetMaxRunes.
func parseKeenableJSON(data []byte) ([]SearxngResult, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("keenable parse: %w", err)
	}
	if _, ok := raw["results"]; !ok {
		return nil, errors.New("keenable parse: no results field")
	}
	var resp keenableResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("keenable parse: %w", err)
	}
	out := make([]SearxngResult, 0, len(resp.Results))
	for _, r := range resp.Results {
		title := collapseSpace(r.Title)
		if title == "" || !isHTTPURL(r.URL) {
			continue
		}
		content := collapseSpace(r.Description)
		if content == "" {
			content = collapseSpace(r.Snippet)
		}
		out = append(out, SearxngResult{
			Title:    title,
			URL:      r.URL,
			Content:  truncateRunes(content, keenableSnippetMaxRunes),
			Score:    directScore,
			Metadata: map[string]string{"engine": engineKeenable},
		})
	}
	return out, nil
}

// truncateRunes cuts s to at most n runes.
func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
