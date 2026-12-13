package engine

// Passage-level cross-encoder reranking (issue #267). The previous stage
// scores one 2000-char-truncated blob per document; this chunks each fetched
// page into ~1000-char passages and CE-scores the passages — "best paragraph
// for this question", not "best page". The doc score is its best chunk, and
// the top chunks feed the embedding answer so extraction reads focused
// segments instead of the whole page head.

import (
	"context"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anatolykoptev/go-kit/rerank"
)

const (
	// passageChunksPerDoc caps chunks sent per doc so the single CE call
	// stays inside the client's MaxDocs budget.
	passageChunksPerDoc = 3
	// passagesKeptPerDoc is how many top-scored chunks per doc are passed to
	// the embedding answer.
	passagesKeptPerDoc = 2
	// passageFallbackChars bounds the pseudo-chunk for docs whose text is too
	// short/empty for the chunker (mirrors the fulltext-CE fallback size).
	passageFallbackChars = 2000
)

// passageRef maps a flat CE-doc index back to its source doc and chunk.
// startOff/endOff are source-text offsets (chunker's adjusted StartOffset
// already includes the overlap prefix).
type passageRef struct {
	docIdx   int
	chunkIdx int // Chunk.Index inside the source doc (-1 for pseudo-chunks)
	startOff int
	endOff   int
	text     string
}

// passageStats reports how much of the pages the CE call could not take.
type passageStats struct {
	total     int // chunks across all docs
	beyondWin int // chunks past the per-page passageChunksPerDoc window
	overCap   int // chunks inside the window dropped by the CE call cap
}

// docAgg accumulates one doc's chunk scores; parts stay in CE score order.
type docAgg struct {
	best     float32
	hasScore bool
	parts    []passageRef
}

// CERerankPassages reranks input docs by their best-scoring passage and
// returns the reordered results plus per-URL top passages for the answer.
// Falls back to the same MathReranker path as the other CE stages.
// No-op (input, nil) when CE is unavailable or len(input) <= 1.
func CERerankPassages(
	ctx context.Context,
	query string,
	input []ScoredResult,
	contents map[string]string,
	queryVec []float32,
	embeddings map[string][]float32,
) ([]ScoredResult, map[string]string) {
	if !CEAvailable() || len(input) <= 1 {
		return input, nil
	}

	sources := docTexts(input, contents)
	docs, refs, stats := passageDocs(input, sources, embeddings)
	start := time.Now()
	scored, fellBack := ceRerankWithMathFallback(ctx, query, docs, queryVec)
	agg := aggregatePassageScores(scored, refs, len(input))
	unscored := 0
	for _, a := range agg {
		if !a.hasScore {
			unscored++
		}
	}
	slog.Info("pipeline: ce_passages",
		slog.Duration("duration", time.Since(start)),
		slog.Int("docs", len(input)),
		slog.Int("chunks", len(docs)),
		slog.Int("chunks_total", stats.total),
		slog.Int("chunks_beyond_window", stats.beyondWin),
		slog.Int("chunks_over_cap", stats.overCap),
		slog.Int("docs_unscored", unscored),
		slog.Bool("math_fallback", fellBack),
	)
	if unscored > 0 && !fellBack {
		// A page with no scored chunk loses its CE rank and its passage (the
		// answer then reads its full body). Say so instead of degrading quietly.
		slog.Warn("pipeline: ce_passages: docs without a scored chunk (CE call cap)",
			slog.Int("docs_unscored", unscored),
			slog.Int("docs", len(input)),
			slog.Int("cap", ceMaxDocs()),
		)
	}
	out, passages := reorderByPassages(input, agg, sources)
	if fellBack {
		// Math-fallback scores every chunk of a doc identically (doc-level
		// vector), so "top-2" degenerates to the first two chunks — the
		// answer would read a truncated page. Keep the doc reorder (still a
		// real signal) but let the answer see full contents like today.
		passages = nil
	}
	return out, passages
}

