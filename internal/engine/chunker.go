package engine

import "strings"

// Chunk represents a piece of text with position and index.
type Chunk struct {
	Content     string
	Index       int
	StartOffset int
	EndOffset   int
}

// ChunkerConfig controls text splitting.
type ChunkerConfig struct {
	ChunkSize    int // target chars per chunk
	ChunkOverlap int // overlap between chunks
	MinChunkSize int // drop chunks smaller than this
}

// DefaultChunkerConfig returns sensible defaults for transcript chunking.
// ChunkSize=1000 chars ≈ 250 tokens — fits multilingual-e5-large's 256-token
// window without truncation. Larger chunks force multi-pass embedding (~3-5x
// latency increase on ARM CPU).
func DefaultChunkerConfig() ChunkerConfig {
	return ChunkerConfig{ChunkSize: 1000, ChunkOverlap: 100, MinChunkSize: 150}
}

// Transcript-optimized separators: sentences first, then structure, then words.
var transcriptSeparators = []string{". ", "? ", "! ", "\n\n", "\n", " "}

// ChunkText splits text into overlapping chunks.
func ChunkText(text string, cfg ChunkerConfig) []Chunk {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	raw := splitText(text, transcriptSeparators, cfg, 0)
	merged := mergeWithOverlap(raw, cfg.ChunkOverlap)
	for i := range merged {
		merged[i].Index = i
	}
	return merged
}

// splitText recursively splits text using the first matching separator,
// accumulating pieces until they reach ChunkSize, then recursing with
// finer separators for oversized pieces.
func splitText(text string, separators []string, cfg ChunkerConfig, baseOffset int) []Chunk {
	if len(text) == 0 {
		return nil
	}
	if len(text) <= cfg.ChunkSize {
		return smallTextChunk(text, cfg, baseOffset)
	}

	// Find first separator that exists in text.
	sepIdx := firstSeparatorIndex(text, separators)

	// No separator found — force split at ChunkSize boundary.
	if sepIdx == -1 {
		return forceSplitText(text, cfg, baseOffset)
	}

	return splitTextBySeparator(text, separators, sepIdx, cfg, baseOffset)
}

func smallTextChunk(text string, cfg ChunkerConfig, baseOffset int) []Chunk {
	if len(strings.TrimSpace(text)) < cfg.MinChunkSize {
		return nil
	}
	return []Chunk{{
		Content:     text,
		StartOffset: baseOffset,
		EndOffset:   baseOffset + len(text),
	}}
}

func firstSeparatorIndex(text string, separators []string) int {
	for i, sep := range separators {
		if strings.Contains(text, sep) {
			return i
		}
	}
	return -1
}

func forceSplitText(text string, cfg ChunkerConfig, baseOffset int) []Chunk {
	var chunks []Chunk
	for offset := 0; offset < len(text); {
		end := offset + cfg.ChunkSize
		if end > len(text) {
			end = len(text)
		}
		piece := text[offset:end]
		if len(strings.TrimSpace(piece)) >= cfg.MinChunkSize {
			chunks = append(chunks, Chunk{
				Content:     piece,
				StartOffset: baseOffset + offset,
				EndOffset:   baseOffset + end,
			})
		}
		offset = end
	}
	return chunks
}

type chunkAccumulator struct {
	chunks   []Chunk
	buf      strings.Builder
	bufStart int
}

func (a *chunkAccumulator) flush(minChunkSize int) {
	if a.buf.Len() == 0 {
		return
	}
	content := a.buf.String()
	if len(strings.TrimSpace(content)) >= minChunkSize {
		a.chunks = append(a.chunks, Chunk{
			Content:     content,
			StartOffset: a.bufStart,
			EndOffset:   a.bufStart + len(content),
		})
	}
	a.buf.Reset()
}

func splitTextBySeparator(text string, separators []string, sepIdx int, cfg ChunkerConfig, baseOffset int) []Chunk {
	sep := separators[sepIdx]
	parts := strings.Split(text, sep)
	acc := chunkAccumulator{bufStart: baseOffset}

	offset := baseOffset
	for i, part := range parts {
		// Reconstruct the piece with separator (except after last part).
		piece := part
		if i < len(parts)-1 {
			piece += sep
		}

		// If adding this piece would exceed ChunkSize, flush buffer first.
		if acc.buf.Len() > 0 && acc.buf.Len()+len(piece) > cfg.ChunkSize {
			acc.flush(cfg.MinChunkSize)
			acc.bufStart = offset
		}

		// If single piece exceeds ChunkSize, recurse with finer separators.
		if len(piece) > cfg.ChunkSize && sepIdx+1 < len(separators) {
			// Flush any buffered content first.
			acc.flush(cfg.MinChunkSize)
			sub := splitText(piece, separators[sepIdx+1:], cfg, offset)
			acc.chunks = append(acc.chunks, sub...)
			offset += len(piece)
			acc.bufStart = offset
			continue
		}

		acc.buf.WriteString(piece)
		offset += len(piece)
	}

	// Flush remaining buffer.
	acc.flush(cfg.MinChunkSize)
	return acc.chunks
}

// mergeWithOverlap prepends up to overlap chars from the previous chunk
// to each subsequent chunk.
func mergeWithOverlap(chunks []Chunk, overlap int) []Chunk {
	if len(chunks) <= 1 || overlap <= 0 {
		return chunks
	}

	result := make([]Chunk, len(chunks))
	result[0] = chunks[0]

	for i := 1; i < len(chunks); i++ {
		prev := chunks[i-1].Content
		overlapSize := overlap
		if overlapSize > len(prev) {
			overlapSize = len(prev)
		}
		prefix := prev[len(prev)-overlapSize:]
		result[i] = Chunk{
			Content:     prefix + chunks[i].Content,
			StartOffset: chunks[i].StartOffset - overlapSize,
			EndOffset:   chunks[i].EndOffset,
		}
	}

	return result
}
