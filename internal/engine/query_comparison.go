package engine

import (
	"regexp"
	"strings"
	"unicode"
)

// Comparison queries ("what is the difference between X and Y",
// "разница между X и Y") reach the direct web scrapers verbatim, and a web
// engine can read the "difference between" template as a dictionary lookup:
// prod Bing answered "what is the difference between git rebase and git merge"
// with merriam-webster / cambridge / vocabulary "difference" pages and not one
// page about git. ComparisonSearchForms replaces the template with the
// entity-only "X vs Y" phrasing.
//
// The rewrite costs at most one extra call per engine versus searching the
// query verbatim: the direct legs share process-wide limiters (Bing: 1 rps,
// burst 2), so every added form queues behind concurrent research requests.
// A query already written as "X vs Y" is never rewritten (it is searched
// verbatim): swapping its sides turns "Kramer vs Kramer" or "Rust vs Go
// interview questions" into an unrelated query.

// maxComparisonSideWords bounds one compared side. Real entities are short
// ("python list", "virtual machine"); a longer capture means the regex swallowed
// a sentence tail ("git merge when working in a team"), and the resulting "X vs
// Y" would be nonsense, so the query is left untouched.
const maxComparisonSideWords = 4

// comparisonPatterns are tried in order; each captures the two sides as groups
// 1 and 2. Every pattern anchors on template words ("difference between",
// "compare", "разница между"); none matches a bare "X vs Y".
var comparisonPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^\s*(?:(?:what\s+(?:is|are)|what['’]?s|explain|tell\s+me|show\s+me|describe)\s+)?(?:the\s+)?(?:(?:main|key|major|real|actual|biggest|fundamental)\s+)?(?:differences?|distinctions?)\s+between\s+(.+?)\s+(?:and|&|vs\.?|versus)\s+(.+?)[\s?.!]*$`),
	regexp.MustCompile(`(?i)^\s*how\s+(?:does|do|is|are)\s+(.+?)\s+(?:differ|different)\s+(?:from|to|than)\s+(.+?)[\s?.!]*$`),
	regexp.MustCompile(`(?i)^\s*(?:compare|comparison\s+(?:of|between))\s+(.+?)\s+(?:and|&|with|to|vs\.?|versus)\s+(.+?)[\s?.!]*$`),
	regexp.MustCompile(`(?i)^\s*(?:(?:в\s+чем|в\s+чём|какая|какие)\s+)?(?:(?:основн\p{L}+|главн\p{L}+)\s+)?(?:разниц\p{L}*|отличи\p{L}*|различи\p{L}*)\s+(?:между|меж)\s+(.+?)\s+(?:и|&|vs\.?)\s+(.+?)[\s?.!]*$`),
	regexp.MustCompile(`(?i)^\s*(?:(?:в\s+чем|в\s+чём|чем)\s+)?(?:отлича\p{L}+|отличи\p{L}*|различа\p{L}+|разниц\p{L}*)\s+(.+?)\s+от\s+(.+?)[\s?.!]*$`),
	regexp.MustCompile(`(?i)^\s*(?:сравни\p{L}*|сравнение|сопоставь\p{L}*)\s+(.+?)\s+(?:и|с|vs\.?)\s+(.+?)[\s?.!]*$`),
}

// leadingArticleRe drops "a/an/the" in front of a compared side so
// "a process and a thread" searches as "process vs thread".
var leadingArticleRe = regexp.MustCompile(`(?i)^(?:a|an|the)\s+`)

// ComparisonSearchForms returns the web-search phrasings for a comparison
// query, or nil when query is not one (callers then search it verbatim).
//
//   - "difference between X and Y" (and compare / how does X differ): ["X vs Y"];
//     the template original is not searched.
//   - the same in Russian ("разница между X и Y", "чем отличается X от Y",
//     "сравни X и Y"): [original, "X vs Y"], so Russian-language sources still
//     reach the pool.
//   - a bare "X vs Y": nil.
func ComparisonSearchForms(query string) []string {
	query = strings.TrimSpace(query)
	for _, re := range comparisonPatterns {
		m := re.FindStringSubmatch(query)
		if m == nil {
			continue
		}
		x, y := cleanComparisonSide(m[1]), cleanComparisonSide(m[2])
		if !validComparisonSides(x, y) {
			return nil
		}
		fwd := x + " vs " + y
		if hasCyrillic(query) {
			return []string{query, fwd}
		}
		return []string{fwd}
	}
	return nil
}

func cleanComparisonSide(s string) string {
	s = strings.TrimSpace(strings.Trim(s, `"'«»“”`))
	return strings.TrimSpace(leadingArticleRe.ReplaceAllString(s, ""))
}

func validComparisonSides(x, y string) bool {
	for _, s := range []string{x, y} {
		if n := len(strings.Fields(s)); n == 0 || n > maxComparisonSideWords {
			return false
		}
	}
	return !strings.EqualFold(x, y)
}

func hasCyrillic(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cyrillic, r) {
			return true
		}
	}
	return false
}
