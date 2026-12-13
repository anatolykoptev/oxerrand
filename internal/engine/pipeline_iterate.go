package engine

// Iterative deep research: one bounded extra collection pass driven by what
// the first pass actually surfaced — the LDR/Perplexity retrieve → assess →
// re-retrieve loop, implemented deterministically (no LLM) so it composes
// with RESEARCH_DISABLE_LLM.

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/anatolykoptev/go-engine/queryclass"
)

const (
	// deepIterateMaxQueries caps follow-up queries so the second collect stays
	// a sweep, not a second full pipeline.
	deepIterateMaxQueries = 3
	// deepIterateMinRemaining skips the second pass when less than this is left
	// until the pipeline deadline — the round needs its own collect (~3-8s)
	// plus enough slack for fetch + CE + answer afterwards.
	deepIterateMinRemaining = 25 * time.Second
	// aspectSnippetChars caps per-doc text used for mining — the leading snippet
	// carries the abstract-level signal; tail boilerplate would only add noise.
	aspectSnippetChars = 400
	// aspectMinDF requires a term to appear in at least this many distinct top
	// results — a shared-aspect signal, not one source's vocabulary quirk.
	aspectMinDF = 2
	// minAspectTokenLen is in RUNES, not bytes — Cyrillic letters are 2 bytes
	// each, so a byte-length check lets 2-3-letter RU junk ("что", "как")
	// through the filter.
	minAspectTokenLen = 4
	// iterateSaturatedCE: when the first pass's top-1 CE score is at least this
	// and the pool is already full, a second pass adds ~0 new top URLs
	// (observed in prod) — effort skips instead of burning a collect.
	iterateSaturatedCE = 0.5
	// thinAspectPool bounds df<aspectMinDF candidates fed to jeff alongside the
	// covered pool — the under-covered tail (gap aspects) the union scoring
	// can pick over another covered-variation probe.
	thinAspectPool = jeffCandidatePool
)

// iterateCollect runs one extra collection round for depth=deep. It mines
// follow-up queries from the first pass's top results, runs a bounded Collect,
// appends fresh results to s.merged, and re-runs dedup + rerank so the new
// sources compete fairly in the fused ranking. Called between the first
// rerank and topRelevant so a weak first pass can still be rescued.
//
// Skipped entirely for fact lookups (effort scales with complexity) and when
// the deadline budget is tight. Collect runs its searxng fan-out over all
// follow-ups but the direct legs only take queries[0] — the highest-scored
// aspect lands first by construction.
func (s *pipelineState) iterateCollect(ctx context.Context, query string) {
	if rem := time.Until(s.deadline); rem < deepIterateMinRemaining {
		slog.Info("pipeline: iterate skipped", "reason", "budget", "remaining", rem)
		IncrResearchIterate("skip_budget")
		return
	}
	if queryclass.DetectFormat(query) == queryclass.FormatFact {
		slog.Info("pipeline: iterate skipped", "reason", "fact_query")
		IncrResearchIterate("skip_fact_query")
		return
	}
	if s.iterateSaturated() {
		// Saturation IS a coverage claim — mine the covered aspects so the
		// output's learnings surface still says what the corpus established.
		s.coveredAspects = mineAspectPhrases(query, s.top, jeffCandidatePool)
		slog.Info("pipeline: iterate skipped", "reason", "saturated",
			"top_ce", s.scored[0].CEScore, "top_size", len(s.top))
		IncrResearchIterate("skip_saturated")
		return
	}
	followUps := s.deriveFollowUpQueries(ctx, query)
	if len(followUps) == 0 {
		slog.Info("pipeline: iterate skipped", "reason", "no_followups")
		IncrResearchIterate("no_followups")
		return
	}
	s.iteratedQueries = make([]string, 0, len(followUps))
	for _, f := range followUps {
		s.iteratedQueries = append(s.iteratedQueries, f.Query)
	}
	t := time.Now()
	extra, err := Collect(ctx, followUps[0].Query, s.lang, CollectOpts{
		Queries:   followUps,
		TimeRange: s.opts.TimeRange,
		Caller:    CallerResearch,
	})
	s.timings.Iterate = time.Since(t)
	if err != nil {
		slog.Info("pipeline: iterate collect failed", "error", err, "elapsed", s.timings.Iterate)
		IncrResearchIterate("error")
		return
	}
	if len(extra) == 0 {
		slog.Info("pipeline: iterate skipped", "reason", "empty_collect", "elapsed", s.timings.Iterate)
		IncrResearchIterate("empty_collect")
		return
	}
	preURLs := urlSet(s.top)
	s.merged = append(s.merged, extra...)
	s.dedup()
	s.rerank(ctx, query)
	newURLs := 0
	for _, r := range s.top {
		if !preURLs[r.URL] {
			newURLs++
		}
	}
	slog.Info("pipeline: iterate collect",
		"queries", s.iteratedQueries,
		"direct_query", followUps[0].Query,
		"new_raw", len(extra), "new_top_urls", newURLs,
		"elapsed", s.timings.Iterate)
	IncrResearchIterate("ran")
	ObserveResearchIterateNewURLs(newURLs)
}

