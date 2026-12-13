package engine

import "strings"

// conversationalPrefixes are leading phrases stripped from queries before search.
var conversationalPrefixes = []string{
	"how to ",
	"what is ",
	"what are ",
	"how do i ",
	"how does ",
	"can you ",
	"could you ",
	"please ",
	"tell me about ",
	"explain ",
	"show me ",
}

// fillerStopwords are standalone words removed from queries.
// Only exact word matches are removed (surrounded by spaces or at boundaries).
var fillerStopwords = []string{
	"best",
	"please",
	"the",
	"a",
	"an",
}

// techNormMap maps common abbreviations/aliases to canonical tech names.
// Keys must be lowercase; values are the replacements.
// Space-padded entries match mid-sentence, non-padded match at boundaries.
var techNormMap = []struct{ from, to string }{
	{"go language", "golang"},
	{"go lang", "golang"},
	{" js ", " javascript "},
	{" ts ", " typescript "},
	{" py ", " python "},
	{" k8s ", " kubernetes "},
	{" tf ", " terraform "},
}

// RewriteQueryDeterministic rewrites a search query using rule-based transformations:
//  1. Strip conversational prefix (e.g. "how to ", "what is ")
//  2. Normalize technology name aliases (e.g. "go language" → "golang")
//  3. Remove filler stopwords (e.g. "best", "the", "a", "an", "please")
//
// Returns original trimmed query unchanged if short (<8 words) and no rule fires.
// Returns original trimmed query if all words get stripped.
// Empty input returns empty string.
func RewriteQueryDeterministic(query string) string {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return ""
	}

	lower := strings.ToLower(trimmed)
	result := lower

	// Step 1: strip conversational prefix (apply first match only)
	for _, prefix := range conversationalPrefixes {
		if strings.HasPrefix(result, prefix) {
			result = result[len(prefix):]
			result = strings.TrimSpace(result)
			break
		}
	}

	// Step 2: normalize tech name aliases
	for _, norm := range techNormMap {
		result = strings.ReplaceAll(result, norm.from, norm.to)
	}

	// Step 3: remove filler stopwords (whole-word match only)
	words := strings.Fields(result)
	filtered := words[:0]
	for _, w := range words {
		if !isFillerStopword(w) {
			filtered = append(filtered, w)
		}
	}

	// If all words stripped, return original trimmed (lowercased)
	if len(filtered) == 0 {
		return trimmed
	}

	rewritten := strings.Join(filtered, " ")

	// Passthrough: if no changes occurred, return as-is
	if rewritten == lower {
		return trimmed
	}

	return rewritten
}

func isFillerStopword(w string) bool {
	for _, sw := range fillerStopwords {
		if w == sw {
			return true
		}
	}
	return false
}
