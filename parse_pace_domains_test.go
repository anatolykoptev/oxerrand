package main

// parse_pace_domains_test.go — RED-then-GREEN tests for F4: silent_downgrade
// in the OX_FETCH_PACE_DOMAINS parser.
//
// Falsification contract:
//   (1) TestParseOxFetchPaceDomains_BadValueSkipped: restore atoiSafe → "8s"
//       parses to 0, entry added with PaceSpec{0,0} → RED.
//   (2) TestParseOxFetchPaceDomains_NegativeAndOverflow: restore atoiSafe →
//       negative/overflow accepted → RED.
//   (3) TestParseOxFetchPaceDomains_ValidSpecs: regression guard for the happy
//       path.

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// TestParseOxFetchPaceDomains_BadValueSkipped verifies that a bad value like
// "8s" (or "8000ms") produces a warning and leaves the entry OUT of the spec
// map — not a silently-disabled PaceSpec{0,0}.
//
// Mutation: restore atoiSafe → "8s" parses to 0, entry added with
// PaceSpec{0,0} → RED.
func TestParseOxFetchPaceDomains_BadValueSkipped(t *testing.T) {
	var buf strings.Builder
	origDefault := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origDefault) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))

	// "8s" is not a valid integer — must be skipped, not parsed to 0.
	specs := parseOxFetchPaceDomains("search.brave.com=8s:7s")
	if _, ok := specs["search.brave.com"]; ok {
		t.Fatalf("bad value '8s:7s' must be skipped, not silently parsed to PaceSpec{0,0}; " +
			"got entry in map — restore atoiSafe to see RED")
	}
	if len(specs) != 0 {
		t.Fatalf("expected empty map for all-bad input; got %d entries: %v", len(specs), specs)
	}
	output := buf.String()
	if !strings.Contains(output, "skipping") {
		t.Fatalf("expected a warning for the bad value; got: %s", output)
	}
	// The startup log must NOT claim a paced domain for the skipped entry.
	if strings.Contains(output, "effective spec") {
		t.Fatalf("must not log 'effective spec' for a skipped entry; got: %s", output)
	}
}

// TestParseOxFetchPaceDomains_NegativeAndOverflow verifies that negative and
// overflowing values are both rejected.
//
// Mutation: restore atoiSafe → negative wraps/accepts, overflow wraps negative
// → RED.
func TestParseOxFetchPaceDomains_NegativeAndOverflow(t *testing.T) {
	origDefault := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origDefault) })
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelWarn})))

	cases := []string{
		"search.brave.com=-100:200",               // negative min
		"search.brave.com=100:-200",               // negative jitter
		"search.brave.com=99999999999999999999:0", // overflow
	}
	for _, tc := range cases {
		specs := parseOxFetchPaceDomains(tc)
		if _, ok := specs["search.brave.com"]; ok {
			t.Fatalf("input %q must be rejected (negative/overflow); got entry in map — "+
				"restore atoiSafe to see RED", tc)
		}
	}
}

// TestParseOxFetchPaceDomains_ValidSpecs verifies that valid specs still parse
// correctly — a regression guard so the F4 fix doesn't break the happy path.
func TestParseOxFetchPaceDomains_ValidSpecs(t *testing.T) {
	origDefault := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origDefault) })
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelWarn})))

	specs := parseOxFetchPaceDomains("search.brave.com=8000:7000,html.duckduckgo.com=500")
	if s, ok := specs["search.brave.com"]; !ok {
		t.Fatal("search.brave.com must be in the map")
	} else if s.Min != 8*time.Second || s.Jitter != 7*time.Second {
		t.Fatalf("search.brave.com: expected 8s/7s, got %v/%v", s.Min, s.Jitter)
	}
	if s, ok := specs["html.duckduckgo.com"]; !ok {
		t.Fatal("html.duckduckgo.com must be in the map")
	} else if s.Min != 500*time.Millisecond || s.Jitter != 0 {
		t.Fatalf("html.duckduckgo.com: expected 500ms/0, got %v/%v", s.Min, s.Jitter)
	}
}

// TestParseOxFetchPaceDomains_EffectiveSpecLogged verifies that the effective
// per-domain spec is logged at startup — not just a count. A count cannot
// contradict itself; the specs can (F4: startup logged paced_domains=1
// confirming the wrong state).
func TestParseOxFetchPaceDomains_EffectiveSpecLogged(t *testing.T) {
	var buf strings.Builder
	origDefault := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origDefault) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))

	parseOxFetchPaceDomains("search.brave.com=8000:7000")
	output := buf.String()
	if !strings.Contains(output, "effective spec") {
		t.Fatalf("expected 'effective spec' log line; got: %s", output)
	}
	if !strings.Contains(output, "search.brave.com") {
		t.Fatalf("expected domain in log; got: %s", output)
	}
}
