package queryclass

import (
	"strings"
	"unicode"
)

// isWordSep splits tokens. An underscore stays inside a token so code
// identifiers (wp_query, add_action) survive as one token.
func isWordSep(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }

// tokenize lowercases q and splits it into whole tokens (Unicode letters and
// digits plus underscore).
func tokenize(q string) []string { return strings.FieldsFunc(strings.ToLower(q), isWordSep) }

// phrase is a whole-token sequence. A trailing '*' on the last word makes that
// word a prefix ("claude hook*" matches "claude hooks").
type phrase struct {
	words      []string
	lastPrefix bool
}

func compilePhrase(s string) phrase {
	s = strings.ToLower(s)
	p := phrase{}
	if strings.HasSuffix(s, "*") {
		p.lastPrefix = true
		s = strings.TrimSuffix(s, "*")
	}
	p.words = strings.FieldsFunc(s, isWordSep)
	return p
}

func compilePhrases(ss []string) []phrase {
	out := make([]phrase, len(ss))
	for i, s := range ss {
		out[i] = compilePhrase(s)
	}
	return out
}

// view is a tokenised query ready for matching.
type view struct {
	tokens []string
	set    map[string]struct{}
}

func newView(q string) view {
	toks := tokenize(q)
	set := make(map[string]struct{}, len(toks))
	for _, t := range toks {
		set[t] = struct{}{}
	}
	return view{tokens: toks, set: set}
}

func (v view) has(tok string) bool {
	_, ok := v.set[tok]
	return ok
}

func (v view) hasPrefix(prefix string) bool {
	for _, t := range v.tokens {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	return false
}

// hasPhrase reports a whole-token sequence match.
func (v view) hasPhrase(p phrase) bool {
	n := len(p.words)
	if n == 0 || n > len(v.tokens) {
		return false
	}
	for i := 0; i+n <= len(v.tokens); i++ {
		if v.phraseAt(p, i) {
			return true
		}
	}
	return false
}

func (v view) phraseAt(p phrase, i int) bool {
	last := len(p.words) - 1
	for j, w := range p.words {
		t := v.tokens[i+j]
		if j == last && p.lastPrefix {
			if !strings.HasPrefix(t, w) {
				return false
			}
			continue
		}
		if t != w {
			return false
		}
	}
	return true
}

func (v view) anyToken(ws []string) bool {
	for _, w := range ws {
		if v.has(w) {
			return true
		}
	}
	return false
}

func (v view) anyPrefix(ps []string) bool {
	for _, p := range ps {
		if v.hasPrefix(p) {
			return true
		}
	}
	return false
}

func (v view) anyPhrase(ps []phrase) bool {
	for _, p := range ps {
		if v.hasPhrase(p) {
			return true
		}
	}
	return false
}

// weakHit applies the weak-word rule: words that also occur in technical
// queries count only when the query is at most weakMaxTokens long or holds two
// distinct weak words ("latest rust features" stays untagged, "weather paris"
// is news). Adapted from the Marginalia routing rule (go-engine PR #138).
func (v view) weakHit(weak []string) bool {
	hits := 0
	for _, w := range weak {
		if v.has(w) {
			hits++
		}
	}
	return hits >= weakMinHits || (hits == 1 && len(v.tokens) <= weakMaxTokens)
}

// rule is one tag's lexicon. A strong hit (token, prefix or phrase) scores
// scoreStrong; a weak hit scores scoreWeak. An ambiguous token is a word that
// is also an ordinary name or noun ("питер", "акции", "биржа"): it scores
// strong only next to a token from context, and otherwise not at all.
type rule struct {
	tag       Tag
	tokens    []string
	prefixes  []string
	phrases   []phrase
	weak      []string
	ambiguous []string
	context   []string
}

func (r rule) score(v view) float64 {
	if v.anyToken(r.tokens) || v.anyPrefix(r.prefixes) || v.anyPhrase(r.phrases) {
		return scoreStrong
	}
	if v.anyToken(r.ambiguous) && (v.anyToken(r.context)) {
		return scoreStrong
	}
	if len(r.weak) > 0 && v.weakHit(r.weak) {
		return scoreWeak
	}
	return 0
}

// commonTLDs backs the bare-domain navigational check ("github.com"): a dotted
// single token is a site name only when its last label is a real TLD, so file
// names ("main.go") and library names ("socket.io") stay searchable. io, net,
// ai, dev and app are left out: too many libraries and tools are named that
// way. Adapted from go-engine PR #138.
var commonTLDs = map[string]struct{}{
	"com": {}, "org": {}, "ru": {}, "co": {}, "edu": {}, "gov": {}, "info": {}, "me": {}, "tv": {}, "xyz": {},
}

// isSiteName reports a URL, a www. host or a bare "name.tld" query.
func isSiteName(q string) bool {
	if strings.Contains(q, "://") || strings.Contains(q, "www.") {
		return true
	}
	f := strings.Fields(q)
	if len(f) != 1 {
		return false
	}
	i := strings.LastIndex(f[0], ".")
	if i <= 0 {
		return false
	}
	_, ok := commonTLDs[f[0][i+1:]]
	return ok
}

// hasSiteOperator reports a site: operator in the raw lowercased query.
func hasSiteOperator(q string) bool {
	for _, f := range strings.Fields(q) {
		if strings.HasPrefix(f, "site:") && len(f) > len("site:") {
			return true
		}
	}
	return false
}
