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
	// cratesIOBaseURL is the public crates.io registry API root.
	cratesIOBaseURL = "https://crates.io/api/v1"
	// cratesIOPerPage is the per-request result cap. crates.io enforces a
	// max of 100; registryPerSource (5) keeps the merged source=code payload
	// balanced across the 10 code sources.
	cratesIOPerPage = registryPerSource
)

// cratesIOResponse is the JSON envelope returned by GET /api/v1/crates?q=.
type cratesIOResponse struct {
	Crates []cratesIOItem `json:"crates"`
	Meta   struct {
		Total int `json:"total"`
	} `json:"meta"`
}

type cratesIOItem struct {
	Name            string `json:"name"`
	Description     string `json:"description"`
	MaxVersion      string `json:"max_version"`
	Downloads       int    `json:"downloads"`
	RecentDownloads int    `json:"recent_downloads"`
	Repository      string `json:"repository"`
	Homepage        string `json:"homepage"`
	Documentation   string `json:"documentation"`
}

// SearchCratesIO queries the crates.io registry API for Rust crates matching
// the query. Returns results as engine.SearxngResult for merging into the
// source=code pipeline. No API key required (public endpoint; UA mandatory).
func SearchCratesIO(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	u := fmt.Sprintf("%s/crates?%s", cratesIOBaseURL, url.Values{
		"q":        {query},
		"per_page": {strconv.Itoa(cratesIOPerPage)},
	}.Encode())

	pageCtx, cancel := context.WithTimeout(ctx, engine.Cfg.FetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(pageCtx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	// crates.io requires a User-Agent header; requests without it are rejected.
	req.Header.Set("User-Agent", engine.UserAgentBot)
	req.Header.Set("Accept", "application/json")

	resp, err := engine.HTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("crates.io search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("crates.io search: HTTP %d: %s", resp.StatusCode, body)
	}

	var data cratesIOResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("crates.io search: decode: %w", err)
	}

	results := make([]engine.SearxngResult, 0, len(data.Crates))
	for i, item := range data.Crates {
		// The crates.io package page is the canonical landing; prefer it as
		// the result URL so users land on the registry, not the repo.
		resultURL := fmt.Sprintf("https://crates.io/crates/%s", item.Name)
		title := item.Name
		if item.MaxVersion != "" {
			title = fmt.Sprintf("%s v%s", item.Name, item.MaxVersion)
		}
		content := item.Description
		if content == "" {
			content = "Rust crate"
		}
		score := registryTopScore - float64(i)*registryScoreStep
		if score < registryMinScore {
			score = registryMinScore
		}
		meta := map[string]string{
			"source":    "crates_io",
			"downloads": strconv.Itoa(item.Downloads),
		}
		if item.Repository != "" {
			meta["repository"] = item.Repository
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
