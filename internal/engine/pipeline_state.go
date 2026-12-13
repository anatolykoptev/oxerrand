package engine

// pipelineState holds the working state of a single research pipeline run.
// Each stage method mutates the fields it owns; the orchestrator composes
// stages in sequence. Extracted from the former 180-LOC runSearchPipeline
// monolith so each stage has one responsibility.

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/url"
	"sort"
	"time"
)

// pipelineTimings records per-stage durations for the final timing log.
type pipelineTimings struct {
	Search     time.Duration
	Rerank     time.Duration
	CESnippets time.Duration
	Iterate    time.Duration // deep-only second collection pass (0 = skipped)
	Fetch      time.Duration
	CEFulltext time.Duration
	LLM        time.Duration
}

// pipelineState carries state across pipeline stages.
type pipelineState struct {
	t0            time.Time
	opts          PipelineOpts
	lang          string
	contentLimit  int
	charsPerToken float64
	maxDomain     int
	maxFetchURLs  int

	merged       []SearxngResult      // after fuse
	top          []SearxngResult      // after dedup + rerank + trim (set that goes to fetch/LLM)
	scored       []ScoredResult       // cosine+CE-scored candidates
	snippetEmbs  map[string][]float32 // url → embedding, for MMR + MathReranker fallback
	queryVec     []float32            // query embedding, for MathReranker fallback when CE fails
	skipDecision SkipDecision
	tier         LLMTier
	contents     map[string]string // fetched page text, url → body
	passages     map[string]string // url → top CE-scored passages (passage-CE stage)
	ceRanked     []ScoredResult    // docs after the fulltext/passage CE stage, CE-ordered (extractive off-topic filter input)

	coveredAspects  []string // df-dominant aspects the corpus already covers (deep iterate learnings)
	iteratedQueries []string // follow-up queries the iterate pass actually issued

	timings  pipelineTimings
	deadline time.Time // absolute pipeline deadline (t0 + tool timeout); used for batch budgeting
}

// newPipelineState initializes a state with derived defaults from opts.
func newPipelineState(opts PipelineOpts) *pipelineState {
	lang := opts.Language
	if lang == "" {
		lang = "all"
	}
	_, charsPerToken := resolveTokenBudget(opts)
	contentLimit := opts.ContentLimit
	if contentLimit == 0 {
		contentLimit = cfg.MaxContentChars
	}
	maxDomain, maxFetchURLs := resolveFetchLimits(opts)
	return &pipelineState{
		t0:            time.Now(),
		opts:          opts,
		lang:          lang,
		contentLimit:  contentLimit,
		charsPerToken: charsPerToken,
		maxDomain:     maxDomain,
		maxFetchURLs:  maxFetchURLs,
	}
}

const (
	defaultPipelineTimeout = 150 * time.Second // fallback deadline when ctx has none (research tool default)
	minFetchBudget         = 5 * time.Second   // minimum time fetch always gets
)

// setDeadline records the absolute pipeline deadline. Called by the
// orchestrator (runSearchPipeline) after context setup. When the context
// has no deadline (e.g. stdio MCP without tool timeout middleware),
// falls back to t0 + 150s (the research tool default).
func (s *pipelineState) setDeadline(ctx context.Context) {
	if dl, ok := ctx.Deadline(); ok {
		s.deadline = dl
		return
	}
	s.deadline = s.t0.Add(defaultPipelineTimeout)
}

// fetchBudget returns the time remaining until deadline, minus a reserve
// for post-fetch stages (CE-fulltext + LLM). The reserve ensures fetch
// doesn't consume the entire pipeline budget, leaving CE and LLM with
// zero time (the root cause of degraded deep queries under load).
// Minimum return is 5s so fetch always gets some time to work.
func (s *pipelineState) fetchBudget() time.Duration {
	remaining := time.Until(s.deadline)
	// Reserve 30s for CE-fulltext (~4s) + LLM chain (up to 26s with 15s timeout).
	// This matches the observed healthy single-query timing:
	//   fetch=10s, ce_fulltext=3.4s, llm=14s → 17.4s post-fetch.
	// 30s gives headroom for variability.
	const reserve = 30 * time.Second
	budget := remaining - reserve
	if budget < minFetchBudget {
		return minFetchBudget
	}
	return budget
}

