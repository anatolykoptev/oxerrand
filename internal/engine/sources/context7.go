package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/anatolykoptev/oxerrand/internal/engine"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
)

const (
	context7BaseURL        = "https://context7.com/api"
	context7MaxCodeTextLen = 2000
	context7MaxInfoTextLen = 1500
	context7MaxResults     = 6
	langAll                = "all"
)

// --- Types ---

type c7SearchResponse struct {
	Results []C7Library `json:"results"`
}

// C7Library represents a library from Context7 search.
type C7Library struct {
	ID             string  `json:"id"`
	Title          string  `json:"title"`
	Description    string  `json:"description"`
	TotalSnippets  int     `json:"totalSnippets"`
	BenchmarkScore float64 `json:"benchmarkScore"`
	State          string  `json:"state"`
	Stars          int     `json:"stars"`
}

type c7ContextResponse struct {
	CodeSnippets []c7CodeSnippet `json:"codeSnippets"`
	InfoSnippets []c7InfoSnippet `json:"infoSnippets"`
}

type c7CodeSnippet struct {
	CodeTitle       string       `json:"codeTitle"`
	CodeDescription string       `json:"codeDescription"`
	CodeLanguage    string       `json:"codeLanguage"`
	CodeList        []c7CodeItem `json:"codeList"`
	PageTitle       string       `json:"pageTitle"`
}

type c7CodeItem struct {
	Language string `json:"language"`
	Code     string `json:"code"`
}

type c7InfoSnippet struct {
	Content    string `json:"content"`
	Breadcrumb string `json:"breadcrumb"`
}

// --- API calls ---

// resolveLibrary searches Context7 for a library by name.
func resolveLibrary(ctx context.Context, query, libraryName string) (*C7Library, error) {
	u := fmt.Sprintf("%s/v2/libs/search?%s", context7BaseURL, url.Values{
		"query":       {query},
		"libraryName": {libraryName},
	}.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	setC7Headers(req)

	resp, err := engine.HTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("context7 search status %d", resp.StatusCode)
	}

	var data c7SearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}

	// Return best finalized result
	for i := range data.Results {
		if data.Results[i].State == "finalized" && data.Results[i].TotalSnippets > 0 {
			return &data.Results[i], nil
		}
	}
	return nil, fmt.Errorf("no finalized library found for %q", libraryName)
}

// queryDocs fetches documentation from Context7 for a resolved library.
func queryDocs(ctx context.Context, query, libraryID string) (*c7ContextResponse, error) {
	u := fmt.Sprintf("%s/v2/context?%s", context7BaseURL, url.Values{
		"query":     {query},
		"libraryId": {libraryID},
		"type":      {"json"},
	}.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	setC7Headers(req)

	resp, err := engine.HTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("context7 docs status %d", resp.StatusCode)
	}

	var data c7ContextResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	return &data, nil
}

func setC7Headers(req *http.Request) {
	if engine.Cfg.Context7APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+engine.Cfg.Context7APIKey)
	}
	req.Header.Set("User-Agent", engine.UserAgentBot)
	req.Header.Set("X-Context7-Source", "go-search")
}

// --- Integration ---

// SearchContext7 resolves a library and fetches its docs, returning results
// as engine.SearxngResult slice for merging into the search pipeline.
func SearchContext7(ctx context.Context, query, libraryName string) ([]engine.SearxngResult, error) {
	lib, err := resolveLibrary(ctx, query, libraryName)
	if err != nil {
		return nil, fmt.Errorf("resolve: %w", err)
	}

	slog.Debug("context7: resolved library",
		slog.String("id", lib.ID),
		slog.String("title", lib.Title),
		slog.Int("snippets", lib.TotalSnippets),
	)

	docs, err := queryDocs(ctx, query, lib.ID)
	if err != nil {
		return nil, fmt.Errorf("query docs: %w", err)
	}

	var results []engine.SearxngResult

	// Convert code snippets to search results
	for _, cs := range docs.CodeSnippets {
		results = append(results, c7CodeResult(cs, lib, len(results)))
	}

	// Convert info snippets to search results
	for _, is := range docs.InfoSnippets {
		results = append(results, c7InfoResult(is, lib, len(results)))
	}

	// Cap total results to avoid overwhelming the pipeline
	if len(results) > context7MaxResults {
		results = results[:context7MaxResults]
	}

	return results, nil
}

// c7Score assigns a descending score (registryTopScore -> registryMinScore) by
// rank so Context7 docs rank alongside package-registry pages and above SERP
// results. Without this, Score defaults to 0 and Context7 results always land
// at the tail of the sort-by-score merge, getting cut by the limit cap — the
// user never sees the docs they asked for.
func c7Score(rank int) float64 {
	score := registryTopScore - float64(rank)*registryScoreStep
	if score < registryMinScore {
		score = registryMinScore
	}
	return score
}

func c7CodeResult(cs c7CodeSnippet, lib *C7Library, rank int) engine.SearxngResult {
	title := cs.CodeTitle
	if cs.PageTitle != "" {
		title = cs.PageTitle + " — " + cs.CodeTitle
	}

	var content strings.Builder
	if cs.CodeDescription != "" {
		content.WriteString(cs.CodeDescription)
		content.WriteString("\n\n")
	}
	for _, ci := range cs.CodeList {
		fmt.Fprintf(&content, "```%s\n%s\n```\n", ci.Language, ci.Code)
	}

	text := content.String()
	if len(text) > context7MaxCodeTextLen {
		text = text[:context7MaxCodeTextLen] + "..."
	}

	return engine.SearxngResult{
		Title:   "[Docs] " + lib.Title + " — " + title,
		URL:     "https://context7.com" + lib.ID,
		Content: text,
		Score:   c7Score(rank),
	}
}

func c7InfoResult(is c7InfoSnippet, lib *C7Library, rank int) engine.SearxngResult {
	title := lib.Title + " Documentation"
	if is.Breadcrumb != "" {
		title = is.Breadcrumb
	}

	text := is.Content
	if len(text) > context7MaxInfoTextLen {
		text = text[:context7MaxInfoTextLen] + "..."
	}

	return engine.SearxngResult{
		Title:   "[Docs] " + title,
		URL:     "https://context7.com" + lib.ID,
		Content: text,
		Score:   c7Score(rank),
	}
}
