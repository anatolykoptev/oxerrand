package engine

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

// TestRunLLMSummarizeChain_AllFail verifies the chain returns the last error
// when primary + every fallback model returns 5xx. Transport chain exhausts
// all attempts internally; the collapsed function surfaces the final error.
func TestRunLLMSummarizeChain_AllFail(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"unknown provider","type":"server_error"}}`))
	}))
	defer srv.Close()

	prev := cfg
	defer func() { cfg = prev }()
	cfg.LLMAPIBase = srv.URL
	cfg.LLMAPIKey = "test"
	cfg.LLMModel = "primary"
	cfg.LLMModelFallbacks = []string{"fb1", "fb2"}
	cfg.LLMTimeout = 5 * time.Second

	prevPrimary := llmInst
	defer func() { llmInst = prevPrimary }()

	// Wire chain on llmInst as Init() does after T3 — transport owns failover.
	llmInst = engllm.New(
		engllm.WithAPIBase(cfg.LLMAPIBase),
		engllm.WithAPIKey(cfg.LLMAPIKey),
		engllm.WithModel(cfg.LLMModel),
		engllm.WithTemperature(0),
		engllm.WithMaxTokens(64),
		engllm.WithModelFallbackChain(cfg.LLMModelFallbacks),
		engllm.WithPerAttemptTimeout(cfg.LLMTimeout),
	)

	tier := LLMTier{Name: "test", InputBudget: 1000, MaxOutput: 100, Weights: []float64{1, 1, 1}}
	top := []SearxngResult{{URL: "http://example.com", Title: "t", Content: "c"}}
	contents := map[string]string{"http://example.com": "page body"}

	_, _, err := runLLMSummarizeChain(context.Background(), "q", PipelineOpts{}, tier, 4, top, contents)
	if err == nil {
		t.Fatalf("expected error after all attempts fail, got nil")
	}
	if hits < 3 {
		t.Fatalf("expected at least 3 server hits (primary + 2 fallbacks via transport chain), got %d", hits)
	}
}

// TestRunLLMSummarizeChain_FallbackSucceeds verifies that when primary fails
// but a fallback succeeds, the chain (now transport-level) returns the output.
// The model return value is "" because the transport does not surface the
// winning endpoint — the caller uses it only for a cosmetic log field.
func TestRunLLMSummarizeChain_FallbackSucceeds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"model":"primary"`) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"unknown provider"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"answer\":\"fallback answer\",\"facts\":[]}"}}]}`))
	}))
	defer srv.Close()

	prev := cfg
	defer func() { cfg = prev }()
	cfg.LLMAPIBase = srv.URL
	cfg.LLMAPIKey = "test"
	cfg.LLMModel = "primary"
	cfg.LLMModelFallbacks = []string{"fb1"}
	cfg.LLMTimeout = 5 * time.Second

	prevPrimary := llmInst
	defer func() { llmInst = prevPrimary }()

	// Wire chain as Init() does after T3 — transport picks fb1 on primary failure.
	llmInst = engllm.New(
		engllm.WithAPIBase(cfg.LLMAPIBase),
		engllm.WithAPIKey(cfg.LLMAPIKey),
		engllm.WithModel(cfg.LLMModel),
		engllm.WithTemperature(0),
		engllm.WithMaxTokens(64),
		engllm.WithModelFallbackChain(cfg.LLMModelFallbacks),
		engllm.WithPerAttemptTimeout(cfg.LLMTimeout),
	)

	tier := LLMTier{Name: "test", InputBudget: 1000, MaxOutput: 100, Weights: []float64{1, 1, 1}}
	top := []SearxngResult{{URL: "http://example.com", Title: "t", Content: "c"}}
	contents := map[string]string{"http://example.com": "page body"}

	out, model, err := runLLMSummarizeChain(context.Background(), "q", PipelineOpts{}, tier, 4, top, contents)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// model is "" — transport doesn't surface winning endpoint (§4c).
	// Cosmetic log field is omitted; no downstream logic depends on it.
	if model != "" {
		t.Fatalf("expected model='', got %q (transport does not surface winning endpoint)", model)
	}
	if out == nil || out.Answer != "fallback answer" {
		t.Fatalf("expected fallback answer, got %+v", out)
	}
}

// TestRunLLMSummarizeChain_MetricObserved verifies the chain observer fires
// IncrLLMModelFail when the primary model fails (via the transport chain).
func TestRunLLMSummarizeChain_MetricObserved(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"model":"primary"`) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"answer\":\"ok\",\"facts\":[]}"}}]}`))
	}))
	defer srv.Close()

	prevReg := reg
	reg = engmetrics.New()
	defer func() { reg = prevReg }()

	prev := cfg
	defer func() { cfg = prev }()
	cfg.LLMAPIBase = srv.URL
	cfg.LLMAPIKey = "test"
	cfg.LLMModel = "primary"
	cfg.LLMModelFallbacks = []string{"fb1"}
	cfg.LLMTimeout = 5 * time.Second

	prevLLM := llmInst
	defer func() { llmInst = prevLLM }()

	llmInst = engllm.New(
		engllm.WithAPIBase(cfg.LLMAPIBase),
		engllm.WithAPIKey(cfg.LLMAPIKey),
		engllm.WithModel(cfg.LLMModel),
		engllm.WithTemperature(0),
		engllm.WithMaxTokens(64),
		engllm.WithModelFallbackChain(cfg.LLMModelFallbacks),
		engllm.WithPerAttemptTimeout(cfg.LLMTimeout),
		engllm.WithModelChainObserver(func(ep engllm.Endpoint, err error) {
			if err != nil {
				IncrLLMModelFail(ep.Model, kitllm.ClassifyErrorType(err))
			}
		}),
	)

	before := getLLMModelFailTotal()

	tier := LLMTier{Name: "test", InputBudget: 1000, MaxOutput: 100, Weights: []float64{1}}
	top := []SearxngResult{{URL: "http://example.com", Title: "t", Content: "c"}}
	contents := map[string]string{"http://example.com": "body"}

	_, _, err := runLLMSummarizeChain(context.Background(), "q", PipelineOpts{}, tier, 4, top, contents)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	after := getLLMModelFailTotal()
	if after <= before {
		t.Fatalf("expected llm_model_fail_total to increment after primary failure, before=%d after=%d",
			before, after)
	}
}