// collect runs source collection. Returns (empty, blocked, err):
//   - (false, false, err): genuine transport/config failure — propagate as a hard error.
//   - (false, true, nil): all direct scraper legs blocked (ErrSourcesBlocked) — caller
//     should degrade gracefully, NOT hard-error. Mirrors raw_web_search's Degraded=true path.
//   - (true, false, nil): sources answered but zero results matched (genuine zero-hit).
//   - (false, false, nil): at least one result available — pipeline continues normally.
func (s *pipelineState) collect(ctx context.Context, query string) (empty bool, blocked bool, err error) {
	t := time.Now()
	extra := s.opts.ExtraResults
	// Library leg only for timeless queries — a non-empty TimeRange means the
	// caller asked for fresh material, where stored chunks may be stale.
	if lib := libraryLeg(ctx, query, s.opts); len(lib) > 0 {
		extra = append(extra, lib...)
	}
	s.merged, err = Collect(ctx, query, s.lang, CollectOpts{
		Queries:       s.opts.Queries,
		TimeRange:     s.opts.TimeRange,
		ExtraResults:  extra,
		LateExtra:     s.opts.LateExtra,
		LateExtraWait: s.opts.LateExtraWait,
		Caller:        CallerResearch,
	})
	s.timings.Search = time.Since(t)
	if err != nil {
		if errors.Is(err, ErrSourcesBlocked) {
			// All scraper legs blocked (censorship / DC-IP). Signal the caller to
			// degrade gracefully instead of surfacing a tool error.
			return false, true, nil
		}
		return false, false, err
	}
	return len(s.merged) == 0, false, nil
}

// dedup applies score filter + URL/snippet/domain dedup + pool cap. Sets s.top.
// Honors PipelineOpts.IncludeMedia: when true, the non-content domain blacklist
// is skipped so IMDB/Instagram/social results can reach CE and LLM.
func (s *pipelineState) dedup() {
	s.merged = applyScoreFilter(s.merged, s.opts)
	s.top = deduplicateAndLimitWithOpts(s.merged, s.maxDomain, s.maxFetchURLs, s.opts.IncludeMedia)
}

// topRelevant reports whether any result in the pool clears the minimum
// relevance floor. Below this the query didn't match anything in the corpus —
// return "no relevant results" instead of feeding noise to the LLM.
//
// Check is on Score (CE score after CERerankSnippets, cosine if not reranked).
// Raw cosine on multilingual-e5-large is ~0.85-0.95 for almost any natural
// language text — too noisy to be a useful gate. CE score is the real signal:
// negative for mismatches, positive for semantic relevance.
func (s *pipelineState) topRelevant() bool {
	if cfg.MinTopScore <= 0 && !cfg.RequirePositiveCE || len(s.scored) == 0 {
		return true
	}
	for _, r := range s.scored {
		score := r.Score
		if cfg.MinTopScore > 0 && score >= cfg.MinTopScore {
			return true
		}
		// When RequirePositiveCE is on AND the result is reranked, require
		// positive CE score (> 0). Unreranked results fall through — we only
		// enforce this when CE actually ran.
		if cfg.RequirePositiveCE && r.Reranked && r.CEScore > 0 {
			return true
		}
	}
	return false
}

// rerank runs cosine embedAndRerank → CE-snippets → MMR → final top-K trim.
// Populates s.scored (with CE-ordered scores) and s.top (SearxngResult view).
func (s *pipelineState) rerank(ctx context.Context, query string) {
	tStart := time.Now()
	s.scored, s.skipDecision, s.snippetEmbs, s.queryVec = embedAndRerank(ctx, query, s.top)

	tCE := time.Now()
	s.scored = CERerankSnippets(ctx, query, s.scored, s.queryVec, s.snippetEmbs)
	s.timings.CESnippets = time.Since(tCE)

	s.logRerankTop5(ctx)

	// Emit top-1 score distribution for calibration visibility.
	if len(s.scored) > 0 {
		ObserveResearchTopScores(s.scored[0].CEScore, s.scored[0].CosineScore)
	}

	if len(s.scored) > 0 && EmbedderAvailable() {
		s.scored = SelectMMR(s.scored, s.snippetEmbs, s.maxFetchURLs)
		s.top = topFromScored(s.scored)
	} else if len(s.top) > s.maxFetchURLs {
		// MMR skipped (no embedder). CE rerank may have returned the larger pool
		// (ceRerankPoolSize) — enforce maxFetchURLs manually so fetch doesn't grab
		// the whole pool.
		s.top = s.top[:s.maxFetchURLs]
	}
	s.timings.Rerank = time.Since(tStart)
}

