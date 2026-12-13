package engine

import (
	"strings"
	"testing"
)

func TestStripExtractionFurnitureCharacterization(t *testing.T) {
	long := "This sentence is long enough to count as an extraction duplicate line."
	farm := "## Related\n" + strings.Repeat("- [Link](https://example.com/page)\n", 8) + "\nProse after the nav block stays."
	tests := []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"blank lines only", "\n\n  \n", "\n\n"},
		{"adjacent long duplicate collapsed", long + "\n" + long + "\nNext line.", long + "\nNext line."},
		{"short duplicate kept", "Yes.\nYes.\nNext line.", "Yes.\nYes.\nNext line."},
		{"twin repeat collapsed", long + " " + long + "\nTail.", long + "\nTail."},
		{"link-farm heading dropped", "Intro paragraph here.\n\n" + farm, "Intro paragraph here.\n\nProse after the nav block stays."},
		{"heading with prose kept", "## Overview\nReal prose under the heading that is not a link list.\n", "## Overview\nReal prose under the heading that is not a link list.\n"},
		{"pipe table kept", "| a | b |\n|---|---|\n| 1 | 2 |\n", "| a | b |\n| 1 | 2 |\n"},
		{"unicode prose kept", "Привет, мир — это строка с юникодом и эмодзи 🙂.\nВторая строка.", "Привет, мир — это строка с юникодом и эмодзи 🙂.\nВторая строка."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripExtractionFurniture(tt.in); got != tt.want {
				t.Fatalf("stripExtractionFurniture() = %q, want %q", got, tt.want)
			}
		})
	}
}
