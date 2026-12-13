package engine

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Process-question sentence bias for the extractive answer.
//
// For "how does X work" / "what happens during X" the e5 cosine ranks
// sentences that restate the question or talk about the page itself ("This
// article traces the TLS 1.3 handshake message by message", "its handshake
// process is what has people buzzing") above the sentences that state the
// mechanism ("The server sends its certificate chain, then signs a hash of
// the handshake"), because the former repeat the query's own words. On a live
// TLS 1.3 pool the mechanism sentences sat at e5 rank 19-45 of 85 — outside
// the 24-candidate MMR window — and the cross-encoder, scored over the same
// pool, did not separate them either (its top 8 were overview sentences too).
//
// So, for process queries only, the cosine is nudged by two lexical priors: a
// penalty for meta/overview discourse, and a bonus for sentences that carry
// process verbs. Both are small against the 0.18 spread of a pool but large
// against the ~0.05 spread of its top-24, which is where they decide who
// enters the MMR window.
// Score weights added to or subtracted from the e5 cosine.
const (
	// processMetaPenalty is subtracted from a sentence that talks about the
	// document, the reader or the topic's importance instead of the mechanism.
	processMetaPenalty float32 = 0.08
	// processCueBonus is added per distinct process verb, up to processCueMax.
	processCueBonus float32 = 0.02
	// processRestateWeight scales the share of a sentence's words that are the
	// query's own topic terms: "TLS 1.3 handshake process is what has people
	// buzzing" repeats the question, "both derive keys via HKDF" answers it.
	processRestateWeight float32 = 0.15
)

// Counts and lengths.
const (
	processCueMax = 2
	// processRestateNovelMax: the restatement penalty fades linearly with the
	// number of content words beyond the topic and its function words, and is
	// gone at this many. A sentence that says that much about the topic is a
	// definition or a mechanism that happens to repeat its words ("The Calvin
	// cycle fixes carbon dioxide into sugar: each turn of the Calvin cycle uses
	// ATP and NADPH"); only the content-poor echo of the question pays in full.
	processRestateNovelMax = 8
	// minRestateToken is the shortest token (in runes) counted as a word.
	minRestateToken = 3
	// minStemPrefix is the shortest shared prefix (in runes) for two tokens to
	// count as the same word.
	minStemPrefix = 4
	// stemTail is how many trailing runes of the shorter token may differ
	// (inflection: handshake/handshakes, фотосинтез/фотосинтеза).
	stemTail = 1
)

// wb brackets an alternation with Unicode-aware word edges (Go's \b is ASCII
// only, so it never fires next to Cyrillic).
func wb(alt string) string {
	return `(?:^|[^\p{L}\p{N}])(?:` + alt + `)(?:[^\p{L}\p{N}]|$)`
}

// processTail is what may follow the verb of "how does X work": the end of the
// query, a preposition/adverb that continues the process clause ("work from
// stub resolver to authoritative server", "work together"), or "and" followed
// by another question clause ("work and what data structures implement it").
// A bare noun after the verb or after "and" ("how does it work pricing", "how
// does the cache work and pricing") is a different question and does not qualify.
const processTail = `(?:[\s?.!]*$|[\s,;:]+(?:in|under|inside|behind|between|from|over|across|with|for|together|internally|exactly|at|on|step|so)\b|[\s,;:]+and\s+(?:what|how|when|where|which|why)\b)`

