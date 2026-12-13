package llm

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"

	"github.com/anatolykoptev/go-engine/sources"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

// minFactQuoteLen is the minimum normalized quote length in runes. Below ~20
// chars a substring check is nearly meaningless — generic fragments
// ("the report said", "in recent years") appear in unrelated text and would
// produce false verifies. ~20 runes is roughly one short clause in Russian
// or English.
const minFactQuoteLen = 20

// Metric counters for fact verification. Names follow the package convention
// (llm_*_total); the consumer's registry applies its own namespace prefix.
const (
	metricFactsVerifiedTotal = "llm_facts_verified_total"
	metricFactsHeldTotal     = "llm_facts_held_total"
)

// factNumberRe matches digit runs with internal . , or space separators.
// Space-separated groups must be exactly 3 digits and word-bounded, so
// "1 234 567" is one number but "3 5" and "2024 5678" stay separate.
// NBSP/thin-space variants reach this as plain spaces post-normalization.
// A leading minus is attached by factNumberTokens, not by the regexp.
var factNumberRe = regexp.MustCompile(`[0-9]+(?:[.,][0-9]+)*\b(?: [0-9]{3}\b)*(?:[.,][0-9]+)?`)

// thousandsGroupLen is the digit count a separator group must have to read
// as a thousands separator (en "1,234", de/ru "1.234", ru "1 234").
const thousandsGroupLen = 3

// parseStructuredOutput parses raw LLM output into StructuredOutput, then
// verifies every fact's quote against the text the model was shown for its
// cited sources. Malformed JSON falls back to extracting the answer field.
// Facts are annotated (Status/HeldReason), never dropped; the Answer prose
// is NOT gated.
func (c *Client) parseStructuredOutput(raw string, results []sources.Result, contents map[string]string) *StructuredOutput {
	var out StructuredOutput
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		if answer := ExtractJSONAnswer(raw); answer != "" {
			return &StructuredOutput{Answer: answer}
		}
		return &StructuredOutput{Answer: raw}
	}
	c.verifyFacts(out.Facts, results, contents)
	return &out
}

// verifyFacts checks each fact's quote against the text of each cited
// source: the FULL contents[url] value when fetched content exists, else
// the result snippet. This mirrors BuildSourcesText/BuildSourcesTextWeighted
// only in the CHOICE of source text — fetched content for a source, else
// its snippet — not in token truncation: the haystack is the full text
// whether or not it fit the model's prompt budget. That is deliberate: a
// verbatim quote that exists in the source supports the fact regardless of
// whether the model was shown that part. A fact verifies when its quote is
// found in the haystack of ANY cited index. Facts are annotated in place,
// in order, and counted by outcome.
func (c *Client) verifyFacts(facts []FactItem, results []sources.Result, contents map[string]string) {
	if len(facts) == 0 {
		return
	}
	// Zero MatchOpts: the research verify path is the verbatim matcher
	// with no ellipsis or markup stripping (TestVerifyFacts_ZeroOptsUnchanged).
	haystacks := make(map[int]Haystack, len(results))
	for i, r := range results {
		h := contents[r.URL]
		if h == "" {
			h = r.Content
		}
		if h != "" {
			haystacks[i+1] = NewHaystack(h, MatchOpts{})
		}
	}
	for i := range facts {
		status, reason := verifyFact(&facts[i], len(results), haystacks)
		facts[i].Status = status
		facts[i].HeldReason = reason
		if status == FactStatusVerified {
			c.metrics.Incr(metricFactsVerifiedTotal)
		} else {
			c.metrics.Incr(kitmetrics.Label(metricFactsHeldTotal, "reason", reason))
		}
	}
}

