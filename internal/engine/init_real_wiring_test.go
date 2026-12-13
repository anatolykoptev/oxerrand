package engine

// init_real_wiring_test.go — RED→GREEN test for Fix 2.
//
// TestInit_RealWiring_FailsOverAndBumpsMetric calls the REAL Init() (not a
// hand-assembled option list). This is the only test that covers the XOR
// branch in init.go:
//
//	if len(c.LLMModelFallbacks) > 0 { … WithModelFallbackChain … }
//
// Deleting or mistyping that branch keeps all previous tests green but breaks
// this one. The test also asserts Fix 1: llm_model_ok_total{model=fb1}
// bumps, confirming the success leg of the chain observer fires.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/extract"
	"github.com/anatolykoptev/go-engine/fetch"
	engllm "github.com/anatolykoptev/go-engine/llm"
	engmetrics "github.com/anatolykoptev/go-engine/metrics"
	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-kit/embed"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	"github.com/anatolykoptev/go-kit/rerank"
	"golang.org/x/time/rate"

	stealth "github.com/anatolykoptev/go-stealth"
)

// getLLMModelOKForModel returns llm_model_ok_total for a specific model.
func getLLMModelOKForModel(model string) int64 {
	if reg == nil {
		return 0
	}
	snap := reg.Snapshot()
	key := MetricLLMModelOK + "{model=" + model + "}"
	return snap[key]
}

// getLLMModelFailForModel returns llm_model_fail_total for a specific model,
// summed across all error_type label values. The fail counter now includes an
// error_type label, so the exact bucket key is model+error_type; this helper sums
// all error_type buckets for the given model for backward-compatible assertions.
func getLLMModelFailForModel(model string) int64 {
	if reg == nil {
		return 0
	}
	snap := reg.Snapshot()
	prefix := MetricLLMModelFail + "{model=" + model + ","
	var total int64
	for k, v := range snap {
		if strings.HasPrefix(k, prefix) {
			total += v
		}
	}
	return total
}

// saveEngineGlobals captures the full set of globals Init() writes.
// Restoring after the test keeps the test suite hermetic.
type engineSnapshot struct {
	cfg            Config
	llmInst        *engllm.Client
	reg            *kitmetrics.Registry
	ceClientV      *rerank.Client
	fetcherProxyV  *fetch.Fetcher
	fetcherDirectV *fetch.Fetcher
	extractorInstV *extract.Extractor
	searxngInstV   *search.SearXNG
	retryTrackerV  *stealth.RetryTracker
	httpClientV    *http.Client
	embedInstV     embed.Embedder
	ddgLimiterV    *rate.Limiter
	startpageLimV  *rate.Limiter
	braveLimV      *rate.Limiter
	redditLimV     *rate.Limiter
	bingLimV       *rate.Limiter
}

func snapshotEngine() engineSnapshot {
	return engineSnapshot{
		cfg:            cfg,
		llmInst:        llmInst,
		reg:            reg,
		ceClientV:      ceClient,
		fetcherProxyV:  fetcherProxy,
		fetcherDirectV: fetcherDirect,
		extractorInstV: extractorInst,
		searxngInstV:   searxngInst,
		retryTrackerV:  retryTracker,
		httpClientV:    httpClient,
		embedInstV:     embedInst,
		ddgLimiterV:    ddgLimiter,
		startpageLimV:  startpageLimiter,
		braveLimV:      braveLimiter,
		redditLimV:     redditLimiter,
		bingLimV:       bingLimiter,
	}
}

func restoreEngine(s engineSnapshot) {
	cfg = s.cfg
	llmInst = s.llmInst
	reg = s.reg
	ceClient = s.ceClientV
	fetcherProxy = s.fetcherProxyV
	fetcherDirect = s.fetcherDirectV
	extractorInst = s.extractorInstV
	searxngInst = s.searxngInstV
	retryTracker = s.retryTrackerV
	httpClient = s.httpClientV
	embedInst = s.embedInstV
	ddgLimiter = s.ddgLimiterV
	startpageLimiter = s.startpageLimV
	braveLimiter = s.braveLimV
	redditLimiter = s.redditLimV
	bingLimiter = s.bingLimV
}

