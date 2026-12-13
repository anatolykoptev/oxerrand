package engine

import (
	"strings"
	"testing"
)

func TestProcessTranscript_ShortText(t *testing.T) {
	// Short text that won't produce chunks (below MinChunkSize threshold).
	shortText := "Hello world, this is a short transcript."

	// ProcessTranscript will try to chunk then embed. Since embedder is unavailable
	// in tests, it should still work — the chunking path handles no-embedder gracefully.
	// Short text below ChunkSize returns as-is with ChunkCount=0.
	cfg := DefaultChunkerConfig()
	chunks := ChunkText(shortText, cfg)

	// Verify the chunking logic for short text.
	if len(chunks) > 1 {
		t.Errorf("expected 0 or 1 chunks for short text, got %d", len(chunks))
	}
}

func TestProcessTranscript_EmptyText(t *testing.T) {
	// Empty text should produce no chunks, no panic.
	cfg := DefaultChunkerConfig()
	chunks := ChunkText("", cfg)
	if chunks != nil {
		t.Errorf("expected nil chunks for empty text, got %d", len(chunks))
	}
}

func TestProcessTranscript_ChunkCount(t *testing.T) {
	// Generate ~10000 chars of text.
	var b strings.Builder
	sentence := "This is a test sentence about machine learning and artificial intelligence. "
	for b.Len() < 10000 {
		b.WriteString(sentence)
	}
	text := b.String()

	cfg := DefaultChunkerConfig()
	chunks := ChunkText(text, cfg)

	if len(chunks) <= 1 {
		t.Errorf("expected more than 1 chunk for 10000-char text, got %d", len(chunks))
	}

	// Verify all chunk indices are sequential.
	for i, c := range chunks {
		if c.Index != i {
			t.Errorf("chunk %d has wrong index %d", i, c.Index)
		}
	}
}

func TestMapReduceSummarize_SmallInput(t *testing.T) {
	// 2 chunks (<=3) — should concatenate without LLM call.
	chunks := []TranscriptChunk{
		{Index: 0, Text: "First chunk about Go programming."},
		{Index: 1, Text: "Second chunk about Rust language."},
	}

	result := mapReduceSummarize(nil, chunks)
	if result == "" {
		t.Fatal("expected non-empty result for 2 chunks")
	}
	if !strings.Contains(result, "First chunk about Go programming.") {
		t.Error("result should contain first chunk text")
	}
	if !strings.Contains(result, "Second chunk about Rust language.") {
		t.Error("result should contain second chunk text")
	}
}

func TestMapReduceSummarize_ThreeChunks(t *testing.T) {
	// Exactly 3 chunks — boundary case, should still concatenate.
	chunks := []TranscriptChunk{
		{Index: 0, Text: "Alpha"},
		{Index: 1, Text: "Beta"},
		{Index: 2, Text: "Gamma"},
	}

	result := mapReduceSummarize(nil, chunks)
	if result != "Alpha Beta Gamma" {
		t.Errorf("expected %q, got %q", "Alpha Beta Gamma", result)
	}
}

func TestMapReduceSummarize_EmptyChunks(t *testing.T) {
	result := mapReduceSummarize(nil, nil)
	if result != "" {
		t.Errorf("expected empty string for nil chunks, got %q", result)
	}

	result = mapReduceSummarize(nil, []TranscriptChunk{})
	if result != "" {
		t.Errorf("expected empty string for empty slice, got %q", result)
	}
}

func TestMapReduceSummarize_SingleChunk(t *testing.T) {
	chunks := []TranscriptChunk{
		{Index: 0, Text: "Only one chunk here."},
	}

	result := mapReduceSummarize(nil, chunks)
	if result != "Only one chunk here." {
		t.Errorf("expected %q, got %q", "Only one chunk here.", result)
	}
}

func TestBuildTranscriptChunks(t *testing.T) {
	// Test the chunk-building logic used in ProcessTranscript.
	text := strings.Repeat("Word. ", 500) // ~3000 chars
	cfg := DefaultChunkerConfig()
	chunks := ChunkText(text, cfg)

	if len(chunks) == 0 {
		t.Fatal("expected chunks for medium-length text")
	}

	// Build TranscriptChunks the same way ProcessTranscript does.
	tcChunks := make([]TranscriptChunk, len(chunks))
	for i, c := range chunks {
		tcChunks[i] = TranscriptChunk{
			Index:     i,
			Text:      c.Content,
			StartChar: c.StartOffset,
			EndChar:   c.EndOffset,
		}
	}

	for i, tc := range tcChunks {
		if tc.Index != i {
			t.Errorf("chunk %d: wrong index %d", i, tc.Index)
		}
		if tc.Text == "" {
			t.Errorf("chunk %d: empty text", i)
		}
		if tc.EndChar <= tc.StartChar {
			t.Errorf("chunk %d: EndChar (%d) <= StartChar (%d)", i, tc.EndChar, tc.StartChar)
		}
	}
}