// verifyFact runs the hold checks in order and returns the fact's status.
// First failure wins: no_quote → bad_source_index → quote_too_short →
// quote_not_in_source → number_not_in_quote → verified.
func verifyFact(f *FactItem, numSources int, haystacks map[int]Haystack) (string, string) {
	if strings.TrimSpace(f.Quote) == "" {
		return FactStatusHeld, HeldNoQuote
	}
	valid := false
	for _, idx := range f.Sources {
		if idx >= 1 && idx <= numSources {
			valid = true
			break
		}
	}
	if !valid {
		return FactStatusHeld, HeldBadSourceIndex
	}
	// One matcher for the whole package: Has applies the min-length rule
	// and the match; zero opts reproduce the old verdicts. The length check
	// runs first and standalone, as before: it holds even when no cited
	// source produced a haystack.
	if (MatchOpts{}).quoteTooShort(f.Quote) {
		return FactStatusHeld, HeldQuoteTooShort
	}
	found := false
	for _, idx := range f.Sources {
		if h, ok := haystacks[idx]; ok {
			if found, _ = h.Has(f.Quote); found {
				break
			}
		}
	}
	if !found {
		return FactStatusHeld, HeldQuoteNotInSource
	}
	if !factNumbersCovered(f.Point, f.Quote) {
		return FactStatusHeld, HeldNumberNotInQuote
	}
	return FactStatusVerified, ""
}

// normalizeFactText canonicalizes a string for quote↔source comparison,
// applied identically to the LLM's quote and to the source haystack.
// Case-folds (unicode-aware lowercase), maps curly/low quotes and guillemets
// to ASCII ' and ", maps en/em dash and minus sign to -, maps ё→е (a common
// Russian spelling drift), deletes soft hyphens and zero-width chars, maps
// NBSP/narrow-NBSP/thin space to a plain space (strings.Fields already
// collapses every Unicode White_Space run), and trims. The zero MatchOpts
// path; see normalizeFactTextOpts for the markup-stripping extension.
func normalizeFactText(s string) string {
	return normalizeFactTextOpts(s, MatchOpts{})
}

// normalizeFactTextOpts is the ONE normalizer of the package: every quote
// and haystack string — the verify path and the exported matcher alike —
// goes through here, so MatchOpts only ever widens or narrows the same
// canonical form, never forks it. MatchOpts.Citation selects the citation
// gate's profile (NFKC + the gate's pair map, no ё or digit fold) inside
// this same function; the research profile stays the zero value.
func normalizeFactTextOpts(s string, o MatchOpts) string {
	if o.Citation {
		// Lowercase comes later, after markup deletion: see below.
		s = norm.NFKC.String(s)
		s = strings.Map(citationGateRune, s)
	} else {
		s = norm.NFC.String(s)
		s = strings.ToLower(s)
		s = strings.Map(factNormalizeRune, s)
	}
	if o.StripMarkup {
		// Before whitespace collapse: the bullet rule is line-anchored.
		s = stripFactMarkupChars(s)
	}
	if o.Citation {
		// Full, context-sensitive lowercase like Python's str.lower() in the
		// gate: İ becomes i + U+0307 (not a bare i) and a word-final Σ becomes
		// ς (not σ). It runs after markup deletion and before punctuation
		// spacing, the gate's own order, because the final-sigma rule reads
		// the neighbouring letters ("ΟΣ**Α**" is οσα, not οςα).
		s = cases.Lower(language.Und).String(s)
	}
	if o.StripMarkup {
		s = stripPunctSpacing(s)
	}
	return strings.Join(strings.Fields(s), " ")
}

// factListBulletRe matches a markdown list bullet at the start of a line:
// optional whitespace, one of - * +, then whitespace; newlines count as
// whitespace, Unicode spaces included, as in the citation gate's (?m)^\s*[-*+]\s+
// under Python's Unicode \s. A "-"
// mid-line is a hyphen and stays.
var factListBulletRe = regexp.MustCompile(`(?m)^[\s\p{Z}]*[-*+][\s\p{Z}]+`)

// stripFactMarkupChars removes the presentation residue the citation gate
// removed before it lowercases: leading list bullets and the markdown
// characters of factMarkupChars. Only reachable via MatchOpts.StripMarkup;
// stripPunctSpacing (spaces around punctuation, which differ between
// renderings of the same text) follows it.
func stripFactMarkupChars(s string) string {
	s = factListBulletRe.ReplaceAllString(s, "")
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(factMarkupChars, r) {
			return -1
		}
		return r
	}, s)
}