// iterateSaturated reports whether the first pass already filled the result
// pool with strongly relevant hits — measured second-pass yield on such
// queries was ~0 new top URLs in prod, so the extra collect is skipped.
// Conservative: requires a CE-reranked top-1 (no CE → not saturated → the
// pass still runs and may rescue a weak pool).
func (s *pipelineState) iterateSaturated() bool {
	if len(s.top) < s.maxFetchURLs || len(s.scored) == 0 {
		return false
	}
	return s.scored[0].Reranked && s.scored[0].CEScore >= iterateSaturatedCE
}

func urlSet(rs []SearxngResult) map[string]bool {
	out := make(map[string]bool, len(rs))
	for _, r := range rs {
		out[r.URL] = true
	}
	return out
}

// deriveFollowUpQueries builds ≤ deepIterateMaxQueries follow-up queries:
// per-side splits for "X vs Y" comparisons, plus aspect phrases mined from
// the top results — bigrams first (more specific), then unigrams, each
// requiring df≥aspectMinDF across distinct sources and absent from the query.
// When jeff is configured the candidate pool is scored semantically; on any
// jeff failure the deterministic df order is used unchanged.
// Duplicates of queries already in opts.Queries are skipped.
func (s *pipelineState) deriveFollowUpQueries(ctx context.Context, query string) []SearchQuery {
	seen := map[string]bool{strings.ToLower(query): true}
	for _, q := range s.opts.Queries {
		seen[strings.ToLower(q.Query)] = true
	}
	var out []SearchQuery
	add := func(q string) {
		if lq := strings.ToLower(strings.TrimSpace(q)); lq != "" && !seen[lq] && len(out) < deepIterateMaxQueries {
			seen[lq] = true
			out = append(out, SearchQuery{Query: q})
		}
	}
	if queryclass.DetectFormat(query) == queryclass.FormatComparison {
		for _, side := range comparisonSides(query) {
			add(side)
		}
	}
	uni, bi := collectAspectStats(query, s.top)
	covered := selectCoveredAspects(uni, bi, jeffCandidatePool)
	s.coveredAspects = covered
	// Gap pool: df-thin aspects the corpus mentions without covering. Jeff
	// arbitrates the union semantically — a thin winner replaces what would
	// otherwise be another covered-variation probe. Without jeff the covered-
	// first order keeps the deterministic pick unchanged.
	dfAspects := make([]string, 0, len(covered)+thinAspectPool)
	dfAspects = append(dfAspects, covered...)
	dfAspects = append(dfAspects, selectThinAspects(uni, covered, thinAspectPool)...)
	aspects := dfAspects
	if kept, ok := s.jeffFilterAspects(ctx, aspects); ok {
		aspects = kept
		if len(aspects) == 0 && len(dfAspects) > 0 {
			// Jeff answered but nothing stood out semantically — softmax spread
			// means "can't discriminate", not "all junk". Keep one df probe
			// rather than dropping the round entirely (pre-jeff behavior).
			aspects = dfAspects[:1]
			slog.Info("pipeline: iterate jeff kept none — using df top-1",
				"aspect", aspects[0])
		}
	}
	for _, phrase := range aspects {
		add(query + " " + phrase)
	}
	return out
}

