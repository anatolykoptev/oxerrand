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
	// packagistSearchURL is the public Packagist (PHP/Composer) search endpoint.
	packagistSearchURL = "https://packagist.org/search.json"
	// packagistPerPage is the per-request result cap. registryPerSource (5)
	// keeps the merged payload balanced across the 10 code sources.
	packagistPerPage = registryPerSource
)

// packagistSearchResponse is the JSON envelope returned by GET /search.json?q=.
type packagistSearchResponse struct {
	Results []packagistResult `json:"results"`
	Total   int               `json:"total"`
}

type packagistResult struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	URL         string `json:"url"`
	Repository  string `json:"repository"`
	Downloads   int    `json:"downloads"`
	Favers      int    `json:"favers"`
}

// SearchPackagist queries the Packagist registry API for PHP/Composer packages
// matching the query. Returns results as engine.SearxngResult for merging into
// the source=code pipeline. No API key required (public endpoint).
func SearchPackagist(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	u := fmt.Sprintf("%s?%s", packagistSearchURL, url.Values{
		"q":        {query},
		"per_page": {strconv.Itoa(packagistPerPage)},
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
		return nil, fmt.Errorf("packagist search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("packagist search: HTTP %d: %s", resp.StatusCode, body)
	}

	var data packagistSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("packagist search: decode: %w", err)
	}

	results := make([]engine.SearxngResult, 0, len(data.Results))
	for i, item := range data.Results {
		if item.URL == "" {
			continue
		}
		content := item.Description
		if content == "" {
			content = "PHP / Composer package"
		}
		score := registryTopScore - float64(i)*registryScoreStep
		if score < registryMinScore {
			score = registryMinScore
		}
		meta := map[string]string{
			"source":    "packagist",
			"downloads": strconv.Itoa(item.Downloads),
			"favers":    strconv.Itoa(item.Favers),
		}
		if item.Repository != "" {
			meta["repository"] = item.Repository
		}
		results = append(results, engine.SearxngResult{
			Title:    item.Name,
			URL:      item.URL,
			Content:  content,
			Score:    score,
			Metadata: meta,
		})
	}
	return results, nil
}
