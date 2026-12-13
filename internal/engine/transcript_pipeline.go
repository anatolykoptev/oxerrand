package engine

import (
	"context"
	"log/slog"
	"strings"
	"time"
)

// TranscriptPipelineResult holds the processed transcript output.
type TranscriptPipelineResult struct {
	VideoID    string            `json:"video_id"`
	Summary    string            `json:"summary"`
	ChunkCount int               `json:"chunk_count"`
	Relevant   []TranscriptChunk `json:"relevant_chunks,omitempty"`
	Cached     bool              `json:"cached"`
}

// ProcessTranscript runs the full transcript pipeline.
// If query is non-empty: returns query-relevant chunks + their concatenated text as Summary.
// If query is empty: returns map-reduce summary of entire transcript.
func ProcessTranscript(ctx context.Context, videoID, transcript, query string) (*TranscriptPipelineResult, error) {
	IncrTranscriptPipelineRun()
	// 1. Check cache
	if cached, ok := TranscriptCacheGet(ctx, videoID); ok {
		slog.Debug("transcript: cache hit", slog.String("id", videoID), slog.Int("chunks", len(cached.Chunks)))
		IncrTranscriptPipelineCacheHit()
		return buildFromCache(ctx, cached, query)
	}

	// 2. Chunk
	chunks := ChunkText(transcript, DefaultChunkerConfig())
	if len(chunks) == 0 {
		// Transcript too short to chunk — return as-is
		return &TranscriptPipelineResult{
			VideoID:    videoID,
			Summary:    transcript,
			ChunkCount: 0,
		}, nil
	}

	// 3. Embed
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Content
	}
	embeddings := embedTranscriptTexts(ctx, videoID, texts)

	// 4. Build TranscriptChunks
	tcChunks := make([]TranscriptChunk, len(chunks))
	for i, c := range chunks {
		tcChunks[i] = TranscriptChunk{
			Index:     i,
			Text:      c.Content,
			StartChar: c.StartOffset,
			EndChar:   c.EndOffset,
		}
		if i < len(embeddings) {
			tcChunks[i].Embedding = embeddings[i]
		}
	}

	// 5. Cache
	ct := &CachedTranscript{
		VideoID:  videoID,
		Chunks:   tcChunks,
		CachedAt: time.Now(),
	}
	TranscriptCacheSet(ctx, videoID, ct)

	slog.Info("transcript: processed", slog.String("id", videoID), slog.Int("chunks", len(tcChunks)))

	// 6. Build result
	return buildFromCache(ctx, ct, query)
}

// transcriptEmbedBatchTimeout bounds one embed batch of a transcript.
const transcriptEmbedBatchTimeout = 30 * time.Second

// embedTranscriptTexts embeds the chunk texts in batches; a failed batch is
// counted and leaves its slots empty. Without an embedder every slot is empty.
func embedTranscriptTexts(ctx context.Context, videoID string, texts []string) [][]float32 {
	embeddings := make([][]float32, len(texts))
	if !EmbedderAvailable() {
		return embeddings
	}
	// Embed in batches of 16 to avoid timeout on large transcripts
	const embedBatch = 16
	for i := 0; i < len(texts); i += embedBatch {
		end := i + embedBatch
		if end > len(texts) {
			end = len(texts)
		}
		batchCtx, batchCancel := context.WithTimeout(ctx, transcriptEmbedBatchTimeout)
		vecs, err := EmbedBatch(batchCtx, texts[i:end])
		batchCancel()
		if err != nil {
			IncrTranscriptEmbedFail()
			slog.Warn("transcript: embed batch failed", slog.String("id", videoID),
				slog.Int("batch", i/embedBatch), slog.Any("err", err))
			continue
		}
		copy(embeddings[i:], vecs)
	}

	var embeddedCount int
	for _, e := range embeddings {
		if len(e) > 0 {
			embeddedCount++
		}
	}
	slog.Info("transcript: embedding complete", slog.String("id", videoID),
		slog.Int("total", len(texts)), slog.Int("embedded", embeddedCount))
	return embeddings
}

func buildFromCache(ctx context.Context, ct *CachedTranscript, query string) (*TranscriptPipelineResult, error) {
	result := &TranscriptPipelineResult{
		VideoID:    ct.VideoID,
		ChunkCount: len(ct.Chunks),
		Cached:     true,
	}

	if query != "" {
		// Query mode: semantic search
		var relevant []TranscriptChunk
		if EmbedderAvailable() {
			vecs, err := EmbedBatch(ctx, []string{query})
			if err == nil && len(vecs) > 0 && len(vecs[0]) > 0 {
				relevant = TranscriptSearchChunks(ct, vecs[0], 5)
			}
		}
		if len(relevant) == 0 {
			// Fallback: first 5 chunks
			n := 5
			if n > len(ct.Chunks) {
				n = len(ct.Chunks)
			}
			relevant = ct.Chunks[:n]
		}
		result.Relevant = relevant

		var sb strings.Builder
		for _, c := range relevant {
			sb.WriteString(c.Text)
			sb.WriteString("\n\n")
		}
		result.Summary = strings.TrimSpace(sb.String())
	} else {
		// General mode: map-reduce
		result.Summary = mapReduceSummarize(ctx, ct.Chunks)
	}

	return result, nil
}

// mapReduceSummarize summarizes a transcript using map-reduce.
// Map: summarize groups of 4 chunks. Reduce: combine into final summary.
func mapReduceSummarize(ctx context.Context, chunks []TranscriptChunk) string {
	// Small transcript — just concatenate
	if len(chunks) <= 3 {
		var sb strings.Builder
		for _, c := range chunks {
			sb.WriteString(c.Text)
			sb.WriteString(" ")
		}
		return strings.TrimSpace(sb.String())
	}

	const groupSize = 8

	// Map phase
	var batchSummaries []string
	for i := 0; i < len(chunks); i += groupSize {
		end := i + groupSize
		if end > len(chunks) {
			end = len(chunks)
		}
		var sb strings.Builder
		for _, c := range chunks[i:end] {
			sb.WriteString(c.Text)
			sb.WriteString("\n")
		}

		summary, err := CallLLMWithSystem(ctx,
			"You are a concise summarizer. Summarize the following transcript section in 2-3 sentences, preserving key facts and insights.",
			sb.String(),
		)
		if err != nil {
			IncrTranscriptLLMFail()
			slog.Debug("transcript: chunk summarize failed", slog.Any("err", err))
			// Fallback: truncate raw text
			text := sb.String()
			if len(text) > 500 {
				text = text[:500] + "..."
			}
			batchSummaries = append(batchSummaries, text)
			continue
		}
		batchSummaries = append(batchSummaries, summary)
	}

	if len(batchSummaries) <= 1 {
		if len(batchSummaries) == 1 {
			return batchSummaries[0]
		}
		return ""
	}

	// Reduce phase
	combined := strings.Join(batchSummaries, "\n\n")
	final, err := CallLLMWithSystem(ctx,
		"You are a concise summarizer. Combine these section summaries into one comprehensive summary. Keep all key points and facts. Be concise.",
		combined,
	)
	if err != nil {
		IncrTranscriptLLMFail()
		slog.Debug("transcript: reduce summarize failed", slog.Any("err", err))
		return combined
	}
	return final
}