// aggregatePassageScores folds chunk-level CE scores into per-doc bests.
func aggregatePassageScores(scored []rerank.Scored, refs []passageRef, n int) []docAgg {
	agg := make([]docAgg, n)
	for _, s := range scored {
		idx, err := strconv.Atoi(s.ID)
		if err != nil || idx < 0 || idx >= len(refs) {
			continue
		}
		ref := refs[idx]
		a := &agg[ref.docIdx]
		score := float32(s.Score)
		if !a.hasScore || score > a.best {
			a.best = score
			a.hasScore = true
		}
		a.parts = append(a.parts, ref)
	}
	return agg
}

// reorderByPassages sorts docs by best-chunk score; docs with no scored
// chunk keep their relative order at the tail. Also emits per-URL top
// passages for the embedding answer.
func reorderByPassages(input []ScoredResult, agg []docAgg, sources []string) ([]ScoredResult, map[string]string) {
	order := make([]int, len(input))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		ai, aj := agg[order[i]], agg[order[j]]
		if ai.hasScore != aj.hasScore {
			return ai.hasScore
		}
		return ai.best > aj.best
	})
	out := make([]ScoredResult, 0, len(input))
	passages := map[string]string{}
	for _, di := range order {
		r := input[di]
		a := agg[di]
		if a.hasScore {
			r.CEScore = a.best
			r.Score = a.best
		}
		out = append(out, r)
		if p := joinTopPassages(a.parts, sources[di]); p != "" {
			passages[r.URL] = p
		}
	}
	return out, passages
}

