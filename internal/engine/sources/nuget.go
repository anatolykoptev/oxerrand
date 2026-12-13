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
	// nugetSearchURL is the public NuGet search endpoint (nuget.org V3 API).
	nugetSearchURL = "https://api-v2v3search-0.nuget.org/query"
	// nugetTake is the per-request result cap. registryPerSource (5) keeps
	// the merged payload balanced across the 10 code sources.
	nugetTake = registryPerSource
)

// nugetSearchResponse is the JSON envelope returned by GET /query?q=.
type nugetSearchResponse struct {
	TotalHits int            `json:"totalHits"`
	Data      []nugetPackage `json:"data"`
}

type nugetPackage struct {
	ID             string   `json:"id"`
	Version        string   `json:"version"`
	Description    string   `json:"description"`
	Title          string   `json:"title"`
	ProjectURL     string   `json:"projectUrl"`
	TotalDownloads int      `json:"totalDownloads"`
	Authors        []string `json:"authors"`
	Tags           []string `json:"tags"`
}

// SearchNuGet queries the NuGet (nuget.org) search API for .NET packages
// matching the query. Returns results as engine.SearxngResult for merging into
// the source=code pipeline. No API key required (public endpoint).
func SearchNuGet(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	u := fmt.Sprintf("%s?%s", nugetSearchURL, url.Values{
		"q":    {query},
		"take": {strconv.Itoa(nugetTake)},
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
		return nil, fmt.Errorf("nuget search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("nuget search: HTTP %d: %s", resp.StatusCode, body)
	}

	var data nugetSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("nuget search: decode: %w", err)
	}

	results := make([]engine.SearxngResult, 0, len(data.Data))
	for i, pkg := range data.Data {
		// Prefer the nuget.org package page; fall back to projectUrl.
		resultURL := fmt.Sprintf("https://www.nuget.org/packages/%s", pkg.ID)
		if pkg.ProjectURL != "" {
			// Keep nuget.org as canonical but record project URL in metadata.
		}
		title := pkg.Title
		if title == "" {
			title = pkg.ID
		}
		if pkg.Version != "" {
			title = fmt.Sprintf("%s v%s", title, pkg.Version)
		}
		content := pkg.Description
		if content == "" {
			content = ".NET / NuGet package"
		}
		score := registryTopScore - float64(i)*registryScoreStep
		if score < registryMinScore {
			score = registryMinScore
		}
		meta := map[string]string{
			"source":    "nuget",
			"downloads": strconv.Itoa(pkg.TotalDownloads),
		}
		if pkg.ProjectURL != "" {
			meta["projectUrl"] = pkg.ProjectURL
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
