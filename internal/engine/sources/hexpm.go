package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

const (
	// hexpmSearchURL is the public Hex.pm package search endpoint.
	hexpmSearchURL = "https://hex.pm/api/packages"
	// hexpmLimit is the per-request result cap, sent as per_page so Hex.pm
	// returns (and we decode) only that many packages instead of its default
	// page of 100; registryPerSource keeps the merged payload balanced.
	hexpmLimit = registryPerSource
	// hexpmMaxBodyBytes caps the error body read on non-200 responses.
	hexpmMaxBodyBytes = 512
	// hexpmSearchParam is the query param that carries the search term.
	hexpmSearchParam = "search"
	// hexpmSortParam is the sort query param; recent_downloads is a documented sort value.
	hexpmSortParam = "sort"
	// hexpmPerPageParam is the page-size query param (verified live: per_page=5 returns 5).
	hexpmPerPageParam = "per_page"
	// hexpmMaxResponseBytes caps the success body we decode.
	hexpmMaxResponseBytes = 1 << 20
	// metaKeyDownloads is the metadata key for total downloads.
	metaKeyDownloads = "downloads"
)

// hexpmMeta is the nested metadata object in a Hex.pm package item.
type hexpmMeta struct {
	Description string            `json:"description"`
	Licenses    []string          `json:"licenses"`
	Links       map[string]string `json:"links"`
}

// hexpmDownloads is the downloads block of a Hex.pm package item.
type hexpmDownloads struct {
	All    int `json:"all"`
	Recent int `json:"recent"`
}

// hexpmItem is a single package in the Hex.pm search response (array, no envelope).
type hexpmItem struct {
	Name                string         `json:"name"`
	LatestStableVersion string         `json:"latest_stable_version"`
	LatestVersion       string         `json:"latest_version"`
	HTMLURL             string         `json:"html_url"`
	DocsHTMLURL         string         `json:"docs_html_url"`
	Meta                hexpmMeta      `json:"meta"`
	Downloads           hexpmDownloads `json:"downloads"`
}

// hexpmRepositoryKeys are meta.links keys treated as "repository" (matched
// case-insensitively). Priority order: the first match wins.
var hexpmRepositoryKeys = []string{"github", "source", "repository", "gitlab"} //nolint:goconst // meta.links key vocabulary, unrelated to the result-metadata key metaKeySource

// SearchHexPM queries the Hex.pm API for Erlang/Elixir packages matching the
// query. Returns results as engine.SearxngResult for merging into the
// source=code pipeline. No API key required (public endpoint).
func SearchHexPM(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	u := fmt.Sprintf("%s?%s", hexpmSearchURL, url.Values{
		hexpmSearchParam:  {query},
		hexpmSortParam:    {"recent_downloads"},
		hexpmPerPageParam: {strconv.Itoa(hexpmLimit)},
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
		return nil, fmt.Errorf("hexpm search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, hexpmMaxBodyBytes))
		return nil, fmt.Errorf("hexpm search: HTTP %d: %s", resp.StatusCode, body)
	}

	var items []hexpmItem
	if err := json.NewDecoder(io.LimitReader(resp.Body, hexpmMaxResponseBytes)).Decode(&items); err != nil {
		return nil, fmt.Errorf("hexpm search: decode: %w", err)
	}

	// per_page already bounds the page; the trim guards a server that ignores it.
	if len(items) > hexpmLimit {
		items = items[:hexpmLimit]
	}

	results := make([]engine.SearxngResult, 0, len(items))
	for i, item := range items {
		version := item.LatestStableVersion
		if version == "" {
			version = item.LatestVersion
		}
		resultURL := item.HTMLURL
		if resultURL == "" {
			resultURL = "https://hex.pm/packages/" + url.PathEscape(item.Name)
		}
		title := item.Name
		if version != "" {
			title = item.Name + " v" + version
		}
		content := item.Meta.Description
		if content == "" {
			content = "Erlang/Elixir package"
		}
		score := registryTopScore - float64(i)*registryScoreStep
		if score < registryMinScore {
			score = registryMinScore
		}
		meta := map[string]string{
			metaKeySource:    "hexpm",
			metaKeyDownloads: strconv.Itoa(item.Downloads.All),
		}
		if repository := hexpmRepositoryURL(item.Meta.Links); repository != "" {
			meta["repository"] = repository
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

// hexpmRepositoryURL returns the value of the first meta.links key that looks
// like a GitHub/Source/Repository/GitLab link (matched case-insensitively).
func hexpmRepositoryURL(links map[string]string) string {
	for _, key := range hexpmRepositoryKeys {
		for linkKey, linkURL := range links {
			if strings.ToLower(linkKey) == key {
				return linkURL
			}
		}
	}
	return ""
}