// logRerankTop5 emits the top-5 reranked URLs for ops visibility.
func (s *pipelineState) logRerankTop5(ctx context.Context) {
	if len(s.scored) == 0 || !EmbedderAvailable() || !slog.Default().Enabled(ctx, slog.LevelInfo) {
		return
	}
	n := min(5, len(s.scored))
	for i := range n {
		slog.Info("pipeline: rerank",
			slog.Int("rank", i+1),
			slog.Float64("score", float64(s.scored[i].Score)),
			slog.Float64("cosine", float64(s.scored[i].CosineScore)),
			slog.Float64("ce", float64(s.scored[i].CEScore)),
			slog.Bool("reranked", s.scored[i].Reranked),
			slog.String("url", s.scored[i].URL),
		)
	}
}

// resolveTier picks the LLM budget tier and applies legacy-mode override.
// Records the tier metric.
func (s *pipelineState) resolveTier() {
	s.tier = ResolveTier(s.scored)
	if s.opts.Depth == "deep" {
		s.tier.UseDeepPrompt = true
	}
	if cfg.BudgetMode == "legacy" {
		s.tier = LLMTier{
			Name:          "legacy",
			InputBudget:   6000,
			MaxOutput:     4096,
			Weights:       []float64{0.30, 0.25, 0.20, 0.15, 0.10},
			UseDeepPrompt: true,
		}
	}
	IncrResearchTier(s.tier.Name, CEAvailable())
}

// shouldSkipLLM reports whether the skip-gate fires for this run. Also records
// the skip-decision metric (always — even when skip=false, for distribution).
func (s *pipelineState) shouldSkipLLM() bool {
	skip := s.skipDecision.Skip && EmbedderAvailable()
	if s.opts.Depth == "deep" {
		skip = len(s.scored) > 0 && s.scored[0].Score >= skipTopCosineDeep && EmbedderAvailable()
	}
	reason := s.skipDecision.Reason
	if s.opts.Depth == "deep" && skip {
		reason = "deep-high-confidence"
	}
	IncrResearchSkipDecision(reason, CEAvailable())
	return skip
}

// fetchContents runs the selective fetch stage. Cosine-scored split picks
// fetch-worthy URLs; fallback fetches the full top when embedder is absent.
//
// A batch-level deadline is derived from the pipeline deadline minus a
// reserve for post-fetch stages (CE-fulltext + LLM). This prevents fetch
// from consuming the entire remaining budget when downstream (ox-fetch) is
// slow — the root cause of degraded deep queries where fetch=2m26s left
// zero time for CE and LLM (issue #211).
func (s *pipelineState) fetchContents(ctx context.Context, query string) {
	t := time.Now()
	var fetchCount int

	// Derive a batch deadline so the fetch phase doesn't consume the entire
	// pipeline budget. Individual URL fetches still get FETCH_TIMEOUT (10s)
	// via their own child contexts; this bounds the BATCH as a whole.
	budget := s.fetchBudget()
	fetchCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	if EmbedderAvailable() && len(s.scored) > 0 {
		toFetch, _ := SplitByFetchWorthiness(s.scored)
		fetchCount = len(toFetch)
		s.contents = fetchPageContentsForQuery(fetchCtx, query, toFetch, s.opts)
	} else {
		fetchCount = len(s.top)
		s.contents = fetchPageContentsForQuery(fetchCtx, query, s.top, s.opts)
	}
	ObserveResearchFetchURLs(fetchCount)
	s.timings.Fetch = time.Since(t)
}

