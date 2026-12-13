package llm

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MatchOpts tunes quote matching for consumers whose page text still carries
// presentation markup. The zero value keeps the verbatim behaviour the
// research verify path has always had: both sides go through
// normalizeFactText and the match is a single substring check.
type MatchOpts struct {
	// Ellipsis lets a quote skip text: the quote is split on "..." and "…"
	// and every part (at least one rune after normalization) must appear
	// in the haystack, in order.
	Ellipsis bool
	// StripMarkup removes residue that differs between renderings of the
	// same text: leading list bullets, markdown characters (`*_#>|), and
	// spaces around punctuation. Applied to both the haystack and the
	// quote — the exact rules the deep-research-local citation gate used.
	StripMarkup bool
	// Citation switches the normalizer to the citation gate's profile:
	// NFKC compatibility folding (ligatures, full-width letters) plus the
	// gate's small pair map (curly quotes, en/em dash, NBSP), and skips
	// the research profile's ё→е and Unicode-digit-to-ASCII folds — the
	// gate keeps ё distinct from е and ٣ distinct from 3, so a quote that
	// differs from the page only by one of those is held, never a false
	// OK. Set this for verify_quotes (T4 of the go-search port plan); the
	// zero value stays the research verify path's profile.
	Citation bool
}

// MinQuoteRunes is the minimum normalized quote length in runes for a quote
// to be matchable at all. Exported view of minFactQuoteLen; see that
// constant for why short quotes are refused (a false verify is silent).
const MinQuoteRunes = minFactQuoteLen

// quoteTooShort reports whether the normalized quote is under
// MinQuoteRunes. Quote-only state, independent of any haystack — the
// research verify path checks it even when no cited source produced one.
func (o MatchOpts) quoteTooShort(quote string) bool {
	return utf8.RuneCountInString(normalizeFactTextOpts(quote, o)) < MinQuoteRunes
}

// Haystack is page text normalized once per MatchOpts so a caller that
// checks many quotes against one page pays the normalization once.
type Haystack struct {
	text string
	opts MatchOpts
}

// NewHaystack normalizes text for matching under opts.
func NewHaystack(text string, o MatchOpts) Haystack {
	return Haystack{text: normalizeFactTextOpts(text, o), opts: o}
}

// Has reports whether quote is found in the haystack. The reason is "" when
// found, otherwise HeldQuoteTooShort (normalized quote under MinQuoteRunes)
// or HeldQuoteNotInSource. With opts.Ellipsis, every part between "..." /
// "…" separators must appear in the haystack in order; a quote whose parts
// are all empty never matches.
func (h Haystack) Has(quote string) (found bool, reason string) {
	q := normalizeFactTextOpts(quote, h.opts)
	if utf8.RuneCountInString(q) < MinQuoteRunes {
		return false, HeldQuoteTooShort
	}
	if h.opts.Ellipsis {
		if h.hasEllipsis(quote) {
			return true, ""
		}
		return false, HeldQuoteNotInSource
	}
	if strings.Contains(h.text, q) {
		return true, ""
	}
	return false, HeldQuoteNotInSource
}

// quoteSeparatorRe is the citation gate's split rule: "..." or "…", found in
// the quote AS WRITTEN. Splitting after normalization would let markup
// stripping fuse characters into a separator ("budget.*..the" -> "...") or
// shift a literal period across one.
var quoteSeparatorRe = regexp.MustCompile(`\.\.\.|…`)

// hasEllipsis matches a quote whose "..." / "…" parts must each appear in
// the haystack at or after the end of the previous part. The raw quote is
// split first and each part is normalized on its own (so a part never
// carries the spaces the separator was written with); empty parts are
// skipped, and a quote with no non-empty part never matches.
func (h Haystack) hasEllipsis(rawQuote string) bool {
	pos := 0
	matched := false
	for _, raw := range quoteSeparatorRe.Split(rawQuote, -1) {
		part := normalizeFactTextOpts(raw, h.opts)
		if part == "" {
			continue
		}
		i := strings.Index(h.text[pos:], part)
		if i < 0 {
			return false
		}
		pos += i + len(part)
		matched = true
	}
	return matched
}

// factMarkupChars are the markdown residues StripMarkup deletes anywhere in
// the text; leading list bullets are handled separately (factListBulletRe)
// because a "-" mid-line is a hyphen, not a bullet.
const factMarkupChars = "`*_#>|"

// isFactSpace reports whether r is a whitespace rune.
func isFactSpace(r rune) bool { return unicode.IsSpace(r) }

// isFactPunct reports whether r is punctuation-like for spacing purposes:
// neither a letter, a number (any Unicode N category), nor whitespace. This is the Go reading of the
// citation gate's [^\w\s] class (word characters are letters, digits and
// underscore; markup characters are already deleted by then).
func isFactPunct(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !isFactSpace(r)
}
