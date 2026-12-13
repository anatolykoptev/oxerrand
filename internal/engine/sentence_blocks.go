package engine

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Block-aware sentence splitting for the extractive answer pool.
//
// splitSentences cuts only at ". " / "! " / "? ", so every line of page
// furniture that carries no terminal punctuation (toolbar rows, a table of
// contents, section headings, figure captions, list-item labels, the
// "3-word head" stubs ox-browser leaves behind) is glued onto the next real
// sentence: "Table of contents Exit editor mode Ask LearnAsk Learn … Summarize
// this article for me The OAuth 2.0 authorization code grant type … web APIs."
// is ONE candidate whose real sentence sits behind a page of chrome. The
// punctuation-free forms are language-independent (a Russian heading is sentence
// case, so no Title Case heuristic can catch it) — the structural signal is the
// line layout: furniture sits on its own line and does not end like a sentence.
//
// extractiveSentences therefore splits the body into blocks first (blank line,
// list item, heading and table row each start one) and only then into
// sentences, and drops anything that does not end like a sentence. A single
// newline inside a paragraph is NOT a boundary: hard-wrapped bodies (raw
// READMEs, PDF text) break mid-sentence.

// headingMaxWords bounds a heading line: longer unterminated lines are
// hard-wrapped prose, not titles.
const headingMaxWords = 12

// titleLineMinWords / titleLineCapsShare: a glued title line has at least this
// many words and a larger share of them capitalised.
const (
	titleLineMinWords  = 3
	titleLineCapsShare = 0.6
)

var (
	// blockStartRe matches a line that opens its own block: a heading, a
	// bullet, a numbered item or a table row.
	blockStartRe = regexp.MustCompile(`^(?:#{1,6}\s|[*\-+•]\s|\d{1,3}[.)]\s|\|)`)
	// headingLineRe: a Markdown ATX heading block is never a sentence, even
	// when it happens to end in a period.
	headingLineRe = regexp.MustCompile(`^#{1,6}\s`)
	// trailingRefRe: a footnote marker after the final stop ("…word.[1]").
	trailingRefRe = regexp.MustCompile(`(?:\\?\[\d{1,3}\\?\])+$`)
)

// extractiveSentences splits a page body (or CE passage) into candidate
// sentences. Heading blocks and sentences that do not end with terminal
// punctuation are dropped: they are headings, labels, UI rows or a truncated
// tail, never a complete statement. The one exception is a substantive list
// item: bullets routinely carry a complete clause with no final stop
// ("* Access tokens are short-lived; refresh tokens let you get new ones
// silently"), see isListFact.
func extractiveSentences(text string) []string {
	var out []string
	for _, block := range splitBlocks(text) {
		if headingLineRe.MatchString(block) {
			// A heading block is one line. Extractors sometimes mark a whole
			// paragraph as a heading ("### Световая фаза проходит на мембранах
			// тилакоидов. Ее начало связано с…"): when the heading text itself
			// ends like a sentence it is prose, not a title.
			block = strings.TrimSpace(headingLineRe.ReplaceAllString(block, ""))
			if !endsSentence(block) {
				continue
			}
		}
		listItem := blockStartRe.MatchString(block) && !strings.HasPrefix(block, "|")
		sentences := splitCJKSentences(block)
		for i, s := range sentences {
			switch {
			case endsSentence(s):
				out = append(out, s)
			case listItem && i == len(sentences)-1 && isListFact(s):
				out = append(out, s)
			}
		}
	}
	return out
}

// Fact bullets are told from labels by length: in the fetched bodies the
// unpunctuated bullets that carry a statement have 8+ words after the marker
// ("* OAuth 2.0 delegates access — users grant apps permission to act on
// their behalf…", 18), while labels, TOC entries and code steps have 3-7
// ("* Single-page web application (SPA)", "2. Compute public key `A = a * G`").
const listFactMinWords = 8

