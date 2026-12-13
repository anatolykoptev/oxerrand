package engine

// llm_model_fail_label_test.go — tests for the error_type label on
// llm_model_fail_total{model, error_type}.
//
// These tests verify that IncrLLMModelFail(model, errorType) emits a counter
// keyed by BOTH model and error_type, and that the ok counter
// (llm_model_ok_total) is unaffected by error_type (separate metric, separate
// label set).
//
// RED guarantee: if the error_type label is removed from IncrLLMModelFail,
// every test that asserts a specific error_type bucket will read 0 (the bucket
// key changes to {model=X} only, which is not what the test queries), causing
// the assertion to fail.

import (
	"fmt"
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

// getFailBucket returns the llm_model_fail_total counter value for
// the given model + error_type bucket. Returns 0 if the bucket has never been
// incremented. Used to assert exact label combinations after a failure event.
func getFailBucket(model, errorType string) int64 {
	if reg == nil {
		return 0
	}
	key := fmt.Sprintf("%s{model=%s,error_type=%s}", MetricLLMModelFail, model, errorType)
	return reg.Snapshot()[key]
}

// getOKBucket returns the llm_model_ok_total counter value for the
// given model. The ok counter has no error_type label — this helper asserts
// that the ok counter's label set is unchanged.
func getOKBucket(model string) int64 {
	if reg == nil {
		return 0
	}
	key := fmt.Sprintf("%s{model=%s}", MetricLLMModelOK, model)
	return reg.Snapshot()[key]
}

// buildChainClient builds a test llm.Client wired with the model-chain observer,
// pointing at srv.URL. The observer mirrors the production wiring in Init().
func buildChainClient(t *testing.T, srvURL, primaryModel string, fallbacks []string) *engllm.Client {
	t.Helper()
	llmOpts := []engllm.Option{
		engllm.WithAPIBase(srvURL),
		engllm.WithAPIKey("test-key"),
		engllm.WithModel(primaryModel),
		engllm.WithTemperature(0),
		engllm.WithMaxTokens(64),
		engllm.WithMetrics(reg),
		engllm.WithModelFallbackChain(fallbacks),
		engllm.WithPerAttemptTimeout(5 * time.Second),
		engllm.WithModelChainObserver(func(ep engllm.Endpoint, err error) {
			if err != nil {
				IncrLLMModelFail(ep.Model, kitllm.ClassifyErrorType(err))
				return
			}
			IncrLLMModelOK(ep.Model)
		}),
	}
	inst, hasKey := engllm.NewOptional(llmOpts...)
	if !hasKey {
		t.Fatal("expected LLM enabled (key set)")
	}
	return inst
}

// TestIncrLLMModelFail_ErrorTypeLabel_429 verifies that a 429 response from
// the primary model increments the fail counter with error_type=dependency_block.
// A 429 from the LLM API maps to dependency_block in ClassifyErrorType.
//
// RED on revert: if error_type label is removed from IncrLLMModelFail, the
// getFailBucket query returns 0 (bucket key changes to {model=primary429} only).
func TestIncrLLMModelFail_ErrorTypeLabel_429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		if strings.Contains(body, `"model":"primary429"`) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
			return
		}
		// fallback — valid response
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"model":"fb429"}`))
	}))
	defer srv.Close()

	prevReg := reg
	reg = engmetrics.New()
	defer func() { reg = prevReg }()

	prevLLM := llmInst
	defer func() { llmInst = prevLLM }()
	llmInst = buildChainClient(t, srv.URL, "primary429", []string{"fb429"})

	// Drive a call through the chain — primary 429s, fallback succeeds.
	_, err := CallLLM(t.Context(), "probe")
	if err != nil {
		t.Fatalf("expected failover success, got: %v", err)
	}

	// Primary must have a fail bucket with error_type=dependency_block.
	got := getFailBucket("primary429", "dependency_block")
	if got != 1 {
		t.Errorf("llm_model_fail_total{model=primary429,error_type=dependency_block} = %d, want 1", got)
	}

	// Fallback must have an ok bucket, no fail bucket.
	if ok := getOKBucket("fb429"); ok != 1 {
		t.Errorf("llm_model_ok_total{model=fb429} = %d, want 1", ok)
	}
	if fail := getFailBucket("fb429", "dependency_block"); fail != 0 {
		t.Errorf("llm_model_fail_total{model=fb429,error_type=dependency_block} = %d, want 0 (fallback succeeded)", fail)
	}
}

// TestIncrLLMModelFail_ErrorTypeLabel_403 verifies that a 403 response
// increments the fail counter with error_type=auth_expiry.
// Note: 403 is non-retryable so the chain does NOT fail over — CallLLM returns
// an error. The observer still fires for the failed attempt, so the label is set.
func TestIncrLLMModelFail_ErrorTypeLabel_403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// All models return 403 — non-retryable, no failover attempted.
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error"}}`))
	}))
	defer srv.Close()

	prevReg := reg
	reg = engmetrics.New()
	defer func() { reg = prevReg }()

	prevLLM := llmInst
	defer func() { llmInst = prevLLM }()
	llmInst = buildChainClient(t, srv.URL, "primary403", []string{"fb403"})

	// 403 is non-retryable: call fails, observer fires with error_type=auth_expiry.
	_, callErr := CallLLM(t.Context(), "probe")
	if callErr == nil {
		t.Fatal("expected error for 403, got nil")
	}

	got := getFailBucket("primary403", "auth_expiry")
	if got != 1 {
		t.Errorf("llm_model_fail_total{model=primary403,error_type=auth_expiry} = %d, want 1", got)
	}
}