// stripPunctSpacing deletes a whitespace run when the rune before or after
// it is punctuation-like: "report , says" → "report,says". Whitespace runs
// between two words are kept.
func stripPunctSpacing(s string) string {
	rs := []rune(s)
	var b strings.Builder
	b.Grow(len(s))
	prev := rune(0)
	for i := 0; i < len(rs); {
		if !isFactSpace(rs[i]) {
			b.WriteRune(rs[i])
			prev = rs[i]
			i++
			continue
		}
		j := i
		for j < len(rs) && isFactSpace(rs[j]) {
			j++
		}
		nextIsPunct := j < len(rs) && isFactPunct(rs[j])
		prevIsPunct := b.Len() > 0 && isFactPunct(prev)
		if !nextIsPunct && !prevIsPunct {
			for k := i; k < j; k++ {
				b.WriteRune(rs[k])
			}
		}
		i = j
	}
	return b.String()
}

// citationGateRune is the citation gate's PAIRS map (cite_gate.py): curly
// single/double quotes to ASCII, en/em dash to hyphen, NBSP to space. It is
// deliberately narrower than factNormalizeRune: no ё→е fold, no digit fold,
// no «»/‚/„ or zero-width mappings — the gate keeps those distinct, and a
// citation profile must match the gate it was ported from, nothing wider.
// NFKC has already turned NBSP into a plain space, so the NBSP pair is belt
// and braces. Only reachable via MatchOpts.Citation.
func citationGateRune(r rune) rune {
	switch r {
	case '\u2018', '\u2019': // ‘ ’
		return '\''
	case '\u201c', '\u201d': // “ ”
		return '"'
	case '\u2013', '\u2014': // – —
		return '-'
	case '\u00a0': // NBSP
		return ' '
	}
	return r
}

// factNormalizeRune maps one rune during normalization. Returning -1 deletes.
// A Unicode decimal digit (category Nd — Arabic-Indic, full-width, …) maps
// to its ASCII equivalent so the number rule sees "3" for "٣" and "３".
func factNormalizeRune(r rune) rune {
	if r > '9' && unicode.IsDigit(r) {
		return '0' + ndDigitValue(r)
	}
	switch r {
	case '‘', '’', '‚', '‛':
		return '\''
	case '“', '”', '„', '‟', '«', '»':
		return '"'
	case '–', '—', '−': // en dash, em dash, minus sign
		return '-'
	case 'ё', 'Ё':
		return 'е'
	case '\u00ad', '\u200b', '\u200c', '\u200d', '\u2060', '\ufeff': // soft hyphen, zero-width chars
		return -1
	case '\u00a0', '\u202f', '\u2009': // NBSP, narrow NBSP, thin space
		return ' '
	}
	return r
}

// ndDigitValue returns the numeric value of a Unicode decimal digit. Nd
// digits are always encoded as ten contiguous runes 0-9, so the value is
// the count of contiguous digit runes immediately preceding it, modulo 10
// (an adjacent block's digits contribute whole tens — e.g. the five
// mathematical digit blocks U+1D7CE–U+1D7FF). Call only when
// unicode.IsDigit(r) holds — that is the membership test.
func ndDigitValue(r rune) rune {
	v := rune(0)
	for unicode.IsDigit(r - v - 1) {
		v++
	}
	return v % 10
}

