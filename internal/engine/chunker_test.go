package engine

import (
	"strings"
	"testing"
)

func TestChunkText_Empty(t *testing.T) {
	cfg := DefaultChunkerConfig()

	tests := []struct {
		name  string
		input string
	}{
		{"empty string", ""},
		{"whitespace only", "   \n\t  "},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ChunkText(tt.input, cfg)
			if result != nil {
				t.Errorf("expected nil, got %d chunks", len(result))
			}
		})
	}
}

func TestChunkText_ShortText(t *testing.T) {
	cfg := DefaultChunkerConfig()
	text := "This is a short transcript about Go programming and concurrency patterns that demonstrates chunking behavior in text processing systems for search engines."

	chunks := ChunkText(text, cfg)
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(chunks))
	}
	if chunks[0].Content != text {
		t.Errorf("expected content %q, got %q", text, chunks[0].Content)
	}
	if chunks[0].Index != 0 {
		t.Errorf("expected index 0, got %d", chunks[0].Index)
	}
	if chunks[0].StartOffset != 0 {
		t.Errorf("expected StartOffset 0, got %d", chunks[0].StartOffset)
	}
	if chunks[0].EndOffset != len(text) {
		t.Errorf("expected EndOffset %d, got %d", len(text), chunks[0].EndOffset)
	}
}

func TestChunkText_MultipleSentences(t *testing.T) {
	cfg := ChunkerConfig{ChunkSize: 100, ChunkOverlap: 0, MinChunkSize: 10}

	// Build text with sentences that will exceed ChunkSize.
	sentences := []string{
		"First sentence about databases. ",
		"Second sentence about caching. ",
		"Third sentence about networking. ",
		"Fourth sentence about security. ",
		"Fifth sentence about performance. ",
	}
	text := strings.Join(sentences, "")

	chunks := ChunkText(text, cfg)
	if len(chunks) < 2 {
		t.Fatalf("expected at least 2 chunks, got %d", len(chunks))
	}

	// Verify indices are sequential.
	for i, c := range chunks {
		if c.Index != i {
			t.Errorf("chunk %d: expected Index %d, got %d", i, i, c.Index)
		}
	}

	// Verify all original text is covered (no overlap mode).
	var reconstructed strings.Builder
	for _, c := range chunks {
		reconstructed.WriteString(c.Content)
	}
	if reconstructed.String() != text {
		t.Errorf("reconstructed text does not match original")
	}
}

func TestChunkText_Overlap(t *testing.T) {
	cfg := ChunkerConfig{ChunkSize: 80, ChunkOverlap: 20, MinChunkSize: 10}

	text := "Alpha sentence here. Beta sentence here. Gamma sentence here. Delta sentence here. Epsilon sentence here."

	chunks := ChunkText(text, cfg)
	if len(chunks) < 2 {
		t.Fatalf("expected at least 2 chunks for overlap test, got %d", len(chunks))
	}

	// For each pair of adjacent chunks, the beginning of chunk[i+1]
	// should contain the tail of chunk[i] (before overlap was applied).
	for i := 1; i < len(chunks); i++ {
		prev := chunks[i-1].Content
		curr := chunks[i].Content

		// The overlap prefix of curr should match the tail of prev.
		overlapSize := cfg.ChunkOverlap
		if overlapSize > len(prev) {
			overlapSize = len(prev)
		}
		expectedPrefix := prev[len(prev)-overlapSize:]
		if !strings.HasPrefix(curr, expectedPrefix) {
			t.Errorf("chunk %d does not start with overlap from chunk %d\nexpected prefix: %q\ngot start: %q",
				i, i-1, expectedPrefix, curr[:min(len(curr), overlapSize+10)])
		}
	}
}

func TestChunkText_LargeText(t *testing.T) {
	cfg := DefaultChunkerConfig()

	// Generate ~10000 chars of text.
	var b strings.Builder
	sentence := "This is a test sentence for chunking verification. "
	for b.Len() < 10000 {
		b.WriteString(sentence)
	}
	text := b.String()

	chunks := ChunkText(text, cfg)
	if len(chunks) == 0 {
		t.Fatal("expected chunks for large text, got none")
	}

	maxAllowed := cfg.ChunkSize + cfg.ChunkOverlap
	for i, c := range chunks {
		if len(c.Content) > maxAllowed {
			t.Errorf("chunk %d exceeds max size: %d > %d", i, len(c.Content), maxAllowed)
		}
		if c.Index != i {
			t.Errorf("chunk %d: expected Index %d, got %d", i, i, c.Index)
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestChunkText_SingleSentence(t *testing.T) {
	// Use a config with MinChunkSize small enough to keep short text.
	cfg := ChunkerConfig{ChunkSize: 2500, ChunkOverlap: 250, MinChunkSize: 10}
	text := "Just one single sentence without any period at the end"
	chunks := ChunkText(text, cfg)
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk for single sentence, got %d", len(chunks))
	}
	if chunks[0].Content != text {
		t.Errorf("expected content to match input exactly")
	}
}

func TestChunkText_OnlySpaces(t *testing.T) {
	cfg := DefaultChunkerConfig()
	text := "              "
	chunks := ChunkText(text, cfg)
	if chunks != nil {
		t.Errorf("expected nil for spaces-only string, got %d chunks", len(chunks))
	}
}

func TestChunkText_NoSentenceBreaks(t *testing.T) {
	cfg := ChunkerConfig{ChunkSize: 100, ChunkOverlap: 0, MinChunkSize: 10}
	var b strings.Builder
	for b.Len() < 300 {
		b.WriteString("word ")
	}
	text := b.String()

	chunks := ChunkText(text, cfg)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks for long text without sentence breaks, got %d", len(chunks))
	}
}

func TestChunkText_ExactlyChunkSize(t *testing.T) {
	cfg := ChunkerConfig{ChunkSize: 200, ChunkOverlap: 0, MinChunkSize: 10}
	text := strings.Repeat("a", cfg.ChunkSize)
	chunks := ChunkText(text, cfg)
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk for text exactly ChunkSize, got %d", len(chunks))
	}
	if len(chunks[0].Content) != cfg.ChunkSize {
		t.Errorf("expected chunk length %d, got %d", cfg.ChunkSize, len(chunks[0].Content))
	}
}

func TestChunkText_ChunkSizePlusOne(t *testing.T) {
	cfg := ChunkerConfig{ChunkSize: 200, ChunkOverlap: 20, MinChunkSize: 10}
	// Use spaces so the splitter can find word boundaries.
	var b strings.Builder
	for b.Len() < cfg.ChunkSize+50 {
		b.WriteString("word ")
	}
	text := b.String()
	chunks := ChunkText(text, cfg)
	if len(chunks) < 2 {
		t.Fatalf("expected at least 2 chunks for text exceeding ChunkSize, got %d", len(chunks))
	}
}
