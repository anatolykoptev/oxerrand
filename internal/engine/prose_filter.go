package engine

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Prose filter for extractive answer candidates. Once whole page bodies are
// read, page chrome that fetch_clean leaves glued into one "sentence" (no
// terminal punctuation between nav items, bylines, share widgets) enters the
// pool and can win on word overlap. Rules below come from junk observed in
// live eval answers, e.g.
//
//	"DMARC: What each does & how they work together Written by: Lizzie
//	 Danielson Published: 10/12/2026 Summarize with AISummarize ChatGPTClaude…
//	 Opens in new tab, Claude logo, Opens in new tab …"
//	"Resource Center Events & webinarsBlogVideosGlossaryResourcesArchitecture…"
//	"What is go mod tidy and why you would use it?"   (a heading, not an answer)
//	"Узнайте, как устроены слои … применяйте методы … Файловая система …"
//
// They are length and character-class heuristics, not a blocklist: a phrase
// list only for the handful of widget strings that carry no other signal.

const (
	// minProseWords: "VACUUM reclaims dead tuples." (4) is a real definition;
	// anything shorter is a label.
	minProseWords = 4
	// titleCaseShare: above this share of capitalised words (first word
	// excluded) a run of >=titleCaseMinWords words is a Title Case heading or
	// nav row, not prose. Acronym-heavy prose ("SPF, DKIM, and DMARC work
	// together…") stays well under it.
	titleCaseShare    = 0.5
	titleCaseMinWords = 5
	// gluedWordLen / gluedHumps: a single token of >= gluedWordLen runes with
	// >= gluedHumps lower->Upper transitions is concatenated link text
	// ("ChatGPTClaudePerplexityGoogle"). CamelCase identifiers have one or two
	// humps in far shorter tokens ("PostgreSQL", "JavaScript", "kubeProxy").
	gluedWordLen = 14
	gluedHumps   = 3
	// bulletRunMin: this many inline " - Item" bullets in one sentence is a
	// flattened marketing list.
	bulletRunMin = 2
	// contentWordLen: see isLowercaseInitialWord.
	contentWordLen = 5
	// lowerWordMinLen / minLowercaseWords: a capital-heavy row passes only
	// with this many lowercase-initial words of lowerWordMinLen+ letters.
	// Genuine prose scatters several lowercase words — verbs, auxiliaries,
	// function words — even between product names ("Amazon Web Services
	// Lambda integrates with Amazon API Gateway…" -> "integrates", "with",
	// "and"); a mixed-case navigation row capitalises nearly every label
	// ("Email Authentication Best practices for Modern Security Teams
	// Today" -> "practices", "for"), so one or two hits are not evidence
	// of prose.
	lowerWordMinLen   = 2
	minLowercaseWords = 3
	// cjkRunesPerWord: rough word length for scripts written without spaces.
	cjkRunesPerWord = 2
)

var (
	// bylineRe: "Written by:", "Published: 10/12/2026", "Updated on:", "9 min read".
	bylineRe       = regexp.MustCompile(`(?i)\b(?:written|reviewed|edited|posted|published|updated|last updated)(?:\s+(?:by|on))?\s*:|\d+\s*min(?:ute)?s?\s+read\b`)
	ellipsisRe     = regexp.MustCompile(`…|\.{3}`)
	ellipsisEdgeRe = regexp.MustCompile(`^(?:…|\.{3})|(?:…|\.{3})[\s"')\]]*$`)
	// inlineBulletRe: " - Real-time threat…" — a hyphen bullet after a space and before a capital.
	inlineBulletRe = regexp.MustCompile(`\s-\s+\p{Lu}`)
	// uiWidgetPhrases are share/consent/link-widget strings with no prose use.
	// Only strings that cannot occur in an explanatory sentence. "learn more",
	// "read more", "share on", "cookie settings", "back to top" can ("To opt out,
	// open cookie settings and disable analytics."), so they are deliberately
	// absent: both rejecting on them and cutting the text before them would
	// destroy a real sentence.
	uiWidgetPhrases = []string{"opens in new tab", "opens in a new tab", "opens in new window", "summarize with ai"}
	// chromeMarkerRe finds the last byline / widget marker for stripChromePrefix.
	chromeMarkerRe = regexp.MustCompile(`(?i)opens in (?:a )?new (?:tab|window)|summarize with ai|\bon this page\b|\d+\s*min(?:ute)?s?\s+read\b|\b(?:written|reviewed|edited|posted|published|updated|last updated)(?:\s+(?:by|on))?\s*:\s*(?:\d[\d/.\-]*\d)?`)
)

