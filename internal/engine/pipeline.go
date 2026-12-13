package engine

// Package engine — search pipeline orchestrator.
//
// Stages live in focused files:
//   pipeline_state.go    — pipelineState + stage methods (collect/dedup/rerank/fetch/etc.)
//   pipeline_sources.go  — Collect + SearXNG helpers
//   pipeline_dedup.go    — dedup + filter + fetch-size limits
//   pipeline_rerank.go   — cosine embedAndRerank + snippet cache
//   pipeline_llm.go      — runLLMSummarize
//   ce_rerank.go         — cross-encoder snippet + fulltext rerank
//   mmr.go               — SelectMMR diversity picker
//   pipeline_degrade.go  — graceful degradation bundle assembly

import (
	"context"
	"log/slog"
	"time"

	"github.com/anatolykoptev/go-engine/pipeline"
)

const (
	deepDomainMin = 3      // minimum max-per-domain for deep search mode
	depthDeep     = "deep" // depth mode: more sources + rich prompt + iterative second pass
	depthFast     = "fast" // depth mode: snippets only, no fetch
)

// SearchQuery defines one parallel search call.
type SearchQuery struct {
	Query      string
	Engines    string
	Categories string // SearXNG categories filter (e.g. "science", "it")
	// DirectForm also sends this additional query to direct scrapers.
	DirectForm bool
}

// PipelineOpts configures the reusable search pipeline.
type PipelineOpts struct {
	Queries        []SearchQuery          // parallel SearXNG queries
	Language       string                 // language code ("all" default)
	TimeRange      string                 // time filter
	Instruction    string                 // LLM system instruction
	Depth          string                 // "fast" (snippets only), "" default, "deep" (more sources + rich prompt)
	MaxPerDomain   int                    // dedupByDomain limit (0 = no limit)
	ContentLimit   int                    // max chars per page (0 = maxContentChars)
	MinScore       float64                // filterByScore threshold (0 = no filter)
	MinKeep        int                    // filterByScore min keep
	URLRewriter    func(string) string    // optional URL rewriter (e.g. GitHub blob→raw)
	ExtraResults   []SearxngResult        // pre-fetched results merged before dedup (e.g. direct API calls)
	LateExtra      <-chan []SearxngResult // best-effort supplement delivered asynchronously; merged only within LateExtraWait of collect start, else dropped (never gates the pipeline)
	LateExtraWait  time.Duration          // wait window for LateExtra (0 → defaultLateExtraWait)
	IncludeMedia   bool                   // when true, skip the ResearchDomainBlacklist (IMDB/Instagram/etc.)
	BoardDiscovery bool                   // when true, relax per-domain dedup cap so many results from the same ATS board host survive (e.g. jobs.lever.co/<org>). Scoped to board/job discovery queries; normal queries leave this false.
}

// RunSearchPipeline executes the full search→merge→dedup→fetch→summarize pipeline.
// Returns SmartSearchOutput for summary mode, or formats raw content for raw mode.
func RunSearchPipeline(ctx context.Context, query string, opts PipelineOpts) (out SmartSearchOutput, err error) {
	_ = TrackOperation(ctx, "pipeline:"+query, func(ctx context.Context) error {
		out, err = runSearchPipeline(ctx, query, opts)
		return err
	})
	if err == nil {
		IncrResearchAnswers()
		if len(out.Sources) < 2 {
			IncrResearchLowSources()
		}
	}
	return
}