// howWorksRe: "how does/do/is/are <subject> work/happen/operate/function" with
// the subject (1-8 words) between the auxiliary and the verb, or "how <subject>
// works". "how to X" (a procedure) and "how are X structured" do not match.
// Groups 1/3 capture the word right before the verb, 2/4 the verb itself.
var howWorksRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])how\s+(?:` +
	`(?:does|do|did|is|are|can|will)\s+(?:[^\s?]+\s+){0,7}?([^\s?]+)\s+(work|works|working|happen|happens|operate|operates|function|functions)` +
	`|(?:[^\s?]+\s+){0,7}?([^\s?]+)\s+(works|operates|functions|happens)` +
	`)` + processTail)

// nonSubjectWords: when the word before the verb is one of these, the "verb"
// is a noun or sits in a relative clause, not the verb of the question: "how
// can I call a function", "how do I write a function that works with
// generics", "how many arguments can a Go function accept".
//
//nolint:goconst // stopword lexicon
var nonSubjectWords = map[string]bool{
	"a": true, "an": true, "the": true, "this": true, "that": true, "these": true, "those": true,
	"which": true, "who": true, "whom": true, "whose": true, "my": true, "your": true, "our": true,
	"its": true, "their": true, "his": true, "her": true, "each": true, "every": true, "any": true,
	"some": true, "no": true, "one": true, "another": true, "of": true, "to": true, "in": true,
	"on": true, "at": true, "for": true, "with": true, "by": true, "from": true,
}

// isHowWorks reports a "how does X work" question whose verb is a verb.
func isHowWorks(query string) bool {
	m := howWorksRe.FindStringSubmatch(query)
	if m == nil {
		return false
	}
	prev := m[1] + m[3]
	return !nonSubjectWords[strings.ToLower(prev)]
}

// The "what happens"/"что происходит" prepositions, split by the role the
// matched preposition plays in the question (#533); the two lists partition
// the vocabulary exactly once. "what happens if X" is a contingency and
// matches neither. The Russian forms mirror the English.
//
//	whatHappensMechRe: the preposition introduces a mechanism noun phrase
//	("during a TLS handshake", "при установке TLS-соединения"). A subordinator
//	later in the query opens a new clause, cut by clauseBreakRe before the
//	first-person check.
//	whatHappensScenarioRe: the preposition is ITSELF a subordinator ("when the
//	bank charges a fee", "когда банк списывает комиссию"): the clause after it
//	is the scenario, so a nested timing clause ("before I get paid", "после
//	того как я получаю зарплату") belongs to it and is not cut.
var whatHappensMechRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(?:` +
	`what\s+happens\s+(?:during|in|inside|at|on|between)\b` +
	`|что\s+происходит\s+(?:при|во\s+время|в|на|между)(?:[^\p{L}\p{N}]|$)` +
	`)`)

var whatHappensScenarioRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(?:` +
	`what\s+happens\s+(?:when|as|while|after|before)\b` +
	`|что\s+происходит\s+(?:когда|после|перед)(?:[^\p{L}\p{N}]|$)` +
	`)`)

// personalRe marks a first-person word ("I", "my", "у меня"). In the
// consequence clause of a "what happens when I miss a payment" question it
// makes the question a consequence for the asker, not a mechanism.
var personalRe = regexp.MustCompile(`(?i)` + wb(`i|me|my|mine|we|our|us|я|мне|меня|мой|моя|моё|мои|мы|наш\p{L}*`))

// clauseBreakRe ends the clause that follows a whatHappensMechRe preposition:
// a subordinator opens a new clause ("during a TLS handshake | when I inspect
// the certificate"). It does NOT apply after a whatHappensScenarioRe
// preposition: there the clause after the preposition is the scenario itself,
// so a nested timing clause ("... before I get paid") belongs to it and stays
// in the first-person check (#533). "как" is not one: "после того как я …" is
// still the first clause.
var clauseBreakRe = regexp.MustCompile(`(?i)` + wb(`when|whenever|if|while|after|before|once|until|когда|если|после|пока|прежде`))

// isWhatHappens reports a "what happens during X" question whose first clause
// after the preposition carries no first-person word. The cut depends on the
// role of the preposition (#533): after a mechanism-noun-phrase preposition
// ("during") a subordinator opens a new clause — "... when I inspect the
// certificate" — and clauseBreakRe cuts it, leaving the mechanism alone.
// After a preposition that is itself a subordinator ("when", "когда") the
// clause after it IS the scenario, so a nested timing clause ("... before I
// get paid") is not cut: its first-person word makes the question a
// consequence for the asker.
func isWhatHappens(query string) bool {
	if loc := whatHappensScenarioRe.FindStringIndex(query); loc != nil {
		return !personalRe.MatchString(query[loc[1]:])
	}
	loc := whatHappensMechRe.FindStringIndex(query)
	if loc == nil {
		return false
	}
	clause := query[loc[1]:]
	if br := clauseBreakRe.FindStringIndex(clause); br != nil {
		clause = clause[:br[0]]
	}
	return !personalRe.MatchString(clause)
}

// processQueryRe covers the phrases that always ask for a sequence, English
// and Russian.
var processQueryRe = regexp.MustCompile(`(?i)` + wb(
	`under the hood`+
		`|step[- ]by[- ]step`+
		`|как\s+(?:работа|происход|функциониру)\p{L}*`+
		`|принцип\s+работы`+
		`|шаг\s+за\s+шагом|пошагов\p{L}*`))

// isProcessQuery reports whether the query asks how something works or what
// happens during it.
func isProcessQuery(query string) bool {
	if isHowWorks(query) || processQueryRe.MatchString(query) {
		return true
	}
	return isWhatHappens(query)
}

// metaDiscourseRe matches sentences about the page, the reader or the topic's
// importance rather than the topic itself. Each alternative is a phrase that
// carries no mechanism by construction.
var metaDiscourseRe = regexp.MustCompile(`(?i)` + wb(
	// the document talks about itself
	`this\s+(?:article|guide|tutorial|post|page|section|chapter|lesson|video)`+
		`|in\s+this\s+(?:article|guide|tutorial|post|section|lesson|video)`+
		`|(?:high-level|quick|brief)\s+overview|comprehensive guide|quick (?:breakdown|summary)`+
		// the author addresses the reader
		`|you(?:'|’)?ll\s+(?:be able|learn|understand|discover)`+
		`|we(?:'|’)?ll\s+(?:break|walk|look|cover|explore)`+
		`|let(?:'|’)?s\s+(?:go|have|look|walk|dive|start|take|see|explore|break|talk|get|step)`+
		`|walk(?:s|ing)?\s+(?:you\s+)?through`+
		`|step\s+through`+
		`|here(?:'|’)?s\s+(?:exactly|how|what|a quick)`+
		// importance / hype framing
		`|what has people|buzz(?:ing)?`+
		`|(?:should|must|needs? to)\s+(?:understand|know)\s+(?:the|how|what|why)`+
		`|most\s+(?:developers|people|engineers)\s+(?:know|think)`+
		`|few\s+(?:can|people|developers|engineers)\s+explain`+
		`|think of it (?:as|like)`+
		// Russian equivalents
		`|в\s+эт(?:ой|ом)\s+(?:статье|заметке|руководстве|материале|разделе|уроке|гайде|обзоре|видео)`+
		`|вы\s+(?:узнаете|научитесь|поймёте|поймете|увидите)`+
		`|мы\s+(?:разберём|разберем|рассмотрим|расскажем|покажем)`+
		`|давайте\s+(?:разберём|разберем|рассмотрим|посмотрим)`+
		`|ты\s+сможешь|вы\s+сможете`))

// processCueWords are verbs that carry a mechanism: an actor does something to
// something. Exact lower-case tokens; forms that double as common nouns
// ("request", "check", "exchange", "post", "sign") are left out so a noun
// never earns the bonus.
var processCueWords = map[string]bool{
	"sends": true, "returns": true, "redirects": true, "exchanges": true,
	"derives": true, "derived": true, "computes": true, "signs": true, "signed": true,
	"verifies": true, "validates": true, "responds": true, "generates": true,
	"receives": true, "encrypts": true, "decrypts": true, "authenticates": true,
	"submits": true, "approves": true, "forwards": true, "resolves": true,
	"delegates": true, "splits": true, "assigns": true, "attaches": true,
	"appends": true, "compares": true,
	// bare forms of verbs that are rarely nouns ("both sides compute ... and derive")
	"send": true, "compute": true, "derive": true, "encrypt": true, "decrypt": true,
	"verify": true, "validate": true, "authenticate": true, "generate": true,
	"submit": true, "approve": true,
}

// processCuePrefixes cover Russian inflection (verbs end in -ет/-ют/-ется...).
var processCuePrefixes = []string{
	"отправля", "возвращ", "перенаправля", "обменива", "вычисля", "подписыва",
	"проверя", "запрашива", "генериру", "разбива",
}

