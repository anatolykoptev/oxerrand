package sources

import "testing"

// TestParseViewCount verifies parseViewCount handles all expected YouTube view-count formats.
// See: scrape path authority signal (P1).
func TestParseViewCount(t *testing.T) {
	cases := []struct {
		input string
		want  int64
	}{
		{"1,234 views", 1_234},
		{"1.2M views", 1_200_000},
		{"15K views", 15_000},
		{"2.3B views", 2_300_000_000},
		{"No views", 0},
		{"", 0},
		{"1 view", 1},
		{"1,234,567 views", 1_234_567},
		{"watching", 0}, // live stream audience — not a view count
		{"100K views", 100_000},
		{"999 views", 999},
	}
	for _, tc := range cases {
		got := parseViewCount(tc.input)
		if got != tc.want {
			t.Errorf("parseViewCount(%q) = %d, want %d", tc.input, got, tc.want)
		}
	}
}