// runSearchPipeline is the thin orchestrator. Each meaningful step is a method
// on pipelineState; this function just chains them with depth-specific
// early-returns (fast / medium / raw / skip-LLM / default / deep).
func runSearchPipeline(ctx context.Context, query string, opts PipelineOpts) (SmartSearchOutput, error) {
	s := newPipelineState(opts)
	s.setDeadline(ctx)

	empty, blocked, err := s.collect(ctx, query)
	if err != nil {
		return SmartSearchOutput{}, err
	}
	if blocked {
		// All direct scraper legs were blocked (censorship / DC-IP). Degrade gracefully
		// instead of surfacing a hard tool error — mirrors raw_web_search's Degraded=true
		// path. No source documents to include in the bundle (they were all blocked).
		IncrResearchDegradedBundle(DegradeReasonSourcesFailed)
		slog.Warn("pipeline: all scraper legs blocked — degrading to empty bundle",
			slog.String("query", query),
			slog.String("reason", DegradeReasonSourcesFailed),
		)
		return buildDegradedBundle(query, nil, DegradeReasonSourcesFailed), nil
	}
	if empty {
		return SmartSearchOutput{Query: query, Answer: "No search results found."}, nil
	}

	s.dedup()
	s.rerank(ctx, query)

	// Iterative deep: one bounded extra collection pass driven by the first
	// pass's top results (deterministic follow-ups — no LLM). Runs before the
	// relevance floor so a weak first pass can still be rescued; skipped
	// entirely for fast/medium and when the deadline budget is tight.
	if s.opts.Depth == depthDeep {
		s.iterateCollect(ctx, query)
	}

	// Relevance floor: if the top-1 score is below the configured minimum (or
	// the CE scored everything ≤ 0), the pipeline would normally discard all
	// gathered docs and return a useless sentinel. Instead, degrade gracefully:
	// assemble the pre-filter ranked docs into a raw markdown bundle so the
	// calling agent never loses the gathered research.
	//
	// The degraded path uses s.scored (docs with CE scores attached) before
	// require_positive_ce discards them — we deliberately bypass that gate
	// here. Callers can inspect LLMSkipped=true + DegradeReason to distinguish
	// a degraded bundle from a synthesized answer.
	if !s.topRelevant() {
		var topScore, topCosine, topCE float32
		if len(s.scored) > 0 {
			topScore = s.scored[0].Score
			topCosine = s.scored[0].CosineScore
			topCE = s.scored[0].CEScore
		}
		reason := "below_min_score"
		if cfg.RequirePositiveCE && topCE <= 0 {
			reason = "negative_ce"
		}
		IncrResearchNoRelevant(reason)
		IncrResearchDegradedBundle(reason)
		slog.Info("pipeline: no relevant results — degrading to raw bundle",
			slog.String("reason", reason),
			slog.Float64("top_score", float64(topScore)),
			slog.Float64("top_cosine", float64(topCosine)),
			slog.Float64("top_ce", float64(topCE)),
			slog.Float64("min_score", float64(cfg.MinTopScore)),
			slog.Bool("require_positive_ce", cfg.RequirePositiveCE),
			slog.Int("scored_docs", len(s.scored)),
		)
		// Use pre-filter ranked docs (s.scored converted back to SearxngResult)
		// so the bundle contains the actual gathered research, not nothing.
		preFilterDocs := topFromScored(s.scored)
		return s.withLearnings(buildDegradedBundle(query, preFilterDocs, "rerank_scored_zero")), nil
	}

	if out, done := s.maybeReturnEarly(ctx, query); done {
		return out, nil
	}

	s.resolveTier()

	// Operator-disabled LLM (RESEARCH_DISABLE_LLM): run the full collection
	// and answer deterministically — the consumer is a downstream LLM agent,
	// so a server-side synthesized summary only burns the per-attempt chain
	// budget. Bypasses maybeSkipLLM so output is uniform regardless of the
	// score distribution.
	if cfg.ResearchDisableLLM {
		return s.withLearnings(s.answerWithoutLLM(ctx, query)), nil
	}

	if out, done := s.maybeSkipLLM(ctx, query); done {
		return s.withLearnings(out), nil
	}

	s.fetchContents(ctx, query)
	s.ceRerankFulltext(ctx, query)

	out, err := s.runLLM(ctx, query)
	return s.withLearnings(out), err
}

// maybeReturnEarly handles the depth modes that don't need tier resolution:
// fast (snippets only) and medium (fetch + embedding answer).
// Returns (output, true) when early return is taken; (_, false) otherwise.
func (s *pipelineState) maybeReturnEarly(ctx context.Context, query string) (SmartSearchOutput, bool) {
	if s.opts.Depth == depthFast {
		slog.Info("pipeline: timing", "depth", "fast",
			"search", s.timings.Search, "rerank", s.timings.Rerank,
			"ce_snippets", s.timings.CESnippets, "results", len(s.top))
		return buildRawOutput(query, s.top, nil, s.contentLimit), true
	}
	if s.opts.Depth == "medium" {
		return s.mediumDepthAnswer(ctx, query), true
	}
	return SmartSearchOutput{}, false
}

