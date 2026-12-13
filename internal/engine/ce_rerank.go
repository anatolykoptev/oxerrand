package engine

import (
	"context"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/anatolykoptev/go-kit/rerank"
)

// ceBadRequestLogEvery throttles the HTTP 400 log: the first occurrence and
// every Nth after it.
const ceBadRequestLogEvery = 20

var ceBadRequests atomic.Int64

// noteCEBadRequest makes a CE server 400 visible. The go-kit client drops the
// response body and reports only "http status 400"; the rejection can be
// `documents_too_many`, but it can also be malformed JSON or another validation
// error. docs_sent and server_cap are the evidence available for the cap
// hypothesis. The fallback that follows is otherwise indistinguishable from an
// outage.
func noteCEBadRequest(err error, sent int) {
	if err == nil || !strings.Contains(err.Error(), "http status 400") {
		return
	}
	n := ceBadRequests.Add(1)
	if n%ceBadRequestLogEvery != 1 {
		return
	}
	slog.Warn("ce_rerank: CE server rejected the request with HTTP 400; the response body is unavailable, so documents_too_many is one possible cause; scores fall back to the math reranker",
		slog.Int("docs_sent", sent),
		slog.Int("max_docs", ceMaxDocs()),
		slog.Int("server_cap", ceServerMaxDocs()),
		slog.Int64("occurrences", n),
		slog.String("hint", "verify the configured cap against the server's effective RERANK_MAX_INPUT_DOCS; if they differ, correct CROSS_ENCODER_SERVER_MAX_DOCS; malformed requests can also produce this status"),
	)
}

// CERerankSnippets cross-encoder-reranks results by their snippet (title +
// content truncated by CROSS_ENCODER_MAX_CHARS_PER_DOC_SNIPPET). Overwrites
// Score with CEScore, preserves CosineScore, sets Reranked=true.
//
// On CE failure (timeout, circuit-open, server error) it falls back to a
// MathReranker (cosine on already-computed embed vectors) when queryVec and
// embeddings are provided — keeps the pipeline producing positive scores
// instead of dropping everything via the require_positive_ce gate.
//
// No-op (returns input unchanged) when CE is disabled or len(input) <= 1.
func CERerankSnippets(ctx context.Context, query string, input []ScoredResult, queryVec []float32, embeddings map[string][]float32) []ScoredResult {
	if !CEAvailable() || len(input) <= 1 {
		return input
	}

	maxChars := cfg.CrossEncoderMaxCharsPerDocSnippet
	input, tail := splitCEInput(input, "ce_snippets", ceSnippetPool())
	docs := make([]rerank.Doc, len(input))
	for i, r := range input {
		snippet := r.Title
		if r.Content != "" {
			snippet += " " + r.Content
		}
		if maxChars > 0 {
			snippet = truncateRunesEngine(snippet, maxChars)
		}
		docs[i] = rerank.Doc{
			ID:          strconv.Itoa(i),
			Text:        snippet,
			EmbedVector: embeddings[r.URL],
		}
	}

	start := time.Now()
	scored, fellBack := ceRerankWithMathFallback(ctx, query, docs, queryVec)
	slog.Info("pipeline: ce_snippets",
		slog.Duration("duration", time.Since(start)),
		slog.Int("docs", len(docs)),
		slog.Bool("math_fallback", fellBack),
	)

	// Rebuild ScoredResult slice in CE order, preserving CosineScore from input.
	out := make([]ScoredResult, 0, len(input))
	for _, s := range scored {
		idx, err := strconv.Atoi(s.ID)
		if err != nil || idx < 0 || idx >= len(input) {
			continue
		}
		r := input[idx]
		r.CEScore = s.Score
		r.Score = s.Score // Score now tracks CE.
		r.Reranked = true
		out = append(out, r)
	}
	if len(out) != len(input) {
		// Defensive: if somehow we lost entries, return original.
		slog.Warn("ce_snippets: output len mismatch",
			slog.Int("in", len(input)),
			slog.Int("out", len(out)),
		)
		return append(input, tail...)
	}

	// Record top-1 position delta as a metric (added in Task 16).
	observeCEScoreDelta(input, out)

	return append(out, demoteBelow(tail, out)...)
}

// splitCEInput cuts input into the docs one CE call can take (limit: the
// stage's own budget, ceSnippetPool or ceMaxDocs) and the tail beyond it. The go-kit client would score only the first MaxDocs and
// append the rest with Score 0; the adapters then treated those zeros as CE
// results (Reranked, CEScore 0) and ranked real scores against them. The tail
// is left out of the call instead and the caller keeps it unreranked.
func splitCEInput(input []ScoredResult, stage string, limit int) (head, tail []ScoredResult) {
	if len(input) <= limit {
		return input, nil
	}
	slog.Warn(stage+": input exceeds the CE call cap; docs beyond it are not scored by this CE call",
		slog.Int("docs", len(input)),
		slog.Int("cap", limit),
		slog.Int("excluded", len(input)-limit),
	)
	return input[:limit], input[limit:]
}

// demoteBelow returns tail with Score lowered so no unreranked doc outranks a
// CE-scored one: their Score is on the cosine scale, the head's on the CE
// scale, and a downstream sort or MMR would otherwise promote the tail.
// CEScore and Reranked stay as they were (unreranked). Non-finite head
// scores are ignored for the floor; if none is finite, the tail is returned
// unchanged.
func demoteBelow(tail, head []ScoredResult) []ScoredResult {
	if len(tail) == 0 {
		return nil
	}
	floor := float32(math.Inf(1))
	found := false
	for _, r := range head {
		if math.IsNaN(float64(r.Score)) || math.IsInf(float64(r.Score), 0) {
			continue
		}
		found = true
		if r.Score < floor {
			floor = r.Score
		}
	}
	if !found {
		return append([]ScoredResult(nil), tail...)
	}
	out := make([]ScoredResult, len(tail))
	for i, r := range tail {
		if r.Score > floor {
			r.Score = floor
		}
		out[i] = r
	}
	return out
}