var (
	// listMarkerRe is the bullet / number prefix of a list item.
	listMarkerRe = regexp.MustCompile(`^(?:[*\-+•]|\d{1,3}[.)])\s+`)
	// linkResidueRe: a list item ending in a link destination ("Title: /path/",
	// "Title: page.html") is a link list, not a statement.
	linkResidueRe = regexp.MustCompile(`(?:\s/\S*|\S\.(?:html?|php|aspx?))$`)
	// cjkTerminatorRe matches a full-width sentence stop and the closers that
	// belong to the sentence it ends.
	cjkTerminatorRe = regexp.MustCompile(`[。！？]+[」』”’）)\]]*`)
)

// isListFact reports whether an unpunctuated list item is a complete clause:
// enough words, not a lead-in ("…:"), not a link-list entry, not a Title Case
// navigation label (see isTitleCaseNav).
func isListFact(s string) bool {
	s = strings.TrimSpace(listMarkerRe.ReplaceAllString(strings.TrimSpace(s), ""))
	if strings.HasSuffix(s, ":") || linkResidueRe.MatchString(s) {
		return false
	}
	words := 0
	for _, w := range strings.Fields(s) {
		if hasLetter(w) {
			words += wordWeight(w)
		}
	}
	if words < listFactMinWords {
		return false
	}
	return !isTitleCaseNav(s)
}

// navTitleCaseShare: capitalised share above which an all-Latin list item is
// a navigation label, not a fact. Measured on testdata/extractive_junk/:
// every Latin-script fact bullet kept today sits at or below 0.27
// ("The Authorization Code + PKCE flow is the correct choice…" in
// en_authgear_summary_bullets.txt; the prose bullets in
// en_encryptionconsulting_tls.txt), while the Title Case TOC rows in
// en_encryptionconsulting_tls.txt ("What is a TLS Handshake Failure and What
// Causes It?") reach 0.70-0.86. Same value as the prose filter's
// titleCaseShare; the two groups are split with wide margin.
const navTitleCaseShare = 0.5

// navFuncWords: lowercase function words whose presence marks a capital-heavy
// run as prose. Title Case labels lower almost nothing ("Keep Every TLS
// Handshake Running Smoothly"), genuine sentences scatter "the", "for", "to".
//
//nolint:goconst // stopword lexicon
var navFuncWords = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "to": true, "in": true,
	"for": true, "and": true, "or": true, "is": true, "are": true,
	"with": true, "by": true, "from": true,
}

// isTitleCaseNav reports whether s is a Title Case navigation label rather
// than a fact: every lettered word is Latin-script (CJK and Cyrillic items
// keep the word-count rule alone), most words are capitalised, and no
// lowercase function word from navFuncWords appears. isListFact counts words
// only, so a punctuation-free related-articles list rendered as bullets (the
// TOC-bullet format of en_encryptionconsulting_tls.txt) would otherwise
// enter the candidate pool.
func isTitleCaseNav(s string) bool {
	words, caps := 0, 0
	for _, w := range strings.Fields(s) {
		if !hasLetter(w) {
			continue
		}
		for _, r := range w {
			if unicode.IsLetter(r) {
				if !unicode.Is(unicode.Latin, r) {
					return false
				}
				break
			}
		}
		words++
		if startsUpper(w) {
			caps++
		}
		if navFuncWords[w] {
			return false
		}
	}
	return words >= listFactMinWords && float64(caps)/float64(words) > navTitleCaseShare
}

// splitCJKSentences is splitSentences plus the full-width terminators
// (。！？) that splitSentences does not know: a Chinese paragraph holds
// several sentences without any ASCII ". ". It lives here so the other
// splitSentences callers keep their behaviour.
func splitCJKSentences(block string) []string {
	var out []string
	rest := block
	for {
		loc := cjkTerminatorRe.FindStringIndex(rest)
		if loc == nil {
			break
		}
		out = append(out, splitSentences(rest[:loc[1]])...)
		rest = rest[loc[1]:]
	}
	return append(out, splitSentences(rest)...)
}

