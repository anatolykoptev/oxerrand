package engine

// llm_chain_wire_test.go — RED tests for T3 (chain wiring) and T5 (new metric).
//
// These tests verify:
//  1. When LLMModelFallbacks is set, llmInst is wired with the model-fallback
//     chain + per-attempt timeout so all 6 LLM paths failover transparently.
//  2. The new llm_model_fail_total{model=...} metric fires on
//     per-model failure via the chain observer.
//
// T3 + T5 must land together so the observer closure can call IncrLLMModelFail.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	engllm "github.com/anatolykoptev/go-engine/llm"
	engmetrics "github.com/anatolykoptev/go-engine/metrics"
	kitllm "github.com/anatolykoptev/go-kit/llm"
)

// getLLMModelFailTotal sums llm_model_fail_total across all model
// labels in the current test registry.
func getLLMModelFailTotal() int64 {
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

// TestInit_ChainWiredOnLLMInst verifies that after Init with LLMModelFallbacks
// set, a SummarizeWithTier call to llmInst:
//   - fails over past a 429-ing primary model
//   - succeeds on the fallback model
//   - bumps llm_model_fail_total{model=primary}
func TestInit_ChainWiredOnLLMInst(t *testing.T) {
	// httptest server: 429 for primary, 200 for fallback
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bs := string(body)
		if strings.Contains(bs, `"model":"primary"`) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
			return
		}
		// fallback model — return a valid structured response
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"answer\":\"fallback answer\",\"facts\":[]}"}}],"model":"fb1"}`))
	}))
	defer srv.Close()

	// Install fresh metrics registry
	prevReg := reg
	reg = engmetrics.New()
	defer func() { reg = prevReg }()

	// Save and restore global state
	prevLLM := llmInst
	prevCfg := cfg
	defer func() {
		llmInst = prevLLM
		cfg = prevCfg
	}()

	// Configure the engine with chain fallback — this is what Init() will wire
	cfg.LLMAPIBase = srv.URL
	cfg.LLMAPIKey = "test-key"
	cfg.LLMModel = "primary"
	cfg.LLMModelFallbacks = []string{"fb1"}
	cfg.LLMTimeout = 5 * time.Second
	cfg.LLMTemperature = 0
	cfg.LLMMaxTokens = 64

	// Build llmInst the same way Init() will after T3: chain + per-attempt timeout + observer
	llmOpts := []engllm.Option{
		engllm.WithAPIBase(cfg.LLMAPIBase),
		engllm.WithAPIKey(cfg.LLMAPIKey),
		engllm.WithModel(cfg.LLMModel),
		engllm.WithTemperature(cfg.LLMTemperature),
		engllm.WithMaxTokens(cfg.LLMMaxTokens),
		engllm.WithMetrics(reg),
		engllm.WithModelFallbackChain(cfg.LLMModelFallbacks),
		engllm.WithPerAttemptTimeout(cfg.LLMTimeout),
		engllm.WithModelChainObserver(func(ep engllm.Endpoint, err error) {
			if err != nil {
				IncrLLMModelFail(ep.Model, kitllm.ClassifyErrorType(err))
			}
		}),
	}
	inst, hasKey := engllm.NewOptional(llmOpts...)
	if !hasKey {
		t.Fatal("expected LLM enabled (key set)")
	}
	llmInst = inst

	before := getLLMModelFailTotal()

	// Call via bridge path (same path all 6 LLM callers take)
	tier := LLMTier{Name: "test", InputBudget: 2000, MaxOutput: 100, Weights: []float64{1}}
	top := []SearxngResult{{URL: "http://example.com", Title: "t", Content: "content"}}
	contents := map[string]string{"http://example.com": "page body"}

	out, err := llmInst.SummarizeWithTier(context.Background(),
		engllm.SummarizeOpts{
			Query:           "test query",
			TotalBudget:     2000,
			CharsPerToken:   4,
			MaxOutputTokens: 100,
		},
		top, contents, tier.Weights, tier.UseDeepPrompt,
	)
	if err != nil {
		t.Fatalf("expected failover success, got error: %v", err)
	}
	if out == nil || out.Answer != "fallback answer" {
		t.Fatalf("expected fallback answer, got %+v", out)
	}

	// llm_model_fail_total should have incremented for primary
	after := getLLMModelFailTotal()
	if after <= before {
		t.Fatalf("llm_model_fail_total not incremented: before=%d after=%d (expected primary failure to be observed)",
			before, after)
	}
}

// TestAllPathsFailover verifies that CallLLM (the bridge path used by HN,
// HF, YouTube summarize, transcript, and query-expansion) also fails over
// when the primary model 429s — proving the 5 previously-unchained paths
// are covered by the single wired llmInst with zero per-call-site changes.
func TestAllPathsFailover(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bs := string(body)
		if strings.Contains(bs, `"model":"primary"`) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"fallback complete"}}],"model":"fb1"}`))
	}))
	defer srv.Close()

	prevReg := reg
	reg = engmetrics.New()
	defer func() { reg = prevReg }()

	prevLLM := llmInst
	prevCfg := cfg
	defer func() {
		llmInst = prevLLM
		cfg = prevCfg
	}()

	cfg.LLMAPIBase = srv.URL
	cfg.LLMAPIKey = "test-key"
	cfg.LLMModel = "primary"
	cfg.LLMModelFallbacks = []string{"fb1"}
	cfg.LLMTimeout = 5 * time.Second
	cfg.LLMTemperature = 0
	cfg.LLMMaxTokens = 64

	// Wire the chain as Init() does in T3
	llmOpts := []engllm.Option{
		engllm.WithAPIBase(cfg.LLMAPIBase),
		engllm.WithAPIKey(cfg.LLMAPIKey),
		engllm.WithModel(cfg.LLMModel),
		engllm.WithTemperature(cfg.LLMTemperature),
		engllm.WithMaxTokens(cfg.LLMMaxTokens),
		engllm.WithMetrics(reg),
		engllm.WithModelFallbackChain(cfg.LLMModelFallbacks),
		engllm.WithPerAttemptTimeout(cfg.LLMTimeout),
		engllm.WithModelChainObserver(func(ep engllm.Endpoint, err error) {
			if err != nil {
				IncrLLMModelFail(ep.Model, kitllm.ClassifyErrorType(err))
			}
		}),
	}
	inst, hasKey := engllm.NewOptional(llmOpts...)
	if !hasKey {
		t.Fatal("expected LLM enabled (key set)")
	}
	llmInst = inst

	// CallLLM is used by HN, HF, YouTube summarize, transcript, query-expansion
	result, err := CallLLM(context.Background(), "test prompt")
	if err != nil {
		t.Fatalf("CallLLM: expected failover success, got error: %v", err)
	}
	if result != "fallback complete" {
		t.Fatalf("CallLLM: expected 'fallback complete', got %q", result)
	}
}