// stripChromePrefix drops page chrome glued in front of a real sentence: the
// text up to and including the last byline/widget marker ("Written by: … On
// This Page Your email domain is …" -> "Your email domain is …"). Without it
// the whole chunk is rejected and the real sentence behind the chrome is lost.
// The cut happens only when the prefix before the marker is itself chrome
// (empty, carries byline/widget signals, or is a long non-prose run): a marker
// phrase inside real prose ("The docs on this page explain X, and Y does Z")
// leaves the sentence intact. A marker at the very end leaves "" (rejected
// downstream).
func stripChromePrefix(s string) string {
	locs := chromeMarkerRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	last := locs[len(locs)-1]
	if !isChromePrefix(s[:last[0]]) {
		return s
	}
	return strings.TrimLeft(s[last[1]:], " \t*_:-–—|·•")
}

func isChromePrefix(prefix string) bool {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" || hasChromeSignal(prefix) || chromeMarkerRe.MatchString(prefix) {
		return true
	}
	return len(strings.Fields(prefix)) >= minProseWords && !hasProseShape(prefix)
}

// isProse reports whether s reads as a complete prose sentence rather than
// page chrome, a heading or a truncated search snippet.
func isProse(s string) bool {
	s = strings.TrimSpace(s)
	// Any sentence ending in "?" is rejected on purpose, content questions
	// included ("Почему возникает ошибка?"): an extractive answer sentence must
	// answer, and a question never does (owner decision on PR #381).
	return s != "" && !endsWithQuestion(s) && !hasChromeSignal(s) && hasProseShape(s)
}

// endsWithQuestion reports a trailing "?" or full-width "？" once closing
// quotes and brackets are trimmed: «Why?», "Why?" and 植物如何吸收二氧化碳？」
// are questions too.
func endsWithQuestion(s string) bool {
	s = strings.TrimRightFunc(s, func(r rune) bool {
		return isSentenceCloser(r) || r == '」' || r == '』' || r == '）' || unicode.IsSpace(r)
	})
	return strings.HasSuffix(s, "?") || strings.HasSuffix(s, "？")
}

// hasChromeSignal: snippet ellipses, widget strings, bylines, bullet runs.
func hasChromeSignal(s string) bool {
	// Search-engine snippets are stitched from fragments with ellipses: they
	// start or end with one, or carry several. A single mid-sentence ellipsis
	// in prose is kept.
	if ellipsisRe.MatchString(s) && (ellipsisEdgeRe.MatchString(s) || len(ellipsisRe.FindAllStringIndex(s, -1)) >= 2) {
		return true
	}
	lower := strings.ToLower(s)
	for _, p := range uiWidgetPhrases {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return bylineRe.MatchString(s) || len(inlineBulletRe.FindAllStringIndex(s, -1)) >= bulletRunMin
}

// hasProseShape: enough words, no glued link text, not a Title Case row.
func hasProseShape(s string) bool {
	words := strings.Fields(s)
	alpha, caps, lowerContent := 0, 0, 0
	for i, w := range words {
		if !hasLetter(w) {
			continue
		}
		alpha += wordWeight(w)
		if i > 0 && startsUpper(w) {
			caps++
		}
		if isGluedToken(w) {
			return false
		}
		if isLowercaseInitialWord(w, lowerWordMinLen) {
			lowerContent++
		}
	}
	if alpha < minProseWords {
		return false
	}
	// Technical prose dense with product names ("Amazon Web Services Lambda
	// integrates with Amazon API Gateway…") is capital-heavy too, but carries
	// lowercase content words; headings and nav rows have at most a lone one
	// amid the capitalised labels.
	return alpha < titleCaseMinWords || float64(caps)/float64(alpha-1) <= titleCaseShare || lowerContent >= minLowercaseWords
}

// isLowercaseInitialWord: a lowercase-initial word of >= minLetters letters
// ("integrates", "with"), which Title Case headings do not contain beyond a
// stray "and"/"for"/"of". contentWordLen is the strict content-word variant
// ("integrates"), lowerWordMinLen the lenient one ("with").
func isLowercaseInitialWord(w string, minLetters int) bool {
	letters := 0
	for i, r := range w {
		if unicode.IsLetter(r) {
			if i == 0 && !unicode.IsLower(r) {
				return false
			}
			letters++
		}
	}
	return letters >= minLetters
}

// wordWeight counts a whitespace-delimited token as one word, except that
// unspaced scripts (Han, Kana, Hangul, Thai) carry roughly one word per
// cjkRunesPerWord runes: a full Chinese sentence is a single Fields token.
func wordWeight(w string) int {
	n := 0
	for _, r := range w {
		if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Thai) {
			n++
		}
	}
	return max(1, n/cjkRunesPerWord)
}

func hasLetter(w string) bool {
	for _, r := range w {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

func startsUpper(w string) bool {
	for _, r := range w {
		if unicode.IsLetter(r) {
			return unicode.IsUpper(r)
		}
	}
	return false
}

func isGluedToken(w string) bool {
	if utf8.RuneCountInString(w) < gluedWordLen {
		return false
	}
	humps, prev := 0, rune(0)
	for _, r := range w {
		if unicode.IsUpper(r) && unicode.IsLower(prev) {
			humps++
		}
		prev = r
	}
	return humps >= gluedHumps
}
