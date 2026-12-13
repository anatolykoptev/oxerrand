package engine

import (
	"context"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	kitembed "github.com/anatolykoptev/go-kit/embed"
)

const (
	embAnswerMaxSentences = 8
	embAnswerTopK         = 3
	minSentenceLen        = 15
	// Pool sizing. Live logs showed 35-43 sentences / 3.5-5.6 KB over 8 pages
	// with the old "first 6 per page" rule, so definitions deeper in a page
	// never reached scoring. The pool now spans whole page bodies (or the CE
	// passages that replace them) under a hard cap that bounds embed cost:
	// 128 sentences x <=400 chars = 4 embed chunks of 32 (go-kit chunk size).
	// A 2000-char CE passage holds ~16-20 sentences, so 8 pages fit the cap
	// almost whole.
	embAnswerPoolCap = 128
	// embAnswerMaxPerSrc caps one page's facts. 4 (was 2) because a single
	// authoritative page often holds every aspect of a definitional answer.
	embAnswerMaxPerSrc = 4
	// embAnswerMMRCandidates bounds the MMR candidate set to the top-N
	// sentences by relevance: diversity then trades only among sentences
	// that are already on-topic, never promotes an irrelevant outlier.
	embAnswerMMRCandidates = 24
	// embAnswerMMRLambda is the relevance weight for sentence MMR (the source
	// rerank keeps mmrLambda=0.7). e5 cosine is compressed: the top-24
	// sentences of one query sit within ~0.05 of each other, while the
	// similarity penalty between any two on-topic sentences swings 0.75-0.95
	// (plus the exponential term above 0.85). At 0.7 the 0.3-weighted penalty
	// dominates that 0.05 relevance spread, so MMR picked the most dissimilar
	// sentence — the generic "MVCC" / go.sum ones that evicted the visibility-map
	// and `go mod tidy` direct answers live. At 0.85 diversity only decides
	// near-ties, yet a true near-duplicate (sim ~0.97 -> penalty 1.77) still
	// loses to any distinct on-topic sentence (see the extractive quality tests).
	embAnswerMMRLambda = 0.85
)

type sourceSentence struct {
	text      string
	sourceIdx int
}

type scoredSentence struct {
	sourceSentence
	score float32
	vec   []float32 // passage embedding; nil when unavailable (MMR then sees no similarity)
}

// BuildEmbeddingAnswer creates structured output using embedding-based sentence selection.
// Falls back to BuildSkipAnswer if embedder is unavailable.
func BuildEmbeddingAnswer(ctx context.Context, query string, results []SearxngResult, contents map[string]string) SmartSearchOutput {
	if !EmbedderAvailable() {
		return BuildSkipAnswer(query, results, contents)
	}

	sentences := collectSentences(query, results, contents)
	if len(sentences) == 0 {
		return BuildSkipAnswer(query, results, contents)
	}

	// Truncate long sentences for faster embedding.
	const maxSentenceChars = 400
	for i := range sentences {
		r := []rune(sentences[i].text)
		if len(r) > maxSentenceChars {
			sentences[i].text = string(r[:maxSentenceChars])
		}
	}

	texts := make([]string, 0, len(sentences)+1)
	texts = append(texts, kitembed.E5QueryPrefix+query)
	for _, s := range sentences {
		texts = append(texts, kitembed.E5PassagePrefix+s.text)
	}

	totalChars := 0
	for _, s := range sentences {
		totalChars += len(s.text)
	}

	embedStart := time.Now()
	vecs, err := EmbedBatch(ctx, texts)
	if err != nil {
		slog.Warn("embedding_answer: embed failed, falling back", slog.Any("error", err))
		return BuildSkipAnswer(query, results, contents)
	}
	slog.Info("embedding_answer: batch completed",
		slog.Int("sentences", len(sentences)),
		slog.Int("total_chars", totalChars),
		slog.Duration("embed_time", time.Since(embedStart)),
	)

	queryVec := vecs[0]
	sentVecs := vecs[1:]

	scored := applyProcessBias(query, scoreSentences(sentences, queryVec, sentVecs))
	return buildAnswerFromSentences(query, scored, results, embAnswerMaxSentences)
}

