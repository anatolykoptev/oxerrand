package engine

// llm_chain_collapse_test.go — RED tests for T4 (delete hand-rolled loop).
//
// After T4, runLLMSummarizeChain is a thin wrapper around one SummarizeWithTier
// call. Failover is handled entirely by the transport-level chain wired in Init.
//
// Tests verify:
//  1. TestRunLLMSummarizeChain_FailsOverViaTransport — research path: primary
//     429s, fallback succeeds via transport (not loop).
//  2. TestRunLLMSummarizeChain_Nil_ReturnsUnavailable — nil llmInst returns
//     ErrUnavailable immediately (no-loop fast-path preserved).

import (
	"context"
	"errors"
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

// TestRunLLMSummarizeChain_FailsOverViaTransport verifies that after the loop
// is deleted, a 429 on the primary model causes the transport chain to try the
// fallback model and succeed — without any per-attempt loop in runLLMSummarizeChain.
func TestRunLLMSummarizeChain_FailsOverViaTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bs := string(body)
		if strings.Contains(bs, `"model":"primary"`) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"answer\":\"transport failover answer\",\"facts\":[]}"}}],"model":"fb1"}`))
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

	// Wire chain as Init() does after T3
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
		t.Fatal("expected LLM enabled")
	}
	llmInst = inst

	tier := LLMTier{Name: "test", InputBudget: 2000, MaxOutput: 100, Weights: []float64{1}}
	top := []SearxngResult{{URL: "http://example.com", Title: "t", Content: "c"}}
	contents := map[string]string{"http://example.com": "page body"}

	out, _, err := runLLMSummarizeChain(context.Background(), "q", PipelineOpts{}, tier, 4, top, contents)
	if err != nil {
		t.Fatalf("expected failover success via transport, got error: %v", err)
	}
	if out == nil || out.Answer != "transport failover answer" {
		t.Fatalf("expected transport failover answer, got %+v", out)
	}
}

// TestRunLLMSummarizeChain_Nil_ReturnsUnavailable verifies that when llmInst
// is nil, runLLMSummarizeChain returns ErrUnavailable immediately.
func TestRunLLMSummarizeChain_Nil_ReturnsUnavailable(t *testing.T) {
	prevLLM := llmInst
	defer func() { llmInst = prevLLM }()
	llmInst = nil

	tier := LLMTier{Name: "test", InputBudget: 100, MaxOutput: 50}
	_, _, err := runLLMSummarizeChain(context.Background(), "q", PipelineOpts{}, tier, 4, nil, nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, engllm.ErrUnavailable) {
		t.Fatalf("want errors.Is(err, ErrUnavailable), got %v", err)
	}
}
