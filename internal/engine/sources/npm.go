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
	// npmRegistryURL is the public npm registry search endpoint.
	npmRegistryURL = "https://registry.npmjs.org/-/v1/search"
	// npmSize is the per-request result cap. npm enforces a max of 250;
	// registryPerSource (5) keeps the merged payload balanced.
	npmSize = registryPerSource
)

// npmSearchResponse is the JSON envelope returned by GET /-/v1/search?text=.
type npmSearchResponse struct {
	Objects []npmSearchObject `json:"objects"`
	Total   int               `json:"total"`
}

type npmSearchObject struct {
	Package npmPackage `json:"package"`
	Score   npmScore   `json:"score"`
}

type npmPackage struct {
	Name        string          `json:"name"`
	Version     string          `json:"version"`
	Description string          `json:"description"`
	Keywords    []string        `json:"keywords"`
	Links       npmPackageLinks `json:"links"`
}

type npmPackageLinks struct {
	NPM        string `json:"npm"`
	Homepage   string `json:"homepage"`
	Repository string `json:"repository"`
}

type npmScore struct {
	Final  float64        `json:"final"`
	Detail npmScoreDetail `json:"detail"`
}

type npmScoreDetail struct {
	Popularity  float64 `json:"popularity"`
	Quality     float64 `json:"quality"`
	Maintenance float64 `json:"maintenance"`
}

// SearchNPM queries the npm registry search API for JavaScript/TypeScript
// packages matching the query. Returns results as engine.SearxngResult for
// merging into the source=code pipeline. No API key required (public endpoint).
func SearchNPM(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	u := fmt.Sprintf("%s?%s", npmRegistryURL, url.Values{
		"text": {query},
		"size": {strconv.Itoa(npmSize)},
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
		return nil, fmt.Errorf("npm search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("npm search: HTTP %d: %s", resp.StatusCode, body)
	}

	var data npmSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("npm search: decode: %w", err)
	}

	results := make([]engine.SearxngResult, 0, len(data.Objects))
	for i, obj := range data.Objects {
		pkg := obj.Package
		// Prefer the npm package page as the result URL; fall back to
		// homepage/repository if the npm link is absent (rare but possible).
		resultURL := pkg.Links.NPM
		if resultURL == "" {
			resultURL = pkg.Links.Homepage
		}
		if resultURL == "" {
			resultURL = pkg.Links.Repository
		}
		if resultURL == "" {
			continue
		}
		title := pkg.Name
		if pkg.Version != "" {
			title = fmt.Sprintf("%s v%s", pkg.Name, pkg.Version)
		}
		content := pkg.Description
		if content == "" {
			content = "npm package"
		}
		score := registryTopScore - float64(i)*registryScoreStep
		if score < registryMinScore {
			score = registryMinScore
		}
		meta := map[string]string{
			"source":     "npm",
			"popularity": strconv.FormatFloat(obj.Score.Detail.Popularity, 'f', 3, 64),
		}
		if pkg.Links.Repository != "" {
			meta["repository"] = pkg.Links.Repository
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