// TestIncrLLMModelFail_ErrorTypeLabel_5xx verifies that a 5xx response
// increments the fail counter with error_type=transient.
func TestIncrLLMModelFail_ErrorTypeLabel_5xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		if strings.Contains(body, `"model":"primary5xx"`) {
			w.WriteHeader(http.StatusBadGateway) // 502
			_, _ = w.Write([]byte(`{"error":"upstream error"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"model":"fb5xx"}`))
	}))
	defer srv.Close()

	prevReg := reg
	reg = engmetrics.New()
	defer func() { reg = prevReg }()

	prevLLM := llmInst
	defer func() { llmInst = prevLLM }()
	llmInst = buildChainClient(t, srv.URL, "primary5xx", []string{"fb5xx"})

	_, err := CallLLM(t.Context(), "probe")
	if err != nil {
		t.Fatalf("expected failover success, got: %v", err)
	}

	got := getFailBucket("primary5xx", "transient")
	if got != 1 {
		t.Errorf("llm_model_fail_total{model=primary5xx,error_type=transient} = %d, want 1", got)
	}
}

// TestIncrLLMModelFail_OKPathNoFailCounter verifies the happy path: when
// the primary model succeeds, only the ok counter is incremented; the fail
// counter must remain at 0 for all error_type values.
func TestIncrLLMModelFail_OKPathNoFailCounter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"success"}}],"model":"primaryok"}`))
	}))
	defer srv.Close()

	prevReg := reg
	reg = engmetrics.New()
	defer func() { reg = prevReg }()

	prevLLM := llmInst
	defer func() { llmInst = prevLLM }()
	llmInst = buildChainClient(t, srv.URL, "primaryok", []string{"fbzero"})

	out, err := CallLLM(t.Context(), "probe")
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
	if out != "success" {
		t.Fatalf("expected 'success', got %q", out)
	}

	// Ok counter must be 1 for the primary model.
	if ok := getOKBucket("primaryok"); ok != 1 {
		t.Errorf("llm_model_ok_total{model=primaryok} = %d, want 1", ok)
	}

	// Fail counter must be 0 for all error_type values — success path must
	// never touch the fail counter.
	snap := reg.Snapshot()
	for key, v := range snap {
		if strings.HasPrefix(key, MetricLLMModelFail+"{") && v > 0 {
			t.Errorf("fail counter should be 0 on success path, got %s=%d", key, v)
		}
	}
}

// readBody is a test helper that reads r.Body as a string for model routing.
func readBody(r *http.Request) string {
	if r.Body == nil {
		return ""
	}
	b, _ := io.ReadAll(r.Body)
	return string(b)
}
