package engine

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

const transcriptCacheTTL = 24 * time.Hour

// TranscriptChunk is a text chunk with its embedding vector.
type TranscriptChunk struct {
	Index     int       `json:"index"`
	Text      string    `json:"text"`
	Embedding []float32 `json:"embedding,omitempty"`
	StartChar int       `json:"start_char"`
	EndChar   int       `json:"end_char"`
}

// CachedTranscript holds all chunks for a video.
type CachedTranscript struct {
	VideoID  string            `json:"video_id"`
	Chunks   []TranscriptChunk `json:"chunks"`
	CachedAt time.Time         `json:"cached_at"`
}

// TranscriptCacheGet retrieves cached transcript chunks for a video.
func TranscriptCacheGet(ctx context.Context, videoID string) (*CachedTranscript, bool) {
	if cacheInst == nil {
		return nil, false
	}
	key := CacheKey("yt", "transcript", videoID)
	data, ok := cacheInst.Get(ctx, key)
	if !ok {
		return nil, false
	}
	var ct CachedTranscript
	if json.Unmarshal(data, &ct) != nil {
		return nil, false
	}
	return &ct, true
}

// TranscriptCacheSet stores transcript chunks with 24h TTL.
func TranscriptCacheSet(ctx context.Context, videoID string, ct *CachedTranscript) {
	if cacheInst == nil {
		return
	}
	key := CacheKey("yt", "transcript", videoID)
	data, err := json.Marshal(ct)
	if err != nil {
		return
	}
	cacheInst.SetWithTTL(ctx, key, data, transcriptCacheTTL)
}

// TranscriptSearchChunks finds the top-N most relevant chunks by cosine similarity.
func TranscriptSearchChunks(ct *CachedTranscript, queryEmbedding []float32, topN int) []TranscriptChunk {
	ranked := rankChunksByCosine(ct.Chunks, queryEmbedding)
	if topN > 0 && len(ranked) > topN {
		ranked = ranked[:topN]
	}

	// Add context from adjacent chunks
	out := make([]TranscriptChunk, len(ranked))
	for i, chunk := range ranked {
		out[i] = withPrecedingContext(ct.Chunks, chunk)
	}
	return out
}

// rankChunksByCosine returns the embedded chunks sorted by cosine similarity
// to the query, best first.
func rankChunksByCosine(chunks []TranscriptChunk, queryEmbedding []float32) []TranscriptChunk {
	type scored struct {
		chunk TranscriptChunk
		score float32
	}
	var results []scored
	for _, chunk := range chunks {
		if len(chunk.Embedding) == 0 || len(queryEmbedding) == 0 {
			continue
		}
		score := CosineSimilarity(queryEmbedding, chunk.Embedding)
		results = append(results, scored{chunk: chunk, score: score})
	}
	sort.Slice(results, func(i, j int) bool {
		return results[i].score > results[j].score
	})
	out := make([]TranscriptChunk, len(results))
	for i, r := range results {
		out[i] = r.chunk
	}
	return out
}

// withPrecedingContext prepends the last sentence of the previous chunk (by
// Index) for context; the chunk is returned unchanged when there is none.
func withPrecedingContext(all []TranscriptChunk, chunk TranscriptChunk) TranscriptChunk {
	if chunk.Index <= 0 {
		return chunk
	}
	for _, c := range all {
		if c.Index != chunk.Index-1 {
			continue
		}
		if lastSentence := extractLastSentence(c.Text); lastSentence != "" {
			chunk = TranscriptChunk{
				Index:     chunk.Index,
				Text:      "..." + lastSentence + " " + chunk.Text,
				Embedding: chunk.Embedding,
				StartChar: chunk.StartChar,
				EndChar:   chunk.EndChar,
			}
		}
		break
	}
	return chunk
}

// extractLastSentence returns the last sentence from text.
func extractLastSentence(text string) string {
	text = strings.TrimSpace(text)
	// Find last sentence boundary
	lastDot := strings.LastIndex(text, ". ")
	lastQ := strings.LastIndex(text, "? ")
	lastE := strings.LastIndex(text, "! ")
	pos := lastDot
	if lastQ > pos {
		pos = lastQ
	}
	if lastE > pos {
		pos = lastE
	}
	if pos < 0 || pos >= len(text)-3 {
		return ""
	}
	sentence := strings.TrimSpace(text[pos+2:])
	if len(sentence) > 200 {
		sentence = sentence[:200]
	}
	return sentence
}
