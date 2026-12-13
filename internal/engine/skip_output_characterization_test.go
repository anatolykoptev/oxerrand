package engine

import (
	"reflect"
	"testing"
)

func TestExtractKeySentencesCharacterization(t *testing.T) {
	rankingText := "Alpha database sentence is here. Beta database search sentence is here. Gamma unrelated sentence is here. Delta search sentence is here."

	tests := []struct {
		name  string
		text  string
		query string
		maxN  int
		want  []string
	}{
		{
			name:  "empty text",
			text:  "",
			query: "database",
			maxN:  3,
			want:  nil,
		},
		{
			name:  "matches ranked by term overlap with stable tie order",
			text:  rankingText,
			query: "database search",
			maxN:  3,
			want: []string{
				"Beta database search sentence is here.",
				"Alpha database sentence is here.",
				"Delta search sentence is here.",
			},
		},
		{
			name:  "short query terms fall back to first maxN sentences",
			text:  rankingText,
			query: "go",
			maxN:  2,
			want: []string{
				"Alpha database sentence is here.",
				"Beta database search sentence is here.",
			},
		},
		{
			name:  "punctuation-only query falls back to all sentences when maxN is larger",
			text:  "First useful sentence exists. Second useful sentence exists.",
			query: "!!!",
			maxN:  10,
			want: []string{
				"First useful sentence exists.",
				"Second useful sentence exists.",
			},
		},
		{
			name:  "unicode query terms match case insensitively",
			text:  "Über caffeinated séances are discussed here. Another sentence is here.",
			query: "ÜBER",
			maxN:  1,
			want: []string{
				"Über caffeinated séances are discussed here.",
			},
		},
		{
			name:  "zero maxN returns an empty non-nil slice",
			text:  rankingText,
			query: "database",
			maxN:  0,
			want:  []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractKeySentences(tt.text, tt.query, tt.maxN)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ExtractKeySentences() mismatch\ngot:  %#v\nwant: %#v", got, tt.want)
			}
		})
	}
}