// TestInit_RealWiring_FailsOverAndBumpsMetric exercises the real Init() path:
//  1. Primary model always 429s.
//  2. Fallback model always 200s.
//  3. Assert: CallLLM succeeds (failover happened).
//  4. Assert: llm_model_fail_total{model=primary} incremented.
//  5. Assert: llm_model_ok_total{model=fb1} incremented (Fix 1).
//
// Mutation proof (see commit body): commenting out the WithModelFallbackChain
// line in init.go's if-branch causes this test to fail — no failover → CallLLM
// returns the 429 error.
func TestInit_RealWiring_FailsOverAndBumpsMetric(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bs := string(body)
		if strings.Contains(bs, `"model":"primary-init"`) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
			return
		}
		// Fallback model fb1-init responds with a plain completion (CallLLM path).
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"init wiring ok"}}],"model":"fb1-init"}`))
	}))
	defer srv.Close()

	// Save full engine state; restore unconditionally on exit.
	snap := snapshotEngine()
	defer restoreEngine(snap)

	// Replace the metrics registry before Init() so the Prometheus duplicate-
	// registration panic doesn't fire on the second test run in the same process.
	// Init() calls kitmetrics.NewPrometheusRegistry which registers prom
	// collectors; we point reg at a plain (non-prom) registry so Init's prom
	// registration is the only one in flight.
	reg = engmetrics.New()

	c := Config{
		LLMAPIBase:        srv.URL,
		LLMAPIKey:         "test-key-real",
		LLMModel:          "primary-init",
		LLMModelFallbacks: []string{"fb1-init"},
		LLMTimeout:        5 * time.Second,
		LLMTemperature:    0,
		LLMMaxTokens:      64,
		// Minimal viable: no embed/CE/proxy needed for this test.
		CrossEncoderEnabled: false,
		FetchTimeout:        5 * time.Second,
		MaxContentChars:     1000,
	}

	extraClient = nil
	Init(c)
	// Yahoo/Keenable legs get their own client (request deadline = per-source
	// timeout); Init must build it, or they silently fall back to the shared
	// 15 s direct client.
	if extraClient == nil {
		t.Error("Init did not build the dedicated Yahoo/Keenable client (extraClient is nil)")
	}

	// Init wires a new prom-backed registry. Replace it with a plain registry
	// that shares counters via the same package-level reg variable so our
	// snapshot helpers work. We must do this AFTER Init() so llmInst has the
	// correct observer closure — the observer captures the package-level Incr
	// functions, not the reg pointer directly.
	//
	// The observer calls IncrLLMModelFail/IncrLLMModelOK which call reg.Incr.
	// Since reg is a package var read at call time (not captured by Init), we
	// can safely swap it now.
	reg = engmetrics.New()

	beforeFail := getLLMModelFailForModel("primary-init")
	beforeOK := getLLMModelOKForModel("fb1-init")

	// Drive a call through the real llmInst set by Init().
	result, err := CallLLM(context.Background(), "real init test prompt")
	if err != nil {
		t.Fatalf("CallLLM: expected failover success via real Init() wiring, got error: %v", err)
	}
	if result != "init wiring ok" {
		t.Fatalf("CallLLM: expected 'init wiring ok', got %q", result)
	}

	// (a) primary fail counter bumped.
	afterFail := getLLMModelFailForModel("primary-init")
	if afterFail <= beforeFail {
		t.Fatalf("llm_model_fail_total{model=primary-init}: want >%d, got %d (observer not firing on failure)",
			beforeFail, afterFail)
	}

	// (b) fallback ok counter bumped (Fix 1 — success-model observability).
	afterOK := getLLMModelOKForModel("fb1-init")
	if afterOK <= beforeOK {
		t.Fatalf("llm_model_ok_total{model=fb1-init}: want >%d, got %d (observer not firing on success / Fix 1 missing)",
			beforeOK, afterOK)
	}
}