// comparisonSides splits "X vs Y" (also "versus" / "или") queries into the
// compared sides; a deep pass covers each side better with per-side queries.
func comparisonSides(query string) []string {
	for _, sep := range []string{" vs ", " versus ", " или "} {
		if parts := strings.SplitN(strings.ToLower(query), sep, 2); len(parts) == 2 {
			var sides []string
			for _, p := range parts {
				if p = strings.TrimSpace(p); p != "" {
					sides = append(sides, p)
				}
			}
			return sides
		}
	}
	return nil
}

// iterateStopwordsFile is the JSON shape of configs/iterate-stopwords.json:
// standard stopwords-iso lists (en/ru) plus project-observed boilerplate
// (junk_en/junk_ru) that hits df≥2 on SERPs without naming a real aspect.
type iterateStopwordsFile struct {
	EN     []string `json:"en"`
	RU     []string `json:"ru"`
	JunkEN []string `json:"junk_en"`
	JunkRU []string `json:"junk_ru"`
}

var (
	iterateStopwordsOnce sync.Once
	iterateStopwords     map[string]bool
)

// getIterateStopwords lazily loads the stopword set once. Source of truth in
// prod is configs/iterate-stopwords.json (StopwordsPath); on missing/invalid
// file the compact built-in list below is used so mining never dies on a
// missing mount.
func getIterateStopwords() map[string]bool {
	iterateStopwordsOnce.Do(func() {
		iterateStopwords = fallbackIterateStopwords
		path := cfg.StopwordsPath
		if path == "" {
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			slog.Warn("iterate stopwords unreadable — using built-in list", "path", path, "error", err)
			return
		}
		m := parseIterateStopwords(data)
		if len(m) == 0 {
			slog.Warn("iterate stopwords JSON invalid/empty — using built-in list", "path", path)
			return
		}
		iterateStopwords = m
		slog.Info("iterate stopwords loaded", "path", path, "words", len(m))
	})
	return iterateStopwords
}

