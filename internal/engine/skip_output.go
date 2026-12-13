package engine

import (
	"fmt"
	"strings"
	"unicode"
)

const (
	maxKeySentences = 5
	maxAnswerLen    = 2000
)

// ExtractKeySentences finds sentences containing query terms, ranked by term overlap.
// Returns up to maxN sentences. Falls back to first sentences if no terms match.
func ExtractKeySentences(text, query string, maxN int) []string {
	if text == "" {
		return nil
	}

	sentences := splitSentences(text)
	if len(sentences) == 0 {
		return nil
	}

	queryTerms := extractTerms(query)
	if len(queryTerms) == 0 {
		return firstSentences(sentences, maxN)
	}

	results := rankSentences(sentences, queryTerms)

	out := make([]string, 0, maxN)
	for i := 0; i < len(results) && i < maxN; i++ {
		out = append(out, results[i].text)
	}

	if len(out) == 0 {
		return firstSentences(sentences, maxN)
	}
	return out
}

type termScoredSentence struct {
	text  string
	score int
}

// rankSentences returns sentences containing at least one query term, sorted
// by number of matched terms descending (stable insertion sort — small N).
func rankSentences(sentences, queryTerms []string) []termScoredSentence {
	var results []termScoredSentence
	for _, s := range sentences {
		lower := strings.ToLower(s)
		score := 0
		for _, term := range queryTerms {
			if strings.Contains(lower, term) {
				score++
			}
		}
		if score > 0 {
			results = append(results, termScoredSentence{s, score})
		}
	}
	for i := 1; i < len(results); i++ {
		for j := i; j > 0 && results[j].score > results[j-1].score; j-- {
			results[j], results[j-1] = results[j-1], results[j]
		}
	}
	return results
}

func firstSentences(sentences []string, maxN int) []string {
	if len(sentences) > maxN {
		return sentences[:maxN]
	}
	return sentences
}

// BuildSkipAnswer creates a structured SmartSearchOutput for skip-gate results.
func BuildSkipAnswer(query string, results []SearxngResult, contents map[string]string) SmartSearchOutput {
	var answerParts []string
	var sources []SourceItem

	for i, r := range results {
		sources = append(sources, SourceItem{
			Index: i + 1,
			Title: r.Title,
			URL:   r.URL,
		})

		content := contents[r.URL]
		if content == "" {
			content = sanitizeSnippetText(r.Content)
		}
		if content == "" {
			continue
		}

		keySentences := ExtractKeySentences(content, query, 3)
		if len(keySentences) > 0 {
			answerParts = append(answerParts, fmt.Sprintf("**[%d] %s**\n%s", i+1, r.Title, strings.Join(keySentences, " ")))
		}
	}

	answer := strings.Join(answerParts, "\n\n")
	if len(answer) > maxAnswerLen {
		answer = answer[:maxAnswerLen] + "..."
	}

	return SmartSearchOutput{
		Query:   query,
		Answer:  answer,
		Sources: sources,
	}
}

func splitSentences(text string) []string {
	var sentences []string
	var current strings.Builder

	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		current.WriteRune(r)
		if r == '.' || r == '!' || r == '?' {
			// A boundary needs whitespace (or end of text) after the mark —
			// otherwise the "." is inside a token ("dev.to", "00.000Z",
			// "v1.34") and splitting there leaks fragments into facts.
			// Closing quotes/brackets belong to the sentence being ended
			// ("…Done." Next") — scan past them before checking.
			j := i + 1
			for j < len(runes) && isSentenceCloser(runes[j]) {
				j++
			}
			if j < len(runes) && !unicode.IsSpace(runes[j]) {
				continue
			}
			for k := i + 1; k < j; k++ {
				current.WriteRune(runes[k])
			}
			i = j - 1
			s := strings.TrimSpace(current.String())
			if len(s) > 10 {
				sentences = append(sentences, s)
			}
			current.Reset()
		}
	}
	if s := strings.TrimSpace(current.String()); len(s) > 10 {
		sentences = append(sentences, s)
	}
	return sentences
}

// isSentenceCloser reports whether r is closing punctuation that belongs
// to the sentence it terminates: quotes, brackets, dashes' counterparts.
func isSentenceCloser(r rune) bool {
	switch r {
	case '"', '\'', ')', ']', '}', '»', '”', '’':
		return true
	}
	return false
}

func extractTerms(query string) []string {
	words := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	})
	var terms []string
	for _, w := range words {
		if len(w) >= 3 {
			terms = append(terms, w)
		}
	}
	return terms
}
