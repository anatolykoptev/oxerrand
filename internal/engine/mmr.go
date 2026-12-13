package engine

import "math"

// MMR parameters.
const (
	// mmrLambda controls relevance vs diversity trade-off.
	// 0.7 = 70% relevance, 30% diversity. Matches MemDB default.
	mmrLambda = 0.7

	// mmrSimilarityPenalty amplifies penalty when items are very similar.
	// Exponential penalty kicks in above mmrSimilarityThreshold.
	mmrSimilarityPenalty   = 5.0
	mmrSimilarityThreshold = 0.85
)

// SelectMMR applies Maximal Marginal Relevance to select diverse, relevant results.
// Takes scored results (with embeddings) and returns top-K by MMR score.
//
// Algorithm:
//  1. Pick the highest-relevance item first (greedy seed)
//  2. For each remaining slot: score = λ × relevance - (1-λ) × diversity_penalty
//     where diversity_penalty = max cosine similarity to any already-selected item
//  3. If two items are very similar (> 0.85), apply exponential penalty
//
// Returns at most maxResults items. If embeddings are missing, falls back to score order.
func SelectMMR(scored []ScoredResult, snippetEmbeddings map[string][]float32, maxResults int) []ScoredResult {
	return selectMMR(scored, snippetEmbeddings, maxResults, mmrLambda)
}

// selectMMR is SelectMMR with an explicit relevance weight. The source rerank
// keeps mmrLambda; the extractive sentence selector passes embAnswerMMRLambda.
func selectMMR(scored []ScoredResult, snippetEmbeddings map[string][]float32, maxResults int, lambda float64) []ScoredResult {
	if len(scored) == 0 {
		return nil
	}
	if len(scored) <= maxResults || len(snippetEmbeddings) == 0 {
		if len(scored) > maxResults {
			return scored[:maxResults]
		}
		return scored
	}

	selected := make([]ScoredResult, 0, maxResults)
	remaining := make([]int, len(scored))
	for i := range remaining {
		remaining[i] = i
	}

	// Phase 1: seed with highest relevance.
	selected = append(selected, scored[0])
	remaining = remaining[1:]

	// Phase 2: greedy MMR selection.
	for len(selected) < maxResults && len(remaining) > 0 {
		bestIdx := -1
		bestScore := math.Inf(-1)

		for ri, si := range remaining {
			candidate := scored[si]
			relevance := float64(candidate.Score)

			// Max similarity to any already-selected item.
			maxSim := maxSimilarityToSelected(candidate.URL, selected, snippetEmbeddings)

			// Diversity penalty — exponential above threshold (ported from MemDB).
			var diversity float64
			if maxSim > mmrSimilarityThreshold {
				penalty := math.Exp(mmrSimilarityPenalty * (maxSim - mmrSimilarityThreshold))
				diversity = maxSim * penalty
			} else {
				diversity = maxSim
			}

			mmr := lambda*relevance - (1.0-lambda)*diversity

			if mmr > bestScore {
				bestScore = mmr
				bestIdx = ri
			}
		}

		if bestIdx == -1 {
			break
		}

		selected = append(selected, scored[remaining[bestIdx]])
		// Remove selected from remaining (swap with last).
		remaining[bestIdx] = remaining[len(remaining)-1]
		remaining = remaining[:len(remaining)-1]
	}

	return selected
}

// maxSimilarityToSelected computes the maximum cosine similarity between
// a candidate and any already-selected result using their snippet embeddings.
func maxSimilarityToSelected(candidateURL string, selected []ScoredResult, embeddings map[string][]float32) float64 {
	candEmb := embeddings[candidateURL]
	if len(candEmb) == 0 {
		return 0
	}

	var maxSim float64
	for _, s := range selected {
		selEmb := embeddings[s.URL]
		if len(selEmb) == 0 {
			continue
		}
		sim := float64(CosineSimilarity(candEmb, selEmb))
		if sim > maxSim {
			maxSim = sim
		}
	}
	return maxSim
}