// collectSentences builds the candidate pool from whole page bodies. Each
// page gets a fair share of embAnswerPoolCap; a page with more sentences than
// its share keeps the ones sharing the most query terms (ties: earlier first)
// in document order — so a definition deep in the page competes on merit
// instead of being cut by position.
func collectSentences(query string, results []SearxngResult, contents map[string]string) []sourceSentence {
	type page struct {
		idx       int
		sentences []string
	}
	var pages []page
	for i, r := range results {
		content := contents[r.URL]
		// A fetched body is block-structured and every sentence ends with a
		// stop; a search snippet is one run of text that usually has neither
		// layout nor a final period, so it keeps the plain splitter.
		split := extractiveSentences
		if content == "" {
			content = sanitizeSnippetText(r.Content)
			split = splitSentences
		}
		if content == "" {
			continue
		}
		var cleaned []string
		for _, s := range split(content) {
			if s = cleanCandidate(s, r.Title); len(s) >= minSentenceLen {
				cleaned = append(cleaned, s)
			}
		}
		if len(cleaned) > 0 {
			pages = append(pages, page{idx: i, sentences: cleaned})
		}
	}
	if len(pages) == 0 {
		return nil
	}
	// Fair slice of the cap, never more: a floor above cap/pages (the old
	// max(6, ...)) overshoots the cap with >21 pages and the final truncation
	// then starves the later pages.
	share := max(1, embAnswerPoolCap/len(pages))
	terms := queryContentTerms(query)

	var pool []sourceSentence
	for _, p := range pages {
		for _, s := range pickBySharedTerms(p.sentences, terms, share) {
			pool = append(pool, sourceSentence{text: s, sourceIdx: p.idx})
		}
	}
	if len(pool) > embAnswerPoolCap {
		pool = pool[:embAnswerPoolCap]
	}
	return pool
}

// answerStopwords are dropped from the query before lexical preselection;
// they match nearly every sentence and carry no topical signal.
var answerStopwords = map[string]bool{
	"what": true, "the": true, "how": true, "does": true, "are": true, "and": true,
	"for": true, "with": true, "between": true, "this": true, "that": true,
	"from": true, "about": true, "which": true, "why": true, "when": true,
}

func queryContentTerms(query string) []string {
	var out []string
	for _, t := range extractTerms(query) {
		if !answerStopwords[t] {
			out = append(out, t)
		}
	}
	return out
}

// pickBySharedTerms returns at most n sentences, in original order. Under the
// limit everything is kept; over it, the n sentences with the most query-term
// hits win (earlier position breaks ties).
func pickBySharedTerms(sentences []string, terms []string, n int) []string {
	if len(sentences) <= n {
		return sentences
	}
	type ranked struct{ pos, hits int }
	r := make([]ranked, len(sentences))
	for i, s := range sentences {
		lower := strings.ToLower(s)
		for _, t := range terms {
			if strings.Contains(lower, t) {
				r[i].hits++
			}
		}
		r[i].pos = i
	}
	sort.SliceStable(r, func(i, j int) bool { return r[i].hits > r[j].hits })
	keep := r[:n]
	sort.Slice(keep, func(i, j int) bool { return keep[i].pos < keep[j].pos })
	out := make([]string, 0, n)
	for _, k := range keep {
		out = append(out, sentences[k.pos])
	}
	return out
}