// splitBlocks cuts text at blank lines and before every line that opens a
// heading, list item or table row. Lines of one block are re-joined with "\n"
// so cleanCandidate still sees (and drops) heading lines glued inside.
func splitBlocks(text string) []string {
	var blocks []string
	var cur []string
	flush := func() {
		if kept := dropHeadingLines(cur); len(kept) > 0 {
			blocks = append(blocks, strings.Join(kept, "\n"))
		}
		cur = nil
	}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			flush()
			continue
		}
		if blockStartRe.MatchString(t) {
			flush()
		}
		cur = append(cur, t)
		if headingLineRe.MatchString(t) {
			// A heading is a block of exactly one line: the text under it
			// belongs to the next block, not to the heading.
			flush()
		}
	}
	flush()
	return blocks
}

// dropHeadingLines removes title lines glued in front of the text they head
// inside one block ("How OAuth 2.0 Works: A Developer's Guide (2026)\nEvery
// time you click…"). Only the last line of a block is never judged.
func dropHeadingLines(lines []string) []string {
	if len(lines) < 2 {
		return lines
	}
	kept := make([]string, 0, len(lines))
	for i, l := range lines {
		if i < len(lines)-1 && isHeadingLine(l, lines[i+1]) {
			continue
		}
		kept = append(kept, l)
	}
	return kept
}

// isHeadingLine: a short unterminated Title Case line (isTitleCaseLine)
// followed by a capitalised line. Capitalisation of the next line alone is
// NOT enough: a hard-wrapped sentence may continue with a proper name
// ("The authorization code flow lets\nMicrosoft applications access…"), so
// the line itself must look like a title. On the captured bodies (13 pages,
// 38 multi-line blocks) all 16 lines this rule drops are Title Case headings,
// captions or bylines; sentence-case headings glued by a single newline do not
// occur there (extractors mark them with "#" or a blank line), so they are
// kept rather than risking half a sentence.
func isHeadingLine(line, next string) bool {
	if len(strings.Fields(line)) > headingMaxWords || endsSentence(line) || !startsUpper(next) || !isTitleCaseLine(line) {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(line)
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == ')' || r == ']'
}

// isTitleCaseLine: >= titleLineMinWords words, most of them capitalised, and
// no lowercase content word (the same escape hasProseShape uses).
func isTitleCaseLine(line string) bool {
	words, caps := 0, 0
	for _, w := range strings.Fields(line) {
		if !hasLetter(w) {
			continue
		}
		words++
		if startsUpper(w) {
			caps++
		}
		if isLowercaseInitialWord(w, contentWordLen) {
			return false
		}
	}
	return words >= titleLineMinWords && float64(caps)/float64(words) > titleLineCapsShare
}

// endsSentence reports whether s ends with terminal punctuation, ignoring
// closing quotes/brackets, emphasis marks and trailing footnote markers.
// ";" counts: a list item ending in ";" is a complete clause.
func endsSentence(s string) bool {
	s = strings.TrimSpace(s)
	for {
		trimmed := strings.TrimSpace(trailingRefRe.ReplaceAllString(s, ""))
		trimmed = strings.TrimRightFunc(trimmed, func(r rune) bool {
			return isSentenceCloser(r) || r == '」' || r == '』' || r == '）' || r == '*' || r == '_' || unicode.IsSpace(r)
		})
		if trimmed == s {
			break
		}
		s = trimmed
	}
	r, size := utf8.DecodeLastRuneInString(s)
	switch r {
	case '.':
		// "Full Text ." — a space before the stop is bibliography/link-list
		// residue ("Title ."), never prose. Not applied to "!" / "?": French
		// typography puts a space before those.
		prev, _ := utf8.DecodeLastRuneInString(s[:len(s)-size])
		return !unicode.IsSpace(prev)
	case '!', '?', '…', ';', '。', '！', '？':
		return true
	}
	return false
}
