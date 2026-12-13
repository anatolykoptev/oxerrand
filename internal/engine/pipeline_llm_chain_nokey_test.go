package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	engllm "github.com/anatolykoptev/go-engine/llm"
	engmetrics "github.com/anatolykoptev/go-engine/metrics"
)

// getResearchLLMModelFailTotal sums llm_model_fail_total across all
// model labels in the current test registry. Returns 0 when reg is nil.
// Note: T4 deletes the hand-rolled loop that bumped per-model counters; after
// T3, the observer on llmInst is the single emission site for both
// llm_model_fail_total and llm_model_ok_total. The nokey
// test verifies the disabled-client path still never bumps these counters.
func getResearchLLMModelFailTotal() int64 {
	if reg == nil {
		return 0
	}
	snap := reg.Snapshot()
	var total int64
	for k, v := range snap {
		if strings.HasPrefix(k, MetricLLMModelFail+"{") {
			total += v
		}
	}
	return total
}

// TestRunLLMSummarizeChain_AllDisabled_NoMetricNoise exercises the chain when
// the LLM client is disabled (empty API key via NewOptional). Verifies:
//  1. The chain returns an error wrapping engllm.ErrUnavailable.
//  2. llm_model_fail_total is NOT incremented — disabled client is
//     a configuration gap, not a model failure signal.
func TestRunLLMSummarizeChain_AllDisabled_NoMetricNoise(t *testing.T) {
	// Install a fresh test registry so counters are observable.
	prevReg := reg
	reg = engmetrics.New()
	defer func() { reg = prevReg }()

	// Swap primary с disabled client.
	prevPrimary := llmInst
	defer func() { llmInst = prevPrimary }()

	primary, primOK := engllm.NewOptional(engllm.WithAPIKey(""), engllm.WithModel("primary"))
	if primOK {
		t.Fatal("expected primary disabled (empty key)")
	}

	// cfg.LLMModel + LLMModelFallbacks so chain iterates через primary + fb1.
	prevCfg := cfg
	defer func() { cfg = prevCfg }()
	cfg.LLMModel = "primary"
	cfg.LLMModelFallbacks = []string{"fb1"}

	llmInst = primary

	before := getResearchLLMModelFailTotal()

	tier := LLMTier{Name: "test", InputBudget: 100, MaxOutput: 50, UseDeepPrompt: false}
	top := []SearxngResult{}
	contents := map[string]string{}

	_, _, err := runLLMSummarizeChain(context.Background(), "q", PipelineOpts{}, tier, 4, top, contents)

	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, engllm.ErrUnavailable) {
		t.Fatalf("want errors.Is(err, ErrUnavailable), got %v", err)
	}
	after := getResearchLLMModelFailTotal()
	if after != before {
		t.Fatalf("llm_model_fail_total bumped (%d → %d) on disabled client — should be silent (config gap, not model failure)",
			before, after)
	}
}