// joinTopPassages concatenates the doc's best chunks (already CE-ordered).
// Adjacent chunks merge into one continuous source span — joining them with
// a separator would duplicate the overlap and leave a mid-word cut seam.
func joinTopPassages(parts []passageRef, src string) string {
	keep := min(passagesKeptPerDoc, len(parts))
	top := parts[:keep]
	if keep == 2 && top[0].chunkIdx >= 0 && top[1].chunkIdx >= 0 &&
		abs(top[0].chunkIdx-top[1].chunkIdx) == 1 {
		lo, hi := top[0], top[1]
		if hi.startOff < lo.startOff {
			lo, hi = hi, lo
		}
		start := max(lo.startOff, 0)
		end := min(hi.endOff, len(src))
		start, end = trimWordFragments(src, start, end)
		if start < end {
			return strings.TrimSpace(src[start:end])
		}
	}
	var b strings.Builder
	for k := 0; k < keep; k++ {
		piece := strings.TrimSpace(top[k].text)
		// Non-adjacent parts keep their own offsets: re-slice and trim so
		// the overlap prefix doesn't surface as a leading fragment. A part
		// that trims away entirely was fragment-only — drop it.
		if top[k].chunkIdx >= 0 {
			piece = ""
			if s, e := trimWordFragments(src, max(top[k].startOff, 0), min(top[k].endOff, len(src))); s < e {
				piece = strings.TrimSpace(src[s:e])
			}
		}
		if piece == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(piece)
	}
	return b.String()
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// fragmentLookahead bounds how far ahead trimWordFragments searches for a
// line break when a span starts mid-line. The residue a mid-line cut
// leaves is overlap-adjacent — furniture fragments observed live
// ("000Z | Lang: en]", "com/docs/…") run under ~90 chars — so 100 (= the
// chunker overlap) covers them while a paragraph cut, whose line break is
// typically much farther, falls back to dropping just the one token and
// keeps its prose.
const fragmentLookahead = 100

// trimWordFragments narrows a source slice so it doesn't begin or end
// mid-token. A merged passage span starts at a chunk's startOff — the
// overlap boundary that can cut a token ("…con|nection"), which then
// surfaces in facts as a fragment ("nection"). The cut also lands inside
// tokens bounded by punctuation — "…postgresql.|com/docs" keeps "com/…",
// "…09T00:00:00.|000Z" keeps "000Z | …" — so the rule is: any non-space
// byte before the span means the line began mid-token, and the whole
// partial leading line is dropped when its break is near. The tail keeps
// the word-char rule: a sentence-final cut ("…word.|Next") must not lose
// the trailing word.
// Bytes, not runes: ASCII word chars are single-byte and a UTF-8
// continuation byte never satisfies isWordByte against a letter boundary.
func trimWordFragments(src string, start, end int) (int, int) {
	if start > 0 && start < end && !isSpaceByte(src[start-1]) && !isSpaceByte(src[start]) {
		lim := start + fragmentLookahead
		if lim > end {
			lim = end
		}
		if i := strings.IndexByte(src[start:lim], '\n'); i >= 0 {
			start += i + 1
		} else if i := strings.IndexAny(src[start:end], " \t\n"); i > 0 {
			start += i + 1
		}
	}
	if end > start && end < len(src) && isWordByte(src[end-1]) && isWordByte(src[end]) {
		if i := strings.LastIndexAny(src[start:end], " \t\n"); i > 0 {
			end = start + i
		}
	}
	return start, end
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func isWordByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b >= 0x80
}

// docTexts picks each doc's text: fetched content, else title + snippet.
// The snippet fallback goes through sanitizeRetrievalText — raw SearxNG
// content carries the same nav-indent art and inline-link URLs the fetch
// path strips, and passages chunk it before CE scoring.
func docTexts(input []ScoredResult, contents map[string]string) []string {
	sources := make([]string, len(input))
	for i, r := range input {
		text := contents[r.URL]
		if text == "" {
			text = sanitizeSnippetText(r.Title + " " + r.Content)
		}
		sources[i] = text
	}
	return sources
}

// passageDocs chunks each doc's content and flattens the chunks round-robin
// (first chunk of every doc before second chunks) so every doc keeps at
// least one scored passage when the client MaxDocs cap truncates the tail.
func passageDocs(input []ScoredResult, sources []string, embeddings map[string][]float32) ([]rerank.Doc, []passageRef, passageStats) {
	// MinChunkSize 1: the transcript-oriented default (150) silently drops
	// every piece shorter than 150 chars — page endings vanish from the CE
	// and from the answer. Passages keep any non-whitespace piece.
	chunkCfg := DefaultChunkerConfig()
	chunkCfg.MinChunkSize = 1
	perDoc := make([][]Chunk, len(input))
	var stats passageStats
	for i := range input {
		chunks := ChunkText(sources[i], chunkCfg)
		if len(chunks) == 0 {
			chunks = []Chunk{{Content: truncateRunesEngine(sources[i], passageFallbackChars), Index: -1}}
		}
		stats.total += len(chunks)
		if len(chunks) > passageChunksPerDoc {
			stats.beyondWin += len(chunks) - passageChunksPerDoc
			chunks = chunks[:passageChunksPerDoc]
		}
		perDoc[i] = chunks
	}

	capDocs := ceMaxDocs()
	window := 0
	for _, c := range perDoc {
		window += len(c)
	}
	var docs []rerank.Doc
	var refs []passageRef
	for round := 0; len(docs) < capDocs; round++ {
		added := false
		for i := range input {
			if round >= len(perDoc[i]) || len(docs) >= capDocs {
				continue
			}
			c := perDoc[i][round]
			docs = append(docs, rerank.Doc{
				ID:          strconv.Itoa(len(refs)),
				Text:        c.Content,
				EmbedVector: embeddings[input[i].URL],
			})
			refs = append(refs, passageRef{
				docIdx:   i,
				chunkIdx: c.Index,
				startOff: c.StartOffset,
				endOff:   c.EndOffset,
				text:     c.Content,
			})
			added = true
		}
		if !added {
			break
		}
	}
	stats.overCap = window - len(docs)
	return docs, refs, stats
}
