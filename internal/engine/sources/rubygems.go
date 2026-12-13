package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

const (
	// rubygemsSearchURL is the public RubyGems.org search endpoint.
	rubygemsSearchURL = "https://rubygems.org/api/v1/search.json"
	// rubygemsLimit is the per-request result cap. RubyGems returns 30 per
	// page by default; registryPerSource (5) keeps the merged payload balanced.
	rubygemsLimit = registryPerSource
)

// rubygemItem is a single gem in the RubyGems search response (array, no envelope).
type rubygemItem struct {
	Name          string `json:"name"`
	Version       string `json:"version"`
	Description   string `json:"description"`
	ProjectURI    string `json:"project_uri"`
	SourceCodeURI string `json:"source_code_uri"`
	HomepageURI   string `json:"homepage_uri"`
	Downloads     int    `json:"downloads"`
}

// SearchRubyGems queries the RubyGems.org API for Ruby gems matching the query.
// Returns results as engine.SearxngResult for merging into the source=code
// pipeline. No API key required (public endpoint).
func SearchRubyGems(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	u := fmt.Sprintf("%s?%s", rubygemsSearchURL, url.Values{
		"query": {query},
	}.Encode())

	pageCtx, cancel := context.WithTimeout(ctx, engine.Cfg.FetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(pageCtx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", engine.UserAgentBot)
	req.Header.Set("Accept", "application/json")

	resp, err := engine.HTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("rubygems search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("rubygems search: HTTP %d: %s", resp.StatusCode, body)
	}

	var items []rubygemItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, fmt.Errorf("rubygems search: decode: %w", err)
	}

	// RubyGems returns up to 30 per page; trim to rubygemsLimit.
	if len(items) > rubygemsLimit {
		items = items[:rubygemsLimit]
	}

	results := make([]engine.SearxngResult, 0, len(items))
	for i, item := range items {
		// Prefer the RubyGems project page as the result URL.
		resultURL := item.ProjectURI
		if resultURL == "" {
			resultURL = item.HomepageURI
		}
		if resultURL == "" {
			resultURL = item.SourceCodeURI
		}
		if resultURL == "" {
			continue
		}
		title := item.Name
		if item.Version != "" {
			title = fmt.Sprintf("%s v%s", item.Name, item.Version)
		}
		content := item.Description
		if content == "" {
			content = "Ruby gem"
		}
		score := registryTopScore - float64(i)*registryScoreStep
		if score < registryMinScore {
			score = registryMinScore
		}
		meta := map[string]string{
			"source":    "rubygems",
			"downloads": strconv.Itoa(item.Downloads),
		}
		if item.SourceCodeURI != "" {
			meta["repository"] = item.SourceCodeURI
		}
		results = append(results, engine.SearxngResult{
			Title:    title,
			URL:      resultURL,
			Content:  content,
			Score:    score,
			Metadata: meta,
		})
	}
	return results, nil
}