// ceRerankFulltext runs the 2nd-stage CE on fetched page content. Conditional:
// only when depth=deep, tier=uncertain, or the answer is extractive
// (RESEARCH_DISABLE_LLM): with no LLM to read whole pages, the answer is built
// from CE-focused passages whatever the tier. In deep mode, trims to
// CE_DEEP_TOP_N.
func (s *pipelineState) ceRerankFulltext(ctx context.Context, query string) {
	t := time.Now()
	defer func() { s.timings.CEFulltext = time.Since(t) }()

	extractive := cfg.ResearchDisableLLM
	if !CEAvailable() || (s.opts.Depth != "deep" && s.tier.Name != tierUncertain.Name && !extractive) || len(s.scored) <= 1 {
		IncrResearchCEFulltextTriggered("skipped")
		return
	}
	reason := "uncertain_tier"
	switch {
	case s.opts.Depth == "deep":
		reason = "deep"
	case extractive && s.tier.Name != tierUncertain.Name:
		reason = "extractive"
	}
	IncrResearchCEFulltextTriggered(reason)
	// Rebuild scored from top because SplitByFetchWorthiness may have pruned
	// some URLs; we want to rerank what the LLM actually receives.
	topScored := make([]ScoredResult, len(s.top))
	byURL := make(map[string]ScoredResult, len(s.scored))
	for _, sc := range s.scored {
		byURL[sc.URL] = sc
	}
	for i, r := range s.top {
		if sc, ok := byURL[r.URL]; ok {
			topScored[i] = sc
		} else {
			topScored[i] = ScoredResult{SearxngResult: r}
		}
	}
	if cfg.ResearchPassageCE {
		topScored, s.passages = CERerankPassages(ctx, query, topScored, s.contents, s.queryVec, s.snippetEmbs)
	} else {
		topScored = CERerankFulltext(ctx, query, topScored, s.contents, s.queryVec, s.snippetEmbs)
	}

	// Deep-mode CE-trim: concentrate LLM input on top-N by CE score, instead of
	// all fetched URLs (deep fetches 1.5× = 12 URLs; LLM signal dilutes without
	// trim). Env: CE_DEEP_TOP_N (0 = disabled).
	if s.opts.Depth == "deep" && cfg.CEDeepTopN > 0 && len(topScored) > cfg.CEDeepTopN {
		topScored = topScored[:cfg.CEDeepTopN]
	}

	s.ceRanked = topScored
	s.top = topFromScored(topScored)
}

// extractiveMinPages is the fewest pages the soft off-topic floor may leave.
// The extractive answer ranks sentences across pages and dedups near-identical
// ones, so one or two surviving pages starve it; 3 matches the diversity the
// answer needs (embAnswerTopK facts drawn from distinct pages) without
// re-admitting a long tail. Only pages at or above CEDeepFetchMin refill it.
const extractiveMinPages = 3

// ceRankScore maps a ScoredResult's CE score to its ranking value. NaN
// compares false against everything (including itself), so sorting on the raw
// score leaves the order undefined; map it to -Inf so a NaN page always
// ranks last and is never kept by a floor (only the last-resort fallback
// can keep it, when every page is NaN).
func ceRankScore(r ScoredResult) float64 {
	if math.IsNaN(float64(r.CEScore)) {
		return math.Inf(-1)
	}
	return float64(r.CEScore)
}

