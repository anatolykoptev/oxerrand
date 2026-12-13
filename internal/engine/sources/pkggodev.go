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
	// pkgGoDevAPIBase is the public pkg.go.dev (pkgsite) API root.
	pkgGoDevAPIBase = "https://pkg.go.dev/v1beta"
	// pkgGoDevLimit is the per-request result cap. registryPerSource (5)
	// keeps the merged payload balanced across the 10 code sources.
	pkgGoDevLimit = registryPerSource
)

// pkgGoDevSearchResponse is the JSON envelope returned by GET /v1beta/search?q=.
type pkgGoDevSearchResponse struct {
	Items         []pkgGoDevItem `json:"items"`
	Total         int            `json:"total"`
	NextPageToken string         `json:"nextPageToken"`
}

type pkgGoDevItem struct {
	PackagePath string `json:"packagePath"`
	ModulePath  string `json:"modulePath"`
	Version     string `json:"version"`
	Synopsis    string `json:"synopsis"`
}

// SearchPkgGoDev queries the pkg.go.dev (pkgsite) API for Go packages/modules
// matching the query. Returns results as engine.SearxngResult for merging into
// the source=code pipeline. No API key required (public endpoint).
func SearchPkgGoDev(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	u := fmt.Sprintf("%s/search?%s", pkgGoDevAPIBase, url.Values{
		"q":     {query},
		"limit": {strconv.Itoa(pkgGoDevLimit)},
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
		return nil, fmt.Errorf("pkg.go.dev search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("pkg.go.dev search: HTTP %d: %s", resp.StatusCode, body)
	}

	var data pkgGoDevSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("pkg.go.dev search: decode: %w", err)
	}

	results := make([]engine.SearxngResult, 0, len(data.Items))
	for i, item := range data.Items {
		if item.PackagePath == "" {
			continue
		}
		// The pkg.go.dev package page URL is the canonical landing.
		resultURL := fmt.Sprintf("https://pkg.go.dev/%s", item.PackagePath)
		title := item.PackagePath
		if item.Version != "" {
			title = fmt.Sprintf("%s@%s", item.PackagePath, item.Version)
		}
		content := item.Synopsis
		if content == "" {
			content = "Go package"
		}
		score := registryTopScore - float64(i)*registryScoreStep
		if score < registryMinScore {
			score = registryMinScore
		}
		meta := map[string]string{
			"source":     "pkg_go_dev",
			"modulePath": item.ModulePath,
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
