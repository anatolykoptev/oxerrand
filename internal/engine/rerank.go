package engine

import "sort"

// Rerank tuning knobs. The cosine thresholds used by the gates are read from
// cfg at runtime — see pipeline.go env loading for defaults. Only non-tunable
// structural constants remain here.
const (
	skipMinResults  = 3
	clusteredSpread = 0.05
	wideSpread      = 0.20
)

// ScoredResult is a search result with an embedding-based score.
//
// Score is the active ranking score: when a cross-encoder reranked the
// result, Score holds the CE relevance; otherwise Score equals CosineScore.
// CosineScore is always the raw cosine(query, snippet_embedding) in [0,1].
// CEScore is the cross-encoder relevance score, or 0 if unreranked.
// Reranked is true iff the cross-encoder actually ran for this result.
type ScoredResult struct {
	SearxngResult
	Score       float32
	CosineScore float32
	CEScore     float32
	Reranked    bool
}

// SkipDecision holds whether to skip LLM and why.
type SkipDecision struct {
	Skip   bool
	Reason string
}

// ScoreGate defines paired cosine and CE thresholds. In safety-net mode
// (CE_DROP_COSINE_GATE=false, default), a result passes only when BOTH
// CosineScore >= Cosine AND CEScore >= CE. In CE-only mode (DropCosineGate=
// true), only CE is checked. When Reranked=false (CE didn't run), fall
// back to cosine-only.
type ScoreGate struct {
	Cosine float32
	CE     float32
}

// Pass reports whether the result passes this gate under current config.
func (g ScoreGate) Pass(r ScoredResult) bool {
	if !r.Reranked {
		return r.CosineScore >= g.Cosine
	}
	if cfg.CEDropCosineGate {
		return r.CEScore >= g.CE
	}
	return r.CosineScore >= g.Cosine && r.CEScore >= g.CE
}

// RerankByEmbedding scores search results by cosine similarity to query embedding
// and returns them sorted by score descending. Fills CosineScore — Score is
// initially cosine; a later cross-encoder step may overwrite Score.
func RerankByEmbedding(queryVec []float32, results []SearxngResult, embeddings map[string][]float32) []ScoredResult {
	scored := make([]ScoredResult, len(results))
	for i, r := range results {
		scored[i] = ScoredResult{SearxngResult: r}
		if emb, ok := embeddings[r.URL]; ok && len(queryVec) > 0 {
			cos := (CosineSimilarity(queryVec, emb) + 1) / 2
			scored[i].Score = cos
			scored[i].CosineScore = cos
		}
	}

	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i].Score > scored[j].Score
	})
	return scored
}

// ShouldSkipLLM analyzes scored results and decides if LLM summarization can be
// skipped in favor of a deterministic embedding-based answer.
//
// The high-confidence skip gate is paired (cosine AND CE in safety-net mode).
// Low CE despite high cosine suggests weak semantic fit → LLM still runs.
// Spread/cluster heuristics continue to use the active Score (CE when
// reranked, cosine otherwise).
func ShouldSkipLLM(results []ScoredResult) SkipDecision {
	if len(results) < skipMinResults {
		return SkipDecision{Skip: true, Reason: "too-few"}
	}

	skipGate := ScoreGate{
		Cosine: cfg.CosineSkipThreshold,
		CE:     cfg.CESkipThreshold,
	}
	if skipGate.Pass(results[0]) {
		return SkipDecision{Skip: true, Reason: "high-confidence"}
	}

	topScore := results[0].Score
	botScore := results[len(results)-1].Score
	spread := topScore - botScore

	if spread > wideSpread {
		return SkipDecision{Skip: true, Reason: "wide-spread"}
	}

	if spread < clusteredSpread {
		// All results clustered — if mean score is high, snippets are enough.
		var sum float32
		for _, r := range results {
			sum += r.Score
		}
		mean := sum / float32(len(results))
		if mean > 0.80 {
			return SkipDecision{Skip: true, Reason: "clustered-high"}
		}
		return SkipDecision{Skip: false, Reason: "clustered"}
	}

	return SkipDecision{Skip: false, Reason: "medium-spread"}
}

// deepFetchMax is the maximum number of results to deep-fetch regardless of score.
const deepFetchMax = 5

// SplitByFetchWorthiness divides scored results into fetch-worthy (passes
// paired cosine/CE gate) and snippet-only. Top deepFetchMax passers go to toFetch.
func SplitByFetchWorthiness(scored []ScoredResult) (toFetch, snippetOnly []SearxngResult) {
	fetchGate := ScoreGate{Cosine: cfg.CosineDeepFetchMin, CE: cfg.CEDeepFetchMin}
	for i, s := range scored {
		if i < deepFetchMax && fetchGate.Pass(s) {
			toFetch = append(toFetch, s.SearxngResult)
		} else {
			snippetOnly = append(snippetOnly, s.SearxngResult)
		}
	}
	return
}

// skipTopCosineDeep is the skip gate threshold for depth=deep.
// Effectively disabled — deep always uses LLM. User explicitly requested analysis.
const skipTopCosineDeep = 0.99

// LLMTier defines the token budget for a given confidence level.
type LLMTier struct {
	Name          string
	InputBudget   int
	MaxOutput     int
	Weights       []float64
	UseDeepPrompt bool
}

var (
	tierConfident = LLMTier{
		Name:          "confident",
		InputBudget:   3000,
		MaxOutput:     1500,
		Weights:       []float64{0.40, 0.35, 0.25},
		UseDeepPrompt: false,
	}
	tierStandard = LLMTier{
		Name:          "standard",
		InputBudget:   6000,
		MaxOutput:     3000,
		Weights:       []float64{0.30, 0.25, 0.20, 0.15, 0.10},
		UseDeepPrompt: true,
	}
	tierUncertain = LLMTier{
		Name:          "uncertain",
		InputBudget:   8000,
		MaxOutput:     4096,
		Weights:       []float64{0.25, 0.22, 0.18, 0.15, 0.12, 0.08},
		UseDeepPrompt: true,
	}
)

// ResolveTier selects the LLM budget tier based on paired cosine/CE scores of
// the top result. In safety-net mode (default), both cosine and CE must clear
// their respective thresholds; in CE-only mode, only CE is checked. When the
// top result wasn't reranked (Reranked=false), falls back to cosine-only.
func ResolveTier(scored []ScoredResult) LLMTier {
	if len(scored) == 0 {
		return tierStandard
	}
	top := scored[0]
	if top.Score == 0 {
		return tierStandard
	}

	confidentGate := ScoreGate{Cosine: cfg.CosineTierConfidentMin, CE: cfg.CETierConfidentMin}
	standardGate := ScoreGate{Cosine: cfg.CosineTierStandardMin, CE: cfg.CETierStandardMin}

	switch {
	case confidentGate.Pass(top):
		return tierConfident
	case standardGate.Pass(top):
		return tierStandard
	default:
		return tierUncertain
	}
}
