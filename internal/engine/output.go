package engine

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/anatolykoptev/go-engine/search"
)

// cssRe matches inline CSS blocks that scrapers sometimes leave in titles/snippets.
var cssRe = regexp.MustCompile(`\.css-[a-zA-Z0-9]+\{[^}]*\}`)

// cleanSnippet removes CSS garbage, excessive whitespace, and HTML artifacts from scraper output.
func cleanSnippet(s string) string {
	s = cssRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\u00a0", " ") // non-breaking space
	s = strings.Join(strings.Fields(s), " ") // collapse whitespace
	return strings.TrimSpace(s)
}

// CleanSnippet is the exported form of cleanSnippet, for callers outside this
// package (e.g. raw_web_search) that want the same whitespace/CSS-garbage
// normalization already applied elsewhere in this file — reused, not
// re-implemented.
func CleanSnippet(s string) string {
	return cleanSnippet(s)
}

// buildRawOutput constructs output for raw mode — clean content without LLM.
// When no page contents are fetched (fast mode), uses ResultsToMarkdown for cleaner output.
func buildRawOutput(query string, results []SearxngResult, contents map[string]string, limit int) SmartSearchOutput {
	if len(contents) == 0 {
		return buildRawOutputFast(query, results)
	}
	return buildRawOutputFull(query, results, contents, limit)
}

func buildRawOutputFast(query string, results []SearxngResult) SmartSearchOutput {
	var srcs []SourceItem
	for i, r := range results {
		srcs = append(srcs, SourceItem{
			Index:   i + 1,
			Title:   cleanSnippet(cleanAspectText(r.Title)),
			URL:     r.URL,
			Snippet: cleanSnippet(sanitizeSnippetText(r.Content)),
		})
	}
	// Clean results for markdown output too.
	cleaned := make([]SearxngResult, len(results))
	for i, r := range results {
		cleaned[i] = r
		cleaned[i].Title = cleanSnippet(cleanAspectText(r.Title))
		cleaned[i].Content = cleanSnippet(sanitizeSnippetText(r.Content))
	}
	return SmartSearchOutput{
		Query:   query,
		Answer:  search.ResultsToMarkdown(cleaned),
		Sources: srcs,
	}
}

func buildRawOutputFull(query string, results []SearxngResult, contents map[string]string, limit int) SmartSearchOutput {
	var parts []string
	var srcs []SourceItem

	for i, r := range results {
		title := cleanSnippet(r.Title)
		content := contents[r.URL]
		if content == "" {
			content = sanitizeSnippetText(r.Content)
		}
		content = cleanSnippet(content)
		if len(content) > limit {
			content = content[:limit] + "..."
		}

		srcs = append(srcs, SourceItem{
			Index:   i + 1,
			Title:   title,
			URL:     r.URL,
			Snippet: content,
		})
		parts = append(parts, fmt.Sprintf("### [%d] %s\nSource: %s\n\n%s", i+1, title, r.URL, content))
	}

	answer := fmt.Sprintf("Found %d results for: %s\n\n", len(results), query)
	for _, p := range parts {
		answer += p + "\n\n---\n\n"
	}

	return SmartSearchOutput{
		Query:   query,
		Answer:  answer,
		Sources: srcs,
	}
}
