package main

import "testing"

// CE_OFFTOPIC_MIN is read from the environment; unset falls back to 0.20
// (equal to CE_DEEP_FETCH_MIN, so the soft floor is off).
// Mutation: config.go resolveCEOffTopicMin — read "CE_DEEP_FETCH_MIN" instead
// of "CE_OFFTOPIC_MIN" (env case) or change defaultCEOffTopicMin (default case).
func TestResolveCEOffTopicMin(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv("CE_OFFTOPIC_MIN", "")
		if got := resolveCEOffTopicMin(); got != 0.20 {
			t.Fatalf("default = %v, want 0.20", got)
		}
	})
	t.Run("env", func(t *testing.T) {
		t.Setenv("CE_OFFTOPIC_MIN", "0.5")
		if got := resolveCEOffTopicMin(); got != 0.5 {
			t.Fatalf("env = %v, want 0.5", got)
		}
	})
}

// CE_OFFTOPIC_MIN outside [0,1] is clamped: CE scores lie in [0,1], so a
// floor above 1 would empty the answer pool and a floor below 0 would never
// drop anything. NaN falls back to the default.
// Mutation: config.go resolveCEOffTopicMin — drop the clamp (or the NaN
// guard) and these cases fail.
func TestResolveCEOffTopicMinClamp(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want float32
	}{
		{"above one clamps to 1", "1.5", 1.0},
		{"below zero clamps to 0", "-0.5", 0.0},
		{"NaN falls back to default", "NaN", 0.20},
		{"boundary zero kept", "0", 0.0},
		{"boundary one kept", "1", 1.0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CE_OFFTOPIC_MIN", tc.env)
			if got := resolveCEOffTopicMin(); got != tc.want {
				t.Fatalf("env %q = %v, want %v", tc.env, got, tc.want)
			}
		})
	}
}