// parseIterateStopwords flattens the JSON lists into one lowercase lookup set.
// Returns nil on unparseable input or an all-empty file.
func parseIterateStopwords(data []byte) map[string]bool {
	var f iterateStopwordsFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil
	}
	m := map[string]bool{}
	for _, list := range [][]string{f.EN, f.RU, f.JunkEN, f.JunkRU} {
		for _, w := range list {
			if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
				m[w] = true
			}
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// fallbackIterateStopwords is the embedded safety net when no JSON is
// configured — covers the highest-frequency function words and the junk
// aspects actually observed in prod. The full list lives in
// configs/iterate-stopwords.json.
var fallbackIterateStopwords = map[string]bool{
	"with": true, "from": true, "that": true, "this": true, "your": true,
	"have": true, "will": true, "they": true, "them": true, "their": true,
	"what": true, "when": true, "where": true, "which": true, "about": true,
	"there": true, "these": true, "those": true, "also": true, "more": true,
	"most": true, "some": true, "such": true, "each": true, "into": true,
	"only": true, "very": true, "just": true, "like": true, "using": true,
	"used": true, "does": true, "here": true, "need": true, "between": true,
	"through": true, "should": true, "would": true, "could": true,
	"guide": true, "tutorial": true, "example": true, "examples": true,
	"complete": true, "full": true, "step": true, "learn": true,
	"introduction": true, "overview": true, "explained": true,
	"open": true, "free": true, "latest": true, "news": true,
	"update": true, "updates": true, "article": true, "articles": true,
	"page": true, "pages": true, "site": true, "website": true,
	"online": true, "read": true, "click": true, "share": true,
	"version": true, "versions": true, "related": true, "today": true,
	"этот": true, "эта": true, "эти": true, "этой": true, "этого": true,
	"когда": true, "если": true, "также": true, "можно": true,
	"нужно": true, "свой": true, "свои": true, "один": true, "одна": true,
	"который": true, "которая": true, "которые": true, "которого": true,
	"работает": true, "является": true, "позволяет": true, "может": true,
	"будет": true, "быть": true, "только": true, "после": true,
	"очень": true, "просто": true, "именно": true, "всегда": true,
	"каждый": true, "такой": true, "такая": true, "весь": true,
	"сейчас": true, "тогда": true, "теперь": true, "потом": true,
	"лучше": true, "новый": true, "новая": true, "году": true,
	"конечно": true, "вообще": true, "вроде": true, "точно": true,
	"примерно": true, "обычно": true, "сразу": true, "снова": true,
	"всего": true, "почему": true, "какой": true, "какая": true,
}

// aspectTokenOK filters tokens for aspect mining: ≥ minAspectTokenLen RUNES
// (byte length lets 2-3-letter RU junk through), not a query term, not a
// stopword, not a pure number ≥4 digits (years like "2026" are boilerplate —
// short or mixed codes like "s3"/"gpt4" still pass).
func aspectTokenOK(w string, queryTerms map[string]bool) bool {
	if utf8.RuneCountInString(w) < minAspectTokenLen || queryTerms[w] || getIterateStopwords()[w] {
		return false
	}
	for _, r := range w {
		if !unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// aspectStat tracks one mined phrase: document frequency across the top
// results plus first-seen position for deterministic ordering.
type aspectStat struct {
	phrase string
	df     int
	first  int
}

// mineAspectPhrases returns the top-N covered aspect phrases from the first
// pass's top results — thin wrapper over collectAspectStats +
// selectCoveredAspects kept for tests and narrow call sites.
func mineAspectPhrases(query string, top []SearxngResult, maxTerms int) []string {
	if len(top) == 0 {
		return nil
	}
	uni, bi := collectAspectStats(query, top)
	return selectCoveredAspects(uni, bi, maxTerms)
}

// selectCoveredAspects picks the df-dominant phrases from precomputed stats —
// the aspects the corpus already covers (the learnings accumulator content).
// Bigrams (adjacent filtered-token pairs, df≥aspectMinDF) rank before
// unigrams — "vector database" is a sharper follow-up than "database".
// Words covered by a selected bigram are skipped in the unigram pass so the
// emitted set doesn't degenerate into "q vector database" + "q vector" +
// "q database".
func selectCoveredAspects(uni, bi map[string]*aspectStat, maxTerms int) []string {
	uniSorted, biSorted := sortAspectStats(uni), sortAspectStats(bi)
	terms := make([]string, 0, maxTerms)
	covered := map[string]bool{}
	for _, st := range biSorted {
		if len(terms) >= maxTerms {
			break
		}
		terms = append(terms, st.phrase)
		for _, w := range strings.Fields(st.phrase) {
			covered[w] = true
		}
	}
	for _, st := range uniSorted {
		if len(terms) >= maxTerms {
			break
		}
		if covered[st.phrase] {
			continue
		}
		terms = append(terms, st.phrase)
	}
	return terms
}

// selectThinAspects returns under-covered candidates: phrases with
// df<aspectMinDF — mentioned by the corpus but not yet an established
// aspect. Words inside a covered phrase are excluded so the thin pool
// doesn't re-propose a covered facet's parts. Ordering is first-seen —
// df carries no signal here.
func selectThinAspects(uni map[string]*aspectStat, covered []string, maxTerms int) []string {
	exclude := make(map[string]bool, len(covered)*2)
	for _, p := range covered {
		for _, w := range strings.Fields(p) {
			exclude[w] = true
		}
	}
	thin := make([]*aspectStat, 0, len(uni))
	for _, st := range uni {
		if st.df < aspectMinDF && !exclude[st.phrase] {
			thin = append(thin, st)
		}
	}
	sort.Slice(thin, func(i, j int) bool { return thin[i].first < thin[j].first })
	out := make([]string, 0, min(maxTerms, len(thin)))
	for _, st := range thin {
		if len(out) >= maxTerms {
			break
		}
		out = append(out, st.phrase)
	}
	return out
}

// sortAspectStats orders stats by df desc, then first-seen position — the
// deterministic pick order for follow-ups.
func sortAspectStats(stats map[string]*aspectStat) []*aspectStat {
	out := make([]*aspectStat, 0, len(stats))
	for _, st := range stats {
		if st.df >= aspectMinDF {
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].df > out[j].df ||
			(out[i].df == out[j].df && out[i].first < out[j].first)
	})
	return out
}

// collectAspectStats counts per-phrase document frequency over the top
// results' title + leading snippet, via mineDocAspects per document.
func collectAspectStats(query string, top []SearxngResult) (uni, bi map[string]*aspectStat) {
	queryTerms := map[string]bool{}
	for _, t := range extractTerms(query) {
		queryTerms[t] = true
	}
	uni = map[string]*aspectStat{}
	bi = map[string]*aspectStat{}
	for _, r := range top {
		mineDocAspects(r, queryTerms, uni, bi)
	}
	return uni, bi
}

// mineDocAspects counts each surviving token once (unigrams) and each
// adjacent filtered-token pair once (bigrams) for a single document —
// repetition inside one page must not inflate the shared-aspect signal.
// Bigrams use real adjacency only: a dropped stopword resets `prev`, so it
// cannot synthesize a fake phrase.
func mineDocAspects(r SearxngResult, queryTerms map[string]bool, uni, bi map[string]*aspectStat) {
	text := cleanAspectText(r.Title + " " + r.Content)
	if len(text) > aspectSnippetChars {
		text = text[:aspectSnippetChars]
	}
	seenUni, seenBi := map[string]bool{}, map[string]bool{}
	prev := ""
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if !aspectTokenOK(w, queryTerms) {
			prev = "" // break adjacency — no synthetic bigrams
			continue
		}
		if !seenUni[w] {
			seenUni[w] = true
			bumpAspect(uni, w)
		}
		if prev != "" {
			bg := prev + " " + w
			if !seenBi[bg] {
				seenBi[bg] = true
				bumpAspect(bi, bg)
			}
		}
		prev = w
	}
}

// Search snippets arrive with raw HTML markup (searxng highlight tags like
// <strong>, entities like &nbsp;). Strip them before tokenizing — otherwise
// tag/entity names ("strong", "nbsp", "amp") hit df≥2 and become fake aspects.
var (
	aspectHTMLTagRe    = regexp.MustCompile(`<[^>]*>`)
	aspectHTMLEntityRe = regexp.MustCompile(`&(?:#\d{1,6}|\w{1,12});`)
)

func cleanAspectText(text string) string {
	text = aspectHTMLTagRe.ReplaceAllString(text, " ")
	return aspectHTMLEntityRe.ReplaceAllString(text, " ")
}

// bumpAspect increments a phrase's document frequency, recording first-seen
// position for deterministic ordering.
func bumpAspect(m map[string]*aspectStat, phrase string) {
	st := m[phrase]
	if st == nil {
		st = &aspectStat{phrase: phrase, first: len(m)}
		m[phrase] = st
	}
	st.df++
}
