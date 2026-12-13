package engine

import "testing"

// testMaxFetchURLs is the value we inject into cfg.MaxFetchURLs in these tests.
// Matches defaultMaxFetchURLs (8) from the main package — we can't import it
// directly since it lives in package main, so we use the same literal.
const testMaxFetchURLs = 8

// TestResolveFetchLimits_BoardDiscovery verifies that BoardDiscovery=true raises
// both maxDomain and maxFetchURLs beyond the normal defaults, while a plain
// opts with no flags produces the standard caps.
//
// Falsification: if the BoardDiscovery branch is removed from resolveFetchLimits,
// the board-discovery cases will fail because maxDomain and maxFetchURLs will
// stay at the normal values (2 and testMaxFetchURLs).
func TestResolveFetchLimits_BoardDiscovery(t *testing.T) {
	// Seed a minimal config so cfg.MaxFetchURLs is predictable.
	prevCfg := cfg
	cfg = Config{MaxFetchURLs: testMaxFetchURLs}
	defer func() { cfg = prevCfg }()

	t.Run("normal query has default caps", func(t *testing.T) {
		maxDomain, maxFetchURLs := resolveFetchLimits(PipelineOpts{})
		if maxDomain != 2 {
			t.Errorf("normal: want maxDomain=2, got %d", maxDomain)
		}
		if maxFetchURLs != testMaxFetchURLs {
			t.Errorf("normal: want maxFetchURLs=%d, got %d", testMaxFetchURLs, maxFetchURLs)
		}
	})

	t.Run("board-discovery raises per-domain cap", func(t *testing.T) {
		maxDomain, _ := resolveFetchLimits(PipelineOpts{BoardDiscovery: true})
		// Must be > 2 (the normal cap) so same-host board results survive dedup.
		if maxDomain <= 2 {
			t.Errorf("board-discovery: want maxDomain > 2, got %d", maxDomain)
		}
	})

	t.Run("board-discovery raises fetch-URL cap", func(t *testing.T) {
		_, maxFetchURLs := resolveFetchLimits(PipelineOpts{BoardDiscovery: true})
		// Must be > testMaxFetchURLs=8 so the pool isn't truncated before CE.
		if maxFetchURLs <= testMaxFetchURLs {
			t.Errorf("board-discovery: want maxFetchURLs > %d, got %d", testMaxFetchURLs, maxFetchURLs)
		}
	})

	t.Run("board-discovery per-domain cap >= fetch-URL cap", func(t *testing.T) {
		maxDomain, maxFetchURLs := resolveFetchLimits(PipelineOpts{BoardDiscovery: true})
		// maxDomain must be at least maxFetchURLs; otherwise domain-dedup still
		// truncates results before the pool cap matters.
		if maxDomain < maxFetchURLs {
			t.Errorf("board-discovery: want maxDomain >= maxFetchURLs (%d), got maxDomain=%d", maxFetchURLs, maxDomain)
		}
	})

	t.Run("normal query parity - MaxPerDomain override respected", func(t *testing.T) {
		// A caller that sets MaxPerDomain=5 on a normal query should get exactly
		// 5 — not the board-discovery relaxed value.
		maxDomain, _ := resolveFetchLimits(PipelineOpts{MaxPerDomain: 5})
		if maxDomain != 5 {
			t.Errorf("normal with MaxPerDomain=5: want 5, got %d", maxDomain)
		}
	})

	t.Run("deep-mode caps unchanged without board-discovery", func(t *testing.T) {
		maxDomain, maxFetchURLs := resolveFetchLimits(PipelineOpts{Depth: "deep"})
		wantDomain := max(2, deepDomainMin)
		wantFetch := testMaxFetchURLs * 3 / 2
		if maxDomain != wantDomain {
			t.Errorf("deep: want maxDomain=%d, got %d", wantDomain, maxDomain)
		}
		if maxFetchURLs != wantFetch {
			t.Errorf("deep: want maxFetchURLs=%d, got %d", wantFetch, maxFetchURLs)
		}
	})
}

// TestDeduplicateAndLimit_BoardDiscovery verifies that with BoardDiscovery caps,
// multiple results from the same ATS board host survive domain dedup, whereas
// with normal caps (maxDomain=2) only 2 from that host survive.
//
// Falsification: removing the BoardDiscovery branch from resolveFetchLimits
// means the board-discovery invocation will use maxDomain=2, causing only 2
// results from jobs.lever.co to survive — the assertion "got 5 from lever" fails.
func TestDeduplicateAndLimit_BoardDiscovery(t *testing.T) {
	prevCfg := cfg
	cfg = Config{MaxFetchURLs: testMaxFetchURLs}
	defer func() { cfg = prevCfg }()

	// 5 results all from jobs.lever.co (simulates ATS board-host query).
	leverResults := []SearxngResult{
		{Title: "job1", URL: "https://jobs.lever.co/acme/1"},
		{Title: "job2", URL: "https://jobs.lever.co/acme/2"},
		{Title: "job3", URL: "https://jobs.lever.co/beta/1"},
		{Title: "job4", URL: "https://jobs.lever.co/gamma/1"},
		{Title: "job5", URL: "https://jobs.lever.co/delta/1"},
	}

	t.Run("normal caps drop lever results to 2", func(t *testing.T) {
		maxDomain, maxFetchURLs := resolveFetchLimits(PipelineOpts{})
		got := deduplicateAndLimitWithOpts(leverResults, maxDomain, maxFetchURLs, false)
		leverCount := 0
		for _, r := range got {
			leverCount++
			_ = r
		}
		if leverCount > 2 {
			t.Errorf("normal: expected ≤2 lever results from domain cap, got %d", leverCount)
		}
	})

	t.Run("board-discovery caps allow all 5 lever results", func(t *testing.T) {
		maxDomain, maxFetchURLs := resolveFetchLimits(PipelineOpts{BoardDiscovery: true})
		got := deduplicateAndLimitWithOpts(leverResults, maxDomain, maxFetchURLs, false)
		if len(got) < 5 {
			t.Errorf("board-discovery: expected all 5 lever results to survive, got %d", len(got))
		}
	})
}