// mediumDepthAnswer fetches top URLs within a 10s budget and builds a
// deterministic embedding-based answer without LLM.
func (s *pipelineState) mediumDepthAnswer(ctx context.Context, query string) SmartSearchOutput {
	tFetch := time.Now()
	fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	contents := fetchPageContentsForQuery(fetchCtx, query, s.top, s.opts)
	cancel()
	tFetchDone := time.Now()
	result := BuildEmbeddingAnswer(ctx, query, s.top, s.answerContents(contents))
	slog.Info("pipeline: timing", "depth", "medium",
		"search", s.timings.Search, "rerank", s.timings.Rerank,
		"ce_snippets", s.timings.CESnippets,
		"fetch", tFetchDone.Sub(tFetch),
		"embed_answer", time.Since(tFetchDone),
		"total", time.Since(s.t0),
		"results", len(s.top))
	return result
}

// maybeSkipLLM checks the skip-gate. On skip, runs a fetch + embedding answer
// (no LLM call) and returns (output, true). Otherwise returns (_, false).
func (s *pipelineState) maybeSkipLLM(ctx context.Context, query string) (SmartSearchOutput, bool) {
	if !s.shouldSkipLLM() {
		return SmartSearchOutput{}, false
	}
	reason := s.skipDecision.Reason
	if s.opts.Depth == "deep" {
		reason = "deep-high-confidence"
	}
	slog.Info("pipeline: skipping LLM",
		slog.String("reason", reason),
		slog.Float64("top_score", float64(s.scored[0].Score)),
		slog.String("tier", s.tier.Name),
	)
	tFetch := time.Now()
	contents := fetchPageContentsForQuery(ctx, query, s.top, s.opts)
	slog.Info("pipeline: timing", "depth", s.opts.Depth,
		"search", s.timings.Search, "rerank", s.timings.Rerank,
		"ce_snippets", s.timings.CESnippets,
		"fetch", time.Since(tFetch), "llm", "skipped",
		"results", len(s.top))
	return BuildEmbeddingAnswer(ctx, query, s.top, s.answerContents(contents)), true
}

// answerWithoutLLM produces the deterministic embedding answer in place of
// runLLM when cfg.ResearchDisableLLM is set: same collection quality (fetch +
// CE fulltext), zero LLM latency. The output is a normal answer — LLMSkipped
// stays false and DegradeReason empty — so it remains cacheable like the
// medium-depth path.
func (s *pipelineState) answerWithoutLLM(ctx context.Context, query string) SmartSearchOutput {
	s.fetchContents(ctx, query)
	return s.extractiveAnswer(ctx, query)
}

// extractiveAnswer is the post-fetch half of answerWithoutLLM: passage CE
// (forced on in extractive mode), off-topic page filter, embedding answer.
func (s *pipelineState) extractiveAnswer(ctx context.Context, query string) SmartSearchOutput {
	s.ceRerankFulltext(ctx, query)
	sources := s.onTopicSources()
	t := time.Now()
	out := BuildEmbeddingAnswer(ctx, query, sources, s.answerContents(s.contents))
	fields := []any{
		"depth", s.opts.Depth, "tier", s.tier.Name,
		"search", s.timings.Search, "rerank", s.timings.Rerank,
		"ce_snippets", s.timings.CESnippets, "iterate", s.timings.Iterate,
		"fetch", s.timings.Fetch, "ce_fulltext", s.timings.CEFulltext,
		"embed_answer", time.Since(t), "llm", "disabled",
		"total", time.Since(s.t0), "results", len(s.top),
	}
	// Mirror runLLM's empty-answer guard: an empty result set (e.g. the domain
	// blacklist dropped every source) must surface a flagged bundle, never a
	// silent empty Answer field.
	if out.Answer == "" {
		slog.Info("pipeline: timing", append(fields, "llm_outcome", "degraded_empty")...)
		IncrResearchDegradedBundle("llm_empty")
		return buildDegradedBundle(query, s.top, "llm_empty")
	}
	slog.Info("pipeline: timing", fields...)
	return out
}