// cleanCandidate strips markdown heading/nav decoration glued onto a sentence
// (headings carry no terminal punctuation, so splitSentences merges them with
// the next real sentence) and returns "" for boilerplate that wins embedding
// score on word overlap alone: symbol-heavy nav blobs or bare title echoes.
func cleanCandidate(s, title string) string {
	// Heading lines drop whole — their words repeat the title and beat real
	// sentences on word-overlap scoring.
	lines := strings.Split(s, "\n")
	keep := lines[:0]
	for _, l := range lines {
		if t := strings.TrimSpace(l); t != "" && !mdHeadingRe.MatchString(t) {
			keep = append(keep, l)
		}
	}
	s = strings.Join(keep, " ")
	s = stripChromePrefix(s)
	for s != "" {
		r, size := utf8.DecodeRuneInString(s)
		if r == '*' || r == '-' || r == '>' || r == '•' || unicode.IsSpace(r) {
			s = s[size:]
			continue
		}
		break
	}
	s = strings.TrimSpace(s)
	if s == "" || isBoilerplate(s) || !isProse(s) || strings.EqualFold(s, strings.TrimSpace(title)) {
		return ""
	}
	return s
}

// isBoilerplate reports text that wins embedding score on word overlap while
// carrying no substance: symbol-chrome nav breadcrumbs (→•⏱»‹×|·) or text
// that is mostly non-letters.
func isBoilerplate(s string) bool {
	letters, total, chrome := 0, 0, 0
	for _, r := range s {
		total++
		switch {
		case unicode.IsLetter(r):
			letters++
		case strings.ContainsRune("→•⏱»‹×|·", r):
			chrome++
		}
	}
	return total == 0 || float64(letters)/float64(total) < 0.4 || chrome >= 3
}

func scoreSentences(sentences []sourceSentence, queryVec []float32, sentVecs [][]float32) []scoredSentence {
	scored := make([]scoredSentence, len(sentences))
	for i, s := range sentences {
		var sim float32
		if i < len(sentVecs) && sentVecs[i] != nil {
			sim = CosineSimilarity(queryVec, sentVecs[i])
		}
		var vec []float32
		if i < len(sentVecs) {
			vec = sentVecs[i]
		}
		scored[i] = scoredSentence{sourceSentence: s, score: sim, vec: vec}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i].score > scored[j].score
	})
	return scored
}

// diversify orders the top relevance candidates by Maximal Marginal Relevance
// so the first answer sentences and the facts cover different sub-points
// instead of near-duplicates. It reuses selectMMR (the exponential
// near-duplicate penalty the source rerank uses, with the relevance-heavy
// embAnswerMMRLambda) by presenting each sentence as a ScoredResult keyed by
// its index. scored[0] seeds the selection, the rest must be sorted by score desc.
// Sentences without embeddings fall back to plain score order.
func diversify(scored []scoredSentence, maxFacts int) []scoredSentence {
	n := min(len(scored), embAnswerMMRCandidates)
	if n <= 1 {
		return scored[:n]
	}
	items := make([]ScoredResult, n)
	embs := make(map[string][]float32, n)
	for i := 0; i < n; i++ {
		key := strconv.Itoa(i)
		items[i] = ScoredResult{SearxngResult: SearxngResult{URL: key}, Score: scored[i].score}
		if len(scored[i].vec) > 0 {
			embs[key] = scored[i].vec
		}
	}
	// Select n-1 so SelectMMR does not take its "nothing to trim" shortcut;
	// the one left over cannot be among the top picks anyway.
	picked := selectMMR(items, embs, min(max(2*maxFacts, embAnswerTopK), n-1), embAnswerMMRLambda)
	out := make([]scoredSentence, 0, len(picked))
	for _, p := range picked {
		i, _ := strconv.Atoi(p.URL)
		out = append(out, scored[i])
	}
	return out
}

// dependentOpenerRe matches sentences that lean on a sentence we did not
// select ("For example, if a dependency was removed…", "It records the
// expected hashes…"). They can follow the lead but cannot be it: read first
// they have no antecedent and cover no point of their own.
var dependentOpenerRe = regexp.MustCompile(`(?i)^(?:for (?:example|instance)|e\.g\.|however|moreover|furthermore|additionally|in addition|also|thus|therefore|then|this|that|these|those|it|they|its|their|he|she|например|это|этот|эта|эти|он|она|оно|они|так|также|поэтому|однако)(?:[\s,]|$)`)

