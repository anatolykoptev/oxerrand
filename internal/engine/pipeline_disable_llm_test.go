package engine

// pipeline_disable_llm_test.go — tests for the RESEARCH_DISABLE_LLM operator
// flag: the research pipeline must return the deterministic embedding/skip
// answer WITHOUT touching the LLM chain — including when the chain would
// hard-fail (llm wired to a 5xx server).
//
// Mutation (RED): delete the `if cfg.ResearchDisableLLM` branch in
// runSearchPipeline → the pipeline routes to runLLM → the 5xx server errors
// every attempt → output becomes a degraded bundle (LLMSkipped=true,
// DegradeReason llm_unavailable) → the !LLMSkipped assertion fails → RED.

import (
	"context"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/search"
)

func TestResearchDisableLLM_SkipsChain(t *testing.T) {
	// wireLLMForDegrade points llmInst at a 5xx server: any LLM call that
	// still fires produces a degraded bundle, which is exactly what we
	// assert does NOT happen.
	_, cleanup := wireLLMForDegrade(t)
	defer cleanup()

	origFn := collectDirectFn
	t.Cleanup(func() { collectDirectFn = origFn })

	cfg.ResearchDisableLLM = true
	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""
	cfg.RequirePositiveCE = false
	cfg.MinTopScore = 0
	cfg.MaxFetchURLs = 8
	cfg.MaxContentChars = 6000
	cfg.FetchTimeout = 50 * time.Millisecond // don't burn time on real fetches

	collectDirectFn = func(_ context.Context, _, _, _ string) ([]SearxngResult, search.DirectStats) {
		return []SearxngResult{
			{Title: "Doc A", URL: "https://a.example.com", Content: "content about alpha topic"},
			{Title: "Doc B", URL: "https://b.example.com", Content: "content about beta topic"},
		}, search.DirectStats{Attempted: 2, OK: 2, Failed: 0, Empty: 0}
	}

	out, err := runSearchPipeline(context.Background(), "alpha beta test query", PipelineOpts{})
	if err != nil {
		t.Fatalf("disabled-LLM pipeline must not error: %v", err)
	}
	if out.LLMSkipped {
		t.Errorf("disabled-LLM output must not be a degraded bundle: LLMSkipped=true, DegradeReason=%q — runLLM branch was reached (flag bypassed)", out.DegradeReason)
	}
	if out.Answer == "" {
		t.Error("disabled-LLM output must have a non-empty deterministic answer")
	}
	if len(out.Sources) == 0 {
		t.Error("disabled-LLM output must populate Sources")
	}
}

// When collection yields an empty top (here: MAX_FETCH_URLS=0 caps the dedup
// pool at zero), the disabled-LLM path must still surface a FLAGGED degraded
// bundle — mirroring runLLM's empty-answer guard — never a silent empty
// Answer field.
func TestResearchDisableLLM_EmptyTopDegrades(t *testing.T) {
	_, cleanup := wireLLMForDegrade(t)
	defer cleanup()

	origFn := collectDirectFn
	t.Cleanup(func() { collectDirectFn = origFn })

	cfg.ResearchDisableLLM = true
	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""
	cfg.RequirePositiveCE = false
	cfg.MinTopScore = 0
	cfg.MaxFetchURLs = 0 // pool_cap=0 → dedup drops every result → empty top
	cfg.MaxContentChars = 6000
	cfg.FetchTimeout = 50 * time.Millisecond

	collectDirectFn = func(_ context.Context, _, _, _ string) ([]SearxngResult, search.DirectStats) {
		return []SearxngResult{
			{Title: "Doc A", URL: "https://a.example.com", Content: "content about alpha topic"},
		}, search.DirectStats{Attempted: 1, OK: 1, Failed: 0, Empty: 0}
	}

	out, err := runSearchPipeline(context.Background(), "alpha beta test query", PipelineOpts{})
	if err != nil {
		t.Fatalf("empty-top pipeline must not error: %v", err)
	}
	if !out.LLMSkipped {
		t.Errorf("empty top must yield a flagged degraded bundle (LLMSkipped=true), got LLMSkipped=false Answer=%q — silent empty output", out.Answer)
	}
	if out.Answer == "" {
		t.Error("degraded bundle must still contain the warning header text")
	}
}