// factNumbersCovered reports whether every number in point also appears in
// quote. Numbers compare by canonical VALUE (see numberForms): thousands
// groupings are dropped, a . or , may read as a decimal mark, and a leading
// minus is part of the value — so "1,234" equals "1234" but "1.5" never
// equals "15" and "-15" never equals "15". Version-like tokens
// ("1.2.3.4") match only their literal form. A false hold is the failure
// we measure; a false verify is silent, so ambiguity resolves toward
// matching only between equal values.
func factNumbersCovered(point, quote string) bool {
	need := factNumberTokens(normalizeFactText(point))
	if len(need) == 0 {
		return true
	}
	have := make(map[string]bool, len(need))
	for _, tok := range factNumberTokens(normalizeFactText(quote)) {
		for _, form := range numberForms(tok) {
			have[form] = true
		}
	}
	for _, tok := range need {
		found := false
		for _, form := range numberForms(tok) {
			if have[form] {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// factNumberTokens extracts number tokens from normalized text. A "-"
// directly before a token is its sign unless another digit precedes it:
// "15-20" is a range (15 and 20), "to -15" is negative fifteen.
func factNumberTokens(s string) []string {
	matches := factNumberRe.FindAllStringIndex(s, -1)
	toks := make([]string, 0, len(matches))
	for _, m := range matches {
		tok := s[m[0]:m[1]]
		if m[0] > 0 && s[m[0]-1] == '-' && (m[0] == 1 || !isDigitByte(s[m[0]-2])) {
			tok = "-" + tok
		}
		toks = append(toks, tok)
	}
	return toks
}

func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }

// numberForms returns the canonical VALUES a number token may represent —
// never a bare digit-concatenation. A separator followed by exactly
// thousandsGroupLen digits may be a thousands separator (dropped in that
// reading); the last . or , may read as a decimal mark (kept as "." in
// that reading) when every earlier group is a valid thousands group. A
// token that fits neither reading ("1.2.3.4", "v1.55.0") is a
// version/identifier and yields only its literal form, which never equals
// a plain number. Examples: "1,234" → {"1234","1.234"}, "1.5" → {"1.5"},
// "1.2.3.4" → {"1.2.3.4"}, "-15" → {"-15"}.
func numberForms(token string) []string {
	sign, body := splitNumberSign(token)
	groups, seps := splitNumberToken(body)
	n := len(groups)
	var forms []string
	if n > 1 && allThreeDigit(groups[1:]) {
		forms = append(forms, canonicalNumber(sign+strings.Join(groups, "")))
	}
	if n > 1 && seps[n-2] != ' ' && allThreeDigit(groups[1:n-1]) {
		forms = append(forms, canonicalNumber(sign+strings.Join(groups[:n-1], "")+"."+groups[n-1]))
	}
	if forms == nil {
		if n == 1 {
			forms = []string{canonicalNumber(token)}
		} else {
			forms = []string{token} // version/identifier: literal form only
		}
	}
	return forms
}

// splitNumberSign separates a token's leading minus from its body.
func splitNumberSign(token string) (sign, body string) {
	if strings.HasPrefix(token, "-") {
		return "-", token[1:]
	}
	return "", token
}

// splitNumberToken splits a number token's body into its digit groups and
// the separators between them: "1,234.56" → ["1","234","56"], [',','.'].
func splitNumberToken(body string) (groups []string, seps []byte) {
	start := 0
	for i := 0; i < len(body); i++ {
		if body[i] == '.' || body[i] == ',' || body[i] == ' ' {
			groups = append(groups, body[start:i])
			seps = append(seps, body[i])
			start = i + 1
		}
	}
	return append(groups, body[start:]), seps
}

// allThreeDigit reports whether every group has exactly thousandsGroupLen
// digits, as a thousands separator requires.
func allThreeDigit(groups []string) bool {
	for _, g := range groups {
		if len(g) != thousandsGroupLen {
			return false
		}
	}
	return true
}

// canonicalNumber renders a numeric reading in canonical form so equal
// VALUES compare equal as strings: leading zeros stripped from the integer
// part, trailing zeros from the fraction, and no negative zero.
func canonicalNumber(v string) string {
	neg := strings.HasPrefix(v, "-")
	if neg {
		v = v[1:]
	}
	intPart, frac, hasFrac := strings.Cut(v, ".")
	intPart = strings.TrimLeft(intPart, "0")
	if intPart == "" {
		intPart = "0"
	}
	if hasFrac {
		frac = strings.TrimRight(frac, "0")
		hasFrac = frac != ""
	}
	out := intPart
	if hasFrac {
		out += "." + frac
	}
	if neg && out != "0" {
		return "-" + out
	}
	return out
}