// takKakPrefixRe matches the "так как" lead words with any whitespace run
// between them ("Так  как", "Так\tкак", …).
var takKakPrefixRe = regexp.MustCompile(`(?i)^так\s+как`)

// takKakRazRe matches "раз" only as a whole word, so words such as
// "разработка" or "разные" do not count as the dependent "раз и" lead.
var takKakRazRe = regexp.MustCompile(`(?i)^раз(?:[\s,.!?-]|$)`)

// isDependentOpener reports whether text starts with a dependent opener. The
// regexp matches a bare "так" ("Так он ..."), but "Так как ..." is a bare
// subordinating conjunction, not a leaning opener — handle the exception in
// code because Go's RE2 has no lookahead. "Так как раз и …" ("precisely") is
// not self-contained either, so "раз" after "как" is excluded.
func isDependentOpener(text string) bool {
	trimmed := strings.TrimLeft(text, " ")
	if m := takKakPrefixRe.FindString(trimmed); m != "" {
		rest := trimmed[len(m):]
		if rest != "" && (rest[0] == ' ' || rest[0] == ',') {
			restTrimmed := strings.TrimLeft(rest, " ")
			if !takKakRazRe.MatchString(restTrimmed) {
				return false
			}
		}
	}
	return dependentOpenerRe.MatchString(text)
}

// pinLead returns scored with the single most query-relevant self-contained
// sentence moved to index 0, which is where the MMR selection seeds. scored
// must be sorted by score desc; the lead is searched in the MMR window only.
// With no self-contained candidate the order is unchanged.
func pinLead(scored []scoredSentence) []scoredSentence {
	for i := 0; i < min(len(scored), embAnswerMMRCandidates); i++ {
		if isDependentOpener(scored[i].text) {
			continue
		}
		if i == 0 {
			return scored
		}
		out := make([]scoredSentence, 0, len(scored))
		out = append(out, scored[i])
		out = append(out, scored[:i]...)
		return append(out, scored[i+1:]...)
	}
	return scored
}

func buildAnswerFromSentences(query string, scored []scoredSentence, results []SearxngResult, maxFacts int) SmartSearchOutput {
	if len(scored) == 0 {
		return SmartSearchOutput{
			Query:  query,
			Answer: "No relevant content found in search results.",
		}
	}

	candidates := diversify(pinLead(scored), maxFacts)
	seen := make(map[string]bool)
	perSrc := make(map[int]int)
	var top []scoredSentence
	for _, s := range candidates {
		key := strings.ToLower(s.text)
		if seen[key] || perSrc[s.sourceIdx] >= embAnswerMaxPerSrc {
			continue
		}
		seen[key] = true
		perSrc[s.sourceIdx]++
		top = append(top, s)
		if len(top) >= maxFacts {
			break
		}
	}
	// If the per-source cap starved the list (few distinct sources), relax it —
	// a homogeneous bundle beats a short one.
	for _, s := range scored {
		if len(top) >= maxFacts {
			break
		}
		key := strings.ToLower(s.text)
		if seen[key] {
			continue
		}
		seen[key] = true
		top = append(top, s)
	}

	var answerParts []string
	for i, s := range top {
		if i >= embAnswerTopK {
			break
		}
		answerParts = append(answerParts, s.text)
	}
	answer := strings.Join(answerParts, " ")

	var facts []FactItem
	for _, s := range top {
		facts = append(facts, FactItem{
			Point:   s.text,
			Sources: []int{s.sourceIdx + 1},
		})
	}

	var sources []SourceItem
	for i, r := range results {
		sources = append(sources, SourceItem{
			Index: i + 1,
			Title: r.Title,
			URL:   r.URL,
		})
	}

	return SmartSearchOutput{
		Query:   query,
		Answer:  answer,
		Facts:   facts,
		Sources: sources,
	}
}
