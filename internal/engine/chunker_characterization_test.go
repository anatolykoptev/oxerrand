package engine

import (
	"reflect"
	"testing"
)

func TestSplitTextCharacterization(t *testing.T) {
	tests := []struct {
		name       string
		text       string
		separators []string
		cfg        ChunkerConfig
		baseOffset int
		want       []Chunk
	}{
		{
			name:       "empty input",
			text:       "",
			separators: []string{" "},
			cfg:        ChunkerConfig{ChunkSize: 10, MinChunkSize: 1},
			want:       nil,
		},
		{
			name:       "short whitespace dropped",
			text:       " \t\n",
			separators: []string{" "},
			cfg:        ChunkerConfig{ChunkSize: 10, MinChunkSize: 1},
			want:       nil,
		},
		{
			name:       "short unicode retained with base offset",
			text:       "héllo",
			separators: []string{" "},
			cfg:        ChunkerConfig{ChunkSize: 10, MinChunkSize: 1},
			baseOffset: 40,
			want: []Chunk{{
				Content:     "héllo",
				StartOffset: 40,
				EndOffset:   46,
			}},
		},
		{
			name:       "forced byte split can split utf8 sequences",
			text:       "ééééééééééé",
			separators: []string{" "},
			cfg:        ChunkerConfig{ChunkSize: 9, MinChunkSize: 1},
			want: []Chunk{
				{Content: "éééé\xc3", StartOffset: 0, EndOffset: 9},
				{Content: "\xa9éééé", StartOffset: 9, EndOffset: 18},
				{Content: "éé", StartOffset: 18, EndOffset: 22},
			},
		},
		{
			name:       "buffer flushes before piece that would exceed size",
			text:       "aaaaa. bbbbb. ccccc.",
			separators: []string{". "},
			cfg:        ChunkerConfig{ChunkSize: 19, MinChunkSize: 5},
			want: []Chunk{
				{Content: "aaaaa. bbbbb. ", StartOffset: 0, EndOffset: 14},
				{Content: "ccccc.", StartOffset: 14, EndOffset: 20},
			},
		},
		{
			name:       "oversized piece recurses into finer separators",
			text:       "alpha beta gamma. short",
			separators: []string{". ", " "},
			cfg:        ChunkerConfig{ChunkSize: 12, MinChunkSize: 2},
			want: []Chunk{
				{Content: "alpha beta ", StartOffset: 0, EndOffset: 11},
				{Content: "gamma. ", StartOffset: 11, EndOffset: 18},
				{Content: "short", StartOffset: 18, EndOffset: 23},
			},
		},
		{
			name:       "oversized piece without finer separator is kept whole",
			text:       "abcdefghij. xy",
			separators: []string{". "},
			cfg:        ChunkerConfig{ChunkSize: 10, MinChunkSize: 2},
			want: []Chunk{
				{Content: "abcdefghij. ", StartOffset: 0, EndOffset: 12},
				{Content: "xy", StartOffset: 12, EndOffset: 14},
			},
		},
		{
			name:       "first separator in list wins over earlier newline",
			text:       "one\ntwo three. four",
			separators: []string{". ", "\n"},
			cfg:        ChunkerConfig{ChunkSize: 16, MinChunkSize: 2},
			want: []Chunk{
				{Content: "one\ntwo three. ", StartOffset: 0, EndOffset: 15},
				{Content: "four", StartOffset: 15, EndOffset: 19},
			},
		},
		{
			name:       "trailing chunk below minimum is dropped",
			text:       "aaaaa. bb",
			separators: []string{". "},
			cfg:        ChunkerConfig{ChunkSize: 8, MinChunkSize: 5},
			want: []Chunk{
				{Content: "aaaaa. ", StartOffset: 0, EndOffset: 7},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitText(tt.text, tt.separators, tt.cfg, tt.baseOffset)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("splitText() mismatch\ngot:  %#v\nwant: %#v", got, tt.want)
			}
		})
	}
}