// runLLM executes the final LLM summarization stage and emits the full
// pipeline-timing log.
//
// On full LLM-chain failure (primary + all fallback models exhausted), the
// pipeline degrades to a raw markdown bundle from the already-fetched
// sources. The returned SearchOutput has LLMSkipped=true so the caller
// can surface the degraded state (and skip cache write, see
// handleSmartSearch).
//
// When the LLM chain returns an empty answer without an error (e.g. a
// reasoning model that burns its budget on chain-of-thought and returns
// content=""), the same degraded bundle is returned — never an empty answer
// field.
func (s *pipelineState) runLLM(ctx context.Context, query string) (SmartSearchOutput, error) {
	t := time.Now()
	// Bound the LLM chain to the remaining pipeline budget. The per-attempt
	// timeout (15s, set via WithPerAttemptTimeout in Init) takes
	// min(15s, remaining), so late models in the chain get a shrinking
	// budget instead of a full 15s each. When the budget is exhausted,
	// context.WithTimeout cancels and the chain stops — no wasted iterations
	// on models that would get 0s anyway (issue #212).
	// Minimum 10s so a single model always gets a fair attempt.
	llmBudget := time.Until(s.deadline)
	if llmBudget < 10*time.Second {
		llmBudget = 10 * time.Second
	}
	llmCtx, cancel := context.WithTimeout(ctx, llmBudget)
	defer cancel()
	llmOut, model, err := runLLMSummarizeChain(llmCtx, query, s.opts, s.tier, s.charsPerToken, s.top, s.contents)
	s.timings.LLM = time.Since(t)
	if err != nil {
		slog.Warn("pipeline: LLM chain exhausted, degrading to raw bundle",
			slog.Any("error", err),
			slog.String("depth", s.opts.Depth),
			slog.String("tier", s.tier.Name),
			slog.Int("results", len(s.top)))
		IncrResearchLLMFallback()
		IncrResearchDegradedBundle("llm_error")
		out := buildDegradedBundle(query, s.top, "llm_unavailable")
		s.logLLMTiming("", "degraded")
		return out, nil
	}

	// Guard: LLM chain returned without error but produced an empty answer.
	// Cerebras-glm-4.7 with reasoning_effort not fully suppressed may emit
	// an empty completion; any model that returns valid JSON with answer=""
	// hits this path. Degrade to raw bundle rather than surfacing an empty
	// answer field.
	if llmOut == nil || llmOut.Answer == "" {
		slog.Warn("pipeline: LLM returned empty answer, degrading to raw bundle",
			slog.String("depth", s.opts.Depth),
			slog.String("tier", s.tier.Name),
			slog.Int("results", len(s.top)))
		IncrResearchLLMFallback()
		IncrResearchDegradedBundle("llm_empty")
		out := buildDegradedBundle(query, s.top, "llm_empty")
		s.logLLMTiming(model, "degraded_empty")
		return out, nil
	}

	s.logLLMTiming(model, "")
	return pipeline.BuildSearchOutput(query, llmOut, s.top), nil
}

// logLLMTiming emits the post-LLM pipeline timing line. Either model (success)
// or outcome (e.g. "degraded") is non-empty; the other slot is omitted from
// the log fields. Extracted to avoid drift between success and degrade paths.
func (s *pipelineState) logLLMTiming(model, outcome string) {
	fields := []any{
		"depth", s.opts.Depth, "tier", s.tier.Name,
		"search", s.timings.Search, "rerank", s.timings.Rerank,
		"ce_snippets", s.timings.CESnippets, "iterate", s.timings.Iterate,
		"fetch", s.timings.Fetch, "ce_fulltext", s.timings.CEFulltext,
		"llm", s.timings.LLM,
	}
	if model != "" {
		fields = append(fields, "llm_model", model)
	}
	if outcome != "" {
		fields = append(fields, "llm_outcome", outcome)
	}
	fields = append(fields, "total", time.Since(s.t0), "results", len(s.top))
	slog.Info("pipeline: timing", fields...)
}