// ceRerankWithMathFallback calls the CE client; falls back to MathReranker
// (cosine on Doc.EmbedVector) in two cases when queryVec is available:
//
//  1. Availability fallback: CE returned StatusDegraded (timeout, 5xx,
//     circuit-open). Original use case from M14 sprint.
//
//  2. Quality fallback: CE returned StatusOk but the top-1 score is below
//     CrossEncoderQualityFloor (default 0.1). This catches the case where
//     gte-multi-rerank scores all docs near-zero/negative on narrow OOD
//     English queries even though cosine similarity is 0.9+. Without this,
//     the pipeline's require_positive_ce gate drops all results and the
//     user sees "No relevant results found" on a perfectly-answerable query.
//
// Returns scored slice and a flag indicating whether the fallback path
// produced the result.
func ceRerankWithMathFallback(ctx context.Context, query string, docs []rerank.Doc, queryVec []float32) ([]rerank.Scored, bool) {
	res, err := ceClient.RerankWithResult(ctx, query, docs)
	ceDegraded := res == nil || res.Status == rerank.StatusDegraded
	if ceDegraded {
		noteCEBadRequest(err, len(docs))
	}

	// Quality check: only valid when we have CE scores to inspect.
	ceLowQuality := false
	if !ceDegraded && cfg.CrossEncoderQualityFloor > 0 && len(res.Scored) > 0 {
		topScore := res.Scored[0].Score
		for _, s := range res.Scored {
			if s.Score > topScore {
				topScore = s.Score
			}
		}
		ceLowQuality = topScore < cfg.CrossEncoderQualityFloor
	}

	if !ceDegraded && !ceLowQuality {
		return res.Scored, false
	}

	if len(queryVec) == 0 {
		if res != nil {
			return res.Scored, false
		}
		return nil, false
	}

	reason := "degraded"
	if ceLowQuality {
		reason = "low_quality"
	}
	slog.Warn("ce_rerank: falling back to MathReranker",
		slog.String("reason", reason),
		slog.Any("error", err),
	)

	math := rerank.MathReranker{QueryVector: queryVec}
	mathRes, _ := math.RerankWithResult(ctx, query, docs)
	if mathRes == nil {
		if res != nil {
			return res.Scored, false
		}
		return nil, false
	}
	IncrCEMathFallback()
	return mathRes.Scored, true
}

// truncateRunesEngine is the package-local UTF-8 safe truncate.
// (go-kit/rerank has its own internal version that operates on the text
// shipped to the server; this one handles the snippet-building stage before
// we hand Docs over so we can keep them semantically meaningful in logs.)
func truncateRunesEngine(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// observeCEScoreDelta records the top-1 position shift caused by CE rerank.
func observeCEScoreDelta(before, after []ScoredResult) {
	ObserveCEScoreDelta(before, after)
}

// CERerankFulltext cross-encoder-reranks results using the full page content
// (truncated by CROSS_ENCODER_MAX_CHARS_PER_DOC_FULLTEXT). Called after
// fetchPageContents, conditional on depth=deep or tier=uncertain.
//
// Results lacking fetched content fall back to snippet (title + content)
// so that every input has some text for CE.
//
// Does not set Reranked (already true from prior snippet step) but overwrites
// Score/CEScore with the fulltext CE result.
func CERerankFulltext(
	ctx context.Context,
	query string,
	input []ScoredResult,
	contents map[string]string,
	queryVec []float32,
	embeddings map[string][]float32,
) []ScoredResult {
	if !CEAvailable() || len(input) <= 1 {
		return input
	}

	maxChars := cfg.CrossEncoderMaxCharsPerDocFulltext
	input, tail := splitCEInput(input, "ce_fulltext", ceMaxDocs())
	docs := make([]rerank.Doc, len(input))
	for i, r := range input {
		text := contents[r.URL]
		if text == "" {
			text = r.Title
			if r.Content != "" {
				text += " " + r.Content
			}
		}
		if maxChars > 0 {
			text = truncateRunesEngine(text, maxChars)
		}
		docs[i] = rerank.Doc{
			ID:          strconv.Itoa(i),
			Text:        text,
			EmbedVector: embeddings[r.URL],
		}
	}

	start := time.Now()
	scored, fellBack := ceRerankWithMathFallback(ctx, query, docs, queryVec)
	slog.Info("pipeline: ce_fulltext",
		slog.Duration("duration", time.Since(start)),
		slog.Int("docs", len(docs)),
		slog.Bool("math_fallback", fellBack),
	)

	out := make([]ScoredResult, 0, len(input))
	for _, s := range scored {
		idx, err := strconv.Atoi(s.ID)
		if err != nil || idx < 0 || idx >= len(input) {
			continue
		}
		r := input[idx]
		r.CEScore = s.Score
		r.Score = s.Score
		out = append(out, r)
	}
	if len(out) != len(input) {
		slog.Warn("ce_fulltext: output len mismatch",
			slog.Int("in", len(input)),
			slog.Int("out", len(out)),
		)
		return append(input, tail...)
	}
	// The tail keeps the snippet-stage CE score it already carries.
	return append(out, tail...)
}
