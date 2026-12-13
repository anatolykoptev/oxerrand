package engine

import (
	"testing"
)

func TestTranscriptSearchChunks_Basic(t *testing.T) {
	// Create 5 chunks with known embeddings (3-dimensional for simplicity).
	chunks := make([]TranscriptChunk, 5)
	for i := range chunks {
		chunks[i] = TranscriptChunk{
			Index:     i,
			Text:      "chunk text",
			Embedding: []float32{float32(i), float32(i * 2), float32(i * 3)},
		}
	}
	// Chunk 3 has embedding [3, 6, 9].
	ct := &CachedTranscript{
		VideoID: "test-vid",
		Chunks:  chunks,
	}

	// Query embedding close to chunk 3.
	queryEmb := []float32{3.1, 6.0, 9.0}

	results := TranscriptSearchChunks(ct, queryEmb, 5)
	if len(results) == 0 {
		t.Fatal("expected results, got none")
	}
	// Chunk 0 has zero vector [0,0,0], cosine similarity = 0.
	// Chunks 1-4 are all collinear ([1,2,3], [2,4,6], [3,6,9], [4,8,12])
	// so cosine similarity with [3.1, 6, 9] should be very close for all non-zero.
	// But chunk 0 should NOT be first since it has a zero norm.
	if results[0].Index == 0 {
		t.Errorf("chunk 0 (zero vector) should not be ranked first")
	}
}

func TestTranscriptSearchChunks_EmptyEmbeddings(t *testing.T) {
	chunks := []TranscriptChunk{
		{Index: 0, Text: "no embedding"},
		{Index: 1, Text: "also no embedding"},
	}
	ct := &CachedTranscript{
		VideoID: "empty-emb",
		Chunks:  chunks,
	}

	// Should not panic, should return empty results.
	results := TranscriptSearchChunks(ct, []float32{1, 2, 3}, 5)
	if len(results) != 0 {
		t.Errorf("expected 0 results for chunks without embeddings, got %d", len(results))
	}
}

func TestTranscriptSearchChunks_EmptyQueryEmbedding(t *testing.T) {
	chunks := []TranscriptChunk{
		{Index: 0, Text: "has embedding", Embedding: []float32{1, 0, 0}},
	}
	ct := &CachedTranscript{
		VideoID: "empty-query",
		Chunks:  chunks,
	}

	results := TranscriptSearchChunks(ct, nil, 5)
	if len(results) != 0 {
		t.Errorf("expected 0 results for nil query embedding, got %d", len(results))
	}

	results = TranscriptSearchChunks(ct, []float32{}, 5)
	if len(results) != 0 {
		t.Errorf("expected 0 results for empty query embedding, got %d", len(results))
	}
}

func TestTranscriptSearchChunks_TopN(t *testing.T) {
	chunks := make([]TranscriptChunk, 10)
	for i := range chunks {
		emb := make([]float32, 3)
		emb[0] = float32(i + 1)
		emb[1] = float32((i + 1) * 2)
		emb[2] = float32((i + 1) * 3)
		chunks[i] = TranscriptChunk{
			Index:     i,
			Text:      "chunk",
			Embedding: emb,
		}
	}
	ct := &CachedTranscript{
		VideoID: "topn-test",
		Chunks:  chunks,
	}

	results := TranscriptSearchChunks(ct, []float32{5, 10, 15}, 2)
	if len(results) != 2 {
		t.Errorf("expected exactly 2 results with topN=2, got %d", len(results))
	}
}

func TestTranscriptSearchChunks_TopNZero(t *testing.T) {
	chunks := []TranscriptChunk{
		{Index: 0, Text: "a", Embedding: []float32{1, 0}},
		{Index: 1, Text: "b", Embedding: []float32{0, 1}},
	}
	ct := &CachedTranscript{VideoID: "topn0", Chunks: chunks}

	// topN=0 means no limit — all results returned.
	results := TranscriptSearchChunks(ct, []float32{1, 1}, 0)
	if len(results) != 2 {
		t.Errorf("expected all 2 results with topN=0, got %d", len(results))
	}
}

func TestTranscriptSearchChunks_NilCachedTranscript(t *testing.T) {
	ct := &CachedTranscript{VideoID: "nil-chunks"}
	results := TranscriptSearchChunks(ct, []float32{1, 2, 3}, 5)
	if len(results) != 0 {
		t.Errorf("expected 0 results for nil chunks, got %d", len(results))
	}
}