// onTopicSources drops pages the cross-encoder judged off-topic before the
// extractive answer reads them (a chemistry "Acid" page for an ACID-databases
// query). Two floors:
//
//   - hard: CE_DEEP_FETCH_MIN (0.20), the cut the pipeline already uses to
//     decide a page is worth reading; below it a page is dropped, except for
//     the single best-ranked page kept when no page clears this floor (below).
//   - soft: CE_OFFTOPIC_MIN (default 0.20, equal to the hard floor, so off
//     unless an operator raises it; see defaultCEOffTopicMin for the
//     calibration and why 0.35 was reverted). Below it a page is dropped unless
//     fewer than extractiveMinPages pages clear it, in which case the
//     best-scoring pages above the hard floor refill up to that count, so a
//     uniformly low-scoring niche query is not starved.
//
// It is deliberately NOT CE_DROP_COSINE_GATE: that switch only changes how
// ScoreGate combines cosine and CE for the skip/tier/fetch decisions (and so
// also LLM mode) and removes no page from the answer pool; the cosine half is
// also uninformative on e5 (0.85-0.95 for almost any text, see topRelevant).
//
// No-op without a real CE signal (passages empty: CE off or math fallback,
// whose cosine scores are not on the CE scale). The best page always survives
// so the answer is never emptied.
func (s *pipelineState) onTopicSources() []SearxngResult {
	if len(s.passages) == 0 || len(s.ceRanked) == 0 {
		return s.top
	}
	hard, soft := cfg.CEDeepFetchMin, cfg.CEOffTopicMin
	if soft < hard {
		soft = hard
	}
	ranked := make([]ScoredResult, len(s.ceRanked))
	copy(ranked, s.ceRanked)
	sort.SliceStable(ranked, func(i, j int) bool { return ceRankScore(ranked[i]) > ceRankScore(ranked[j]) })

	// reasons is the single source of truth for membership and the keep path
	// per URL ("soft", "refill", "fallback"); a URL absent from it is dropped.
	reasons := make(map[string]string, len(ranked))
	for _, r := range ranked {
		if ceRankScore(r) >= float64(soft) {
			reasons[r.URL] = "soft"
		}
	}
	for _, r := range ranked { // best-first refill, hard floor only
		if len(reasons) >= extractiveMinPages {
			break
		}
		if _, ok := reasons[r.URL]; ok {
			continue // already kept on the soft floor; do not mask its reason
		}
		if ceRankScore(r) >= float64(hard) {
			reasons[r.URL] = "refill"
		}
	}
	if len(reasons) == 0 {
		reasons[ranked[0].URL] = "fallback"
	}
	kept := make([]ScoredResult, 0, len(reasons))
	for _, r := range s.ceRanked { // original order preserved
		if _, ok := reasons[r.URL]; ok {
			kept = append(kept, r)
		}
	}
	// Per-page scores let the floor be calibrated from prod logs: host only,
	// never the full URL (paths and query strings can carry identifiers).
	for _, r := range s.ceRanked {
		reason, isKept := reasons[r.URL]
		if !isKept {
			reason = "dropped"
		}
		slog.Info("pipeline: extractive off-topic page",
			slog.String("host", hostOf(r.URL)),
			slog.Float64("ce_score", round4(r.CEScore)),
			slog.Bool("kept", isKept),
			slog.String("reason", reason),
			slog.Float64("floor", round4(soft)))
	}
	if dropped := len(s.ceRanked) - len(kept); dropped > 0 {
		slog.Info("pipeline: extractive off-topic filter",
			slog.Int("dropped", dropped), slog.Int("kept", len(kept)),
			slog.Float64("floor", float64(soft)))
	}
	return topFromScored(kept)
}

// answerContents returns the doc contents overlaid with CE-best passages:
// when the passage stage ran, the answer extracts sentences from focused
// segments rather than each page's head.
func (s *pipelineState) answerContents(contents map[string]string) map[string]string {
	if len(s.passages) == 0 {
		return contents
	}
	out := make(map[string]string, len(contents)+len(s.passages))
	for u, c := range contents {
		out[u] = c
	}
	for u, p := range s.passages {
		out[u] = p
	}
	return out
}

// withLearnings attaches the deep iterate pass's learnings (covered aspects
// + issued follow-up queries) to the output so callers can steer subsequent
// research calls toward under-covered ground. No-op for non-deep depths.
func (s *pipelineState) withLearnings(out SmartSearchOutput) SmartSearchOutput {
	out.CoveredAspects = s.coveredAspects
	out.IteratedQueries = s.iteratedQueries
	return out
}

// topFromScored converts ScoredResult slice to SearxngResult view.
func topFromScored(scored []ScoredResult) []SearxngResult {
	out := make([]SearxngResult, len(scored))
	for i, s := range scored {
		out[i] = s.SearxngResult
	}
	return out
}

// hostOf returns the hostname of rawURL for logging; "" when unparseable.
func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// round4 trims float32 noise (0.8999999761581421) from logged scores.
func round4(v float32) float64 { return math.Round(float64(v)*logScoreScale) / logScoreScale }

const logScoreScale = 1e4
