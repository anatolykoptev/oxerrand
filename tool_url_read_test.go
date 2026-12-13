package main

import "testing"

// TestResolveURLReadMaxLength covers the max_length default/clamp contract:
// unspecified (<=0) falls back to urlReadDefaultMaxLength (4000, down from the
// old 10000 — the dominant per-call token sink for multi-URL sweeps), a
// caller-supplied value in range passes through unchanged, and any value
// above urlReadHardMaxLength (20000) is clamped — making "don't dump the
// whole page" an enforced bound, not just advisory.
func TestResolveURLReadMaxLength(t *testing.T) {
	tests := []struct {
		name      string
		requested int
		want      int
	}{
		{"unset_falls_back_to_default", 0, urlReadDefaultMaxLength},
		{"negative_falls_back_to_default", -1, urlReadDefaultMaxLength},
		{"default_is_4000_not_old_10000", 0, 4000},
		{"in_range_passthrough", 8000, 8000},
		{"at_hard_cap_passthrough", urlReadHardMaxLength, urlReadHardMaxLength},
		{"above_hard_cap_clamped", 1_000_000, urlReadHardMaxLength},
		{"just_above_hard_cap_clamped", urlReadHardMaxLength + 1, urlReadHardMaxLength},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveURLReadMaxLength(tt.requested); got != tt.want {
				t.Fatalf("resolveURLReadMaxLength(%d) = %d, want %d", tt.requested, got, tt.want)
			}
		})
	}
}