// isProcessCue reports whether a lower-case token is a process verb.
func isProcessCue(tok string) bool {
	if processCueWords[tok] {
		return true
	}
	for _, p := range processCuePrefixes {
		if strings.HasPrefix(tok, p) {
			return true
		}
	}
	return false
}

// processBias returns the additive adjustment for one sentence: a bonus for
// each distinct process verb (capped) minus a penalty for meta discourse.
func processBias(text string, terms []string) float32 {
	var bias float32
	if metaDiscourseRe.MatchString(text) {
		bias -= processMetaPenalty
	}
	seen := map[string]bool{}
	var words, hits, novel int
	for _, tok := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if utf8.RuneCountInString(tok) < minRestateToken {
			continue
		}
		words++
		switch {
		case isQueryTerm(tok, terms):
			hits++
		case !processFunctionWords[tok]:
			novel++
		}
		if isProcessCue(tok) && len(seen) < processCueMax {
			seen[tok] = true
		}
	}
	if words > 0 && novel < processRestateNovelMax {
		// Linear fade: a sentence with no novel content pays the full penalty,
		// one with processRestateNovelMax novel words pays none.
		fade := 1 - float32(novel)/float32(processRestateNovelMax)
		bias -= processRestateWeight * fade * float32(hits) / float32(words)
	}
	return bias + float32(len(seen))*processCueBonus
}

// processFunctionWords are words that carry no content of their own; they do
// not count as "something new said about the topic".
var processFunctionWords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`the and for with that this from are was were has have had been being into over
		than then them they their its our out all any can will would should could also not but you your his her she
		him who whom what when where which while about after before between during through under above below each
		both either more most some such only own same very just how why does did via per
		это как так что его она они оно все был была были было быть для при над под про без
		или его ему них нем там тут где кто чем тем чтобы когда если уже еще только также очень
		можно между через после перед этот эта эти того этой этом`) {
		m[w] = true
	}
	return m
}()

// processQuestionWords are the words that make a query a process question;
// they say what is asked, not what the topic is, so a sentence repeating them
// ("MVCC works by attaching metadata") is not restating the topic.
//
//nolint:goconst // stopword lexicon
var processQuestionWords = map[string]bool{
	"work": true, "works": true, "working": true, "happen": true, "happens": true,
	"operate": true, "operates": true, "function": true, "functions": true,
	"during": true, "step": true, "does": true, "under": true, "hood": true,
	"как": true, "работает": true, "работают": true, "что": true, "происходит": true,
	"принцип": true, "работы": true, "шаг": true, "шагом": true,
}

// topicTerms returns the query's content terms minus the process-question
// words: what the sentence would be restating if it just repeats the topic.
func topicTerms(query string) []string {
	var out []string
	for _, t := range queryContentTerms(query) {
		if !processQuestionWords[t] {
			out = append(out, t)
		}
	}
	return out
}

// isQueryTerm reports whether a sentence token is one of the topic terms. The
// comparison is symmetric: the tokens share a common stem, so an inflection on
// either side matches ("handshakes"/"handshake", "фотосинтеза"/"фотосинтез").
func isQueryTerm(tok string, terms []string) bool {
	for _, t := range terms {
		if sameStem(tok, t) {
			return true
		}
	}
	return false
}

// sameStem reports whether two lower-case words share a common stem: a common
// prefix of at least minStemPrefix runes that covers the shorter word except
// for at most stemTail trailing runes.
func sameStem(a, b string) bool {
	if a == b {
		return true
	}
	ra, rb := []rune(a), []rune(b)
	n := min(len(ra), len(rb))
	common := 0
	for common < n && ra[common] == rb[common] {
		common++
	}
	return common >= minStemPrefix && common >= n-stemTail
}

// applyProcessBias re-ranks scored for a process query; any other query is
// returned untouched. scored must be sorted by score desc (and is again on
// return).
func applyProcessBias(query string, scored []scoredSentence) []scoredSentence {
	if !isProcessQuery(query) {
		return scored
	}
	terms := topicTerms(query)
	for i := range scored {
		scored[i].score += processBias(scored[i].text, terms)
	}
	sort.SliceStable(scored, func(i, j int) bool { return scored[i].score > scored[j].score })
	return scored
}
