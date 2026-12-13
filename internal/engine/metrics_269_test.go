package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	engmetrics "github.com/anatolykoptev/go-engine/metrics"
	search "github.com/anatolykoptev/go-engine/search"
)

// LateExtra supplements that miss their window are dropped from the fusion —
// previously log-only, so a chronically-slow supplement (e.g. YouTube/API leg)
// was invisible in metrics (issue #269).
//
// Mutation that must turn it RED: remove IncrCollectLateExtrasDropped() from
// the lateTimer.C branch in pipeline_sources.go → the counter stays 0 while
// the drop still happens → assertion fails.
func TestCollect_LateExtrasDropped_IncrementsMetric(t *testing.T) {
	cleanupFetchers := setupMinimalFetchers(t)
	t.Cleanup(cleanupFetchers)

	origCfg := cfg
	origReg := reg
	t.Cleanup(func() {
		cfg = origCfg
		reg = origReg
	})
	reg = engmetrics.New()

	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""

	stubDirectFn(t, []SearxngResult{
		{Title: "Doc A", URL: "https://a.example.com", Content: "content"},
	}, search.DirectStats{Attempted: 1, OK: 1, Failed: 0, Empty: 0})

	// A supplement that never delivers within the window.
	late := make(chan []SearxngResult)
	defer close(late)

	_, err := Collect(context.Background(), "q", "all", CollectOpts{
		Caller:        CallerResearch,
		LateExtra:     late,
		LateExtraWait: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Collect must tolerate a dropped late supplement: %v", err)
	}

	if got := reg.Snapshot()[MetricCollectLateExtrasDropped]; got != 1 {
		t.Errorf("collect_late_extras_dropped_total = %d, want 1 — the drop path is not counted", got)
	}
}

// A supplement that arrives in time is NOT a drop — guards the counter
// against over-counting (the complement of the drop assertion).
func TestCollect_LateExtrasInTime_NotCountedAsDropped(t *testing.T) {
	cleanupFetchers := setupMinimalFetchers(t)
	t.Cleanup(cleanupFetchers)

	origCfg := cfg
	origReg := reg
	t.Cleanup(func() {
		cfg = origCfg
		reg = origReg
	})
	reg = engmetrics.New()

	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""

	stubDirectFn(t, []SearxngResult{
		{Title: "Doc A", URL: "https://a.example.com", Content: "content"},
	}, search.DirectStats{Attempted: 1, OK: 1, Failed: 0, Empty: 0})

	late := make(chan []SearxngResult, 1)
	late <- []SearxngResult{{Title: "Late", URL: "https://late.example.com", Content: "late"}}

	_, err := Collect(context.Background(), "q", "all", CollectOpts{
		Caller:        CallerResearch,
		LateExtra:     late,
		LateExtraWait: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := reg.Snapshot()[MetricCollectLateExtrasDropped]; got != 0 {
		t.Errorf("on-time supplement counted as dropped: %d", got)
	}
}

// The low-sources share needs both counters: every completed call bumps
// research_answers_total; calls returning <2 sources also bump
// research_low_sources_total (issue #269).
//
// Mutation that must turn it RED: drop the len(out.Sources) < 2 check in
// RunSearchPipeline → low_sources stays 0 on a 1-source answer → RED.
func TestRunSearchPipeline_AnswerAndLowSourcesCounters(t *testing.T) {
	_, cleanupLLM := wireLLMForDegrade(t)
	t.Cleanup(cleanupLLM)

	origFn := collectDirectFn
	origCfg := cfg
	t.Cleanup(func() {
		collectDirectFn = origFn
		cfg = origCfg
	})

	cfg.ResearchDisableLLM = true
	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""
	cfg.RequirePositiveCE = false
	cfg.MinTopScore = 0
	cfg.MaxFetchURLs = 8
	cfg.MaxContentChars = 6000
	cfg.FetchTimeout = 50 * time.Millisecond

	before := reg.Snapshot()

	// One result → answer with 1 source → low-sources must fire.
	collectDirectFn = func(_ context.Context, _, _, _ string) ([]SearxngResult, search.DirectStats) {
		return []SearxngResult{
			{Title: "Doc A", URL: "https://a.example.com", Content: "content about alpha"},
		}, search.DirectStats{Attempted: 1, OK: 1, Failed: 0, Empty: 0}
	}
	out, err := RunSearchPipeline(context.Background(), "alpha one-source query", PipelineOpts{})
	if err != nil {
		t.Fatalf("pipeline: %v", err)
	}
	if len(out.Sources) != 1 {
		t.Fatalf("test premise broken — want exactly 1 source, got %d", len(out.Sources))
	}

	after1 := reg.Snapshot()
	if got := after1[MetricResearchAnswers] - before[MetricResearchAnswers]; got != 1 {
		t.Errorf("research_answers_total delta = %d, want 1", got)
	}
	if got := after1[MetricResearchLowSources] - before[MetricResearchLowSources]; got != 1 {
		t.Errorf("research_low_sources_total delta = %d, want 1 for a 1-source answer", got)
	}

	// Two results → NOT low-sources.
	collectDirectFn = func(_ context.Context, _, _, _ string) ([]SearxngResult, search.DirectStats) {
		return []SearxngResult{
			{Title: "Doc A", URL: "https://a.example.com", Content: "content about alpha"},
			{Title: "Doc B", URL: "https://b.example.com", Content: "content about beta"},
		}, search.DirectStats{Attempted: 2, OK: 2, Failed: 0, Empty: 0}
	}
	out, err = RunSearchPipeline(context.Background(), "alpha beta two-source query", PipelineOpts{})
	if err != nil {
		t.Fatalf("pipeline: %v", err)
	}
	if len(out.Sources) < 2 {
		t.Fatalf("test premise broken — want ≥2 sources, got %d", len(out.Sources))
	}

	after2 := reg.Snapshot()
	if got := after2[MetricResearchAnswers] - after1[MetricResearchAnswers]; got != 1 {
		t.Errorf("research_answers_total delta = %d, want 1", got)
	}
	if got := after2[MetricResearchLowSources] - after1[MetricResearchLowSources]; got != 0 {
		t.Errorf("research_low_sources_total delta = %d, want 0 for a ≥2-source answer", got)
	}
}

// Labelled research counters (no_relevant, iterate, tier, skip_decision,
// ce_*, fetch_urls, top_*) were registry-known but FormatMetrics never
// printed them — the dynamic dump only covered a fixed prefix list
// (issue #269).
//
// Mutation that must turn it RED: remove "research_" / "raw_search_" from
// the FormatMetrics prefix scan → Incr'd labelled lines vanish → RED.
func TestFormatMetrics_SurfacesLabelledResearchCounters(t *testing.T) {
	origReg := reg
	t.Cleanup(func() { reg = origReg })
	reg = engmetrics.New()

	IncrResearchNoRelevant("below_min_score")
	IncrResearchIterate("ran")
	IncrResearchTier("deep", false)

	out := FormatMetrics()
	for _, want := range []string{
		"research_no_relevant_total{reason=below_min_score} 1",
		"research_iterate_total{outcome=ran} 1",
		"research_tier_total{tier=deep,ce_enabled=false} 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("FormatMetrics missing %q\n--- output ---\n%s", want, out)
		}
	}

	// Fixed-list keys must not be emitted twice via the prefix scan.
	if got := strings.Count(out, MetricResearchLLMFallback+" "); got > 1 {
		t.Errorf("research_llm_fallback_total emitted %d times — dedup broken", got)
	}
}
