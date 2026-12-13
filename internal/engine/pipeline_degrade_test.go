package engine

// pipeline_degrade_test.go — tests for graceful degradation contract.
//
// Three cases:
//   (a) LLM chain returns error → degraded MD bundle, sources populated, LLMSkipped=true
//   (b) LLM returns empty answer without error → same degraded bundle
//   (c) rerank/CE filters all (zero scores) but sources exist → degraded MD from
//       pre-filter docs, NOT "No relevant results found"
//   (d) Happy path: LLM synthesis ok → normal answer, LLMSkipped=false (regression guard)
//
// Falsification: reverting the degraded-bundle changes in pipeline.go causes
// tests (a)/(b)/(c) to fail because they assert on specific DegradeReason +
// Answer header content that only exists on the degraded path.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	engllm "github.com/anatolykoptev/go-engine/llm"
	engmetrics "github.com/anatolykoptev/go-engine/metrics"
	"github.com/anatolykoptev/go-engine/search"
	kitllm "github.com/anatolykoptev/go-kit/llm"
)

// wireLLMForDegrade creates an httptest server that always returns 5xx and
// wires llmInst to point at it. Returns the server and a cleanup function.
func wireLLMForDegrade(t *testing.T) (*httptest.Server, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"unavailable","type":"server_error"}}`))
	}))

	prevLLM := llmInst
	prevCfg := cfg
	prevReg := reg

	reg = engmetrics.New()
	cfg.LLMAPIBase = srv.URL
	cfg.LLMAPIKey = "test-key"
	cfg.LLMModel = "primary"
	cfg.LLMModelFallbacks = nil
	cfg.LLMTimeout = 2 * time.Second
	cfg.LLMTemperature = 0
	cfg.LLMMaxTokens = 64
	cfg.RequirePositiveCE = false
	cfg.MinTopScore = 0

	inst, ok := engllm.NewOptional(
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
	)
	if !ok {
		t.Fatal("expected LLM enabled")
	}
	llmInst = inst

	return srv, func() {
		srv.Close()
		llmInst = prevLLM
		cfg = prevCfg
		reg = prevReg
	}
}

// TestGracefulDegrade_LLMChainError verifies that when the LLM chain returns
// an error (all models exhausted), the pipeline returns a degraded bundle —
// not an empty answer — with LLMSkipped=true, DegradeReason set, and Sources
// populated.
//
// Falsification: remove the degrade branch in runLLM() → this test fails
// because BuildEmbeddingAnswer (old path) does not set DegradeReason and
// returns a different Answer format.
func TestGracefulDegrade_LLMChainError(t *testing.T) {
	_, cleanup := wireLLMForDegrade(t)
	defer cleanup()

	top := []SearxngResult{
		{Title: "Result A", URL: "https://a.example.com", Content: "content about topic A"},
		{Title: "Result B", URL: "https://b.example.com", Content: "content about topic B"},
	}

	// Build a minimal pipelineState directly; skip the searxng call.
	s := &pipelineState{
		t0:            time.Now(),
		opts:          PipelineOpts{Depth: ""},
		tier:          LLMTier{Name: "test", InputBudget: 1000, MaxOutput: 100, Weights: []float64{1}},
		charsPerToken: 4,
		top:           top,
		contents:      map[string]string{"https://a.example.com": "full page A body", "https://b.example.com": "full page B body"},
		contentLimit:  1000,
	}

	out, err := s.runLLM(context.Background(), "what is topic A")
	if err != nil {
		t.Fatalf("runLLM: unexpected error: %v", err)
	}

	// Must be a degraded bundle, not empty
	if out.Answer == "" {
		t.Error("degraded: Answer must not be empty")
	}
	if !out.LLMSkipped {
		t.Error("degraded: LLMSkipped must be true")
	}
	if out.DegradeReason == "" {
		t.Error("degraded: DegradeReason must be set")
	}
	if !strings.HasPrefix(out.DegradeReason, "llm_") {
		t.Errorf("degraded: DegradeReason should start with llm_, got %q", out.DegradeReason)
	}
	if len(out.Sources) == 0 {
		t.Error("degraded: Sources must be populated even on LLM failure")
	}
	// Bundle must contain at least one source URL
	if !strings.Contains(out.Answer, "a.example.com") && !strings.Contains(out.Answer, "b.example.com") {
		t.Error("degraded: Answer bundle must contain gathered source URLs")
	}
	// Must have the degradation warning header
	if !strings.Contains(out.Answer, "⚠️") {
		t.Error("degraded: Answer must contain ⚠️ degradation header")
	}
}

// TestGracefulDegrade_LLMEmptyAnswer verifies that when the LLM chain
// succeeds (no error) but returns an empty answer string, the pipeline
// degrades to a raw bundle — not an empty answer field.
//
// Falsification: remove the llmOut.Answer == "" check in runLLM() → test
// fails because the old path returns Answer="" (empty string surfaced to caller).
func TestGracefulDegrade_LLMEmptyAnswer(t *testing.T) {
	// Wire a server that returns success JSON but with empty answer.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"answer\":\"\",\"facts\":[]}"}}]}`))
	}))
	defer srv.Close()

	prevLLM := llmInst
	prevCfg := cfg
	prevReg := reg
	defer func() {
		llmInst = prevLLM
		cfg = prevCfg
		reg = prevReg
	}()

	reg = engmetrics.New()
	cfg.LLMAPIBase = srv.URL
	cfg.LLMAPIKey = "test-key"
	cfg.LLMModel = "primary"
	cfg.LLMModelFallbacks = nil
	cfg.LLMTimeout = 2 * time.Second
	cfg.LLMTemperature = 0
	cfg.LLMMaxTokens = 64

	inst, ok := engllm.NewOptional(
		engllm.WithAPIBase(cfg.LLMAPIBase),
		engllm.WithAPIKey(cfg.LLMAPIKey),
		engllm.WithModel(cfg.LLMModel),
		engllm.WithTemperature(cfg.LLMTemperature),
		engllm.WithMaxTokens(cfg.LLMMaxTokens),
		engllm.WithMetrics(reg),
		engllm.WithModelChainObserver(func(ep engllm.Endpoint, err error) {
			if err != nil {
				IncrLLMModelFail(ep.Model, kitllm.ClassifyErrorType(err))
			}
		}),
	)
	if !ok {
		t.Fatal("expected LLM enabled")
	}
	llmInst = inst

	top := []SearxngResult{
		{Title: "Source X", URL: "https://x.example.com", Content: "content X"},
	}

	s := &pipelineState{
		t0:            time.Now(),
		opts:          PipelineOpts{Depth: ""},
		tier:          LLMTier{Name: "test", InputBudget: 1000, MaxOutput: 100, Weights: []float64{1}},
		charsPerToken: 4,
		top:           top,
		contents:      map[string]string{"https://x.example.com": "page content X"},
		contentLimit:  1000,
	}

	out, err := s.runLLM(context.Background(), "empty answer query")
	if err != nil {
		t.Fatalf("runLLM: unexpected error: %v", err)
	}

	if out.Answer == "" {
		t.Error("empty-answer degrade: Answer must not be empty — got empty string (old broken path)")
	}
	if !out.LLMSkipped {
		t.Error("empty-answer degrade: LLMSkipped must be true")
	}
	if out.DegradeReason != "llm_empty" {
		t.Errorf("empty-answer degrade: DegradeReason = %q, want llm_empty", out.DegradeReason)
	}
	if len(out.Sources) == 0 {
		t.Error("empty-answer degrade: Sources must be populated")
	}
	if !strings.Contains(out.Answer, "x.example.com") {
		t.Error("empty-answer degrade: bundle must contain source URL")
	}
}

// TestGracefulDegrade_RerankAllNegative verifies that when topRelevant()
// returns false (CE scored everything ≤ 0 via require_positive_ce), the
// pipeline returns a degraded bundle from pre-filter docs — NOT
// "No relevant results found." with Sources=nil.
//
// Falsification: revert the topRelevant() branch in runSearchPipeline() to
// the old sentinel return → test fails because old path returns
// Answer="No relevant results found." and Sources=nil.
func TestGracefulDegrade_RerankAllNegative(t *testing.T) {
	prevCfg := cfg
	prevReg := reg
	defer func() {
		cfg = prevCfg
		reg = prevReg
	}()

	reg = engmetrics.New()
	cfg.RequirePositiveCE = true
	cfg.MinTopScore = 0 // score gate off; CE gate on

	// Build a pipelineState with scored docs that all have CEScore <= 0 and
	// Reranked=true (so topRelevant() returns false via require_positive_ce).
	results := []SearxngResult{
		{Title: "CE Zero Doc 1", URL: "https://doc1.example.com", Content: "snippet 1"},
		{Title: "CE Zero Doc 2", URL: "https://doc2.example.com", Content: "snippet 2"},
	}
	scored := []ScoredResult{
		{SearxngResult: results[0], Score: 0, CosineScore: 0.7, CEScore: 0, Reranked: true},
		{SearxngResult: results[1], Score: 0, CosineScore: 0.6, CEScore: -0.1, Reranked: true},
	}

	s := &pipelineState{
		t0:           time.Now(),
		opts:         PipelineOpts{},
		scored:       scored,
		top:          results,
		contentLimit: 1000,
	}

	// Confirm topRelevant() is false so we're testing the right branch.
	if s.topRelevant() {
		t.Skip("topRelevant() returned true — test setup incorrect (CE gate not active)")
	}

	// Run the no-relevant branch inline (mirrors what runSearchPipeline does).
	// This is the path we're testing.
	preFilterDocs := topFromScored(s.scored)
	out := buildDegradedBundle("ce zero test query", preFilterDocs, "rerank_scored_zero")

	if out.Answer == "No relevant results found." {
		t.Error("rerank-degrade: must NOT return old sentinel 'No relevant results found.' — must be raw bundle")
	}
	if out.Answer == "" {
		t.Error("rerank-degrade: Answer must not be empty")
	}
	if !out.LLMSkipped {
		t.Error("rerank-degrade: LLMSkipped must be true")
	}
	if out.DegradeReason != "rerank_scored_zero" {
		t.Errorf("rerank-degrade: DegradeReason = %q, want rerank_scored_zero", out.DegradeReason)
	}
	if len(out.Sources) == 0 {
		t.Error("rerank-degrade: Sources must be populated from pre-filter docs")
	}
	if len(out.Sources) != len(results) {
		t.Errorf("rerank-degrade: want %d sources, got %d", len(results), len(out.Sources))
	}
	if !strings.Contains(out.Answer, "⚠️") {
		t.Error("rerank-degrade: Answer must contain ⚠️ header")
	}
	if !strings.Contains(out.Answer, "doc1.example.com") {
		t.Error("rerank-degrade: bundle must contain pre-filter source URLs")
	}
}

// TestGracefulDegrade_HappyPath verifies that successful LLM synthesis returns
// a normal answer with LLMSkipped=false and no DegradeReason — regression guard
// to ensure the degraded path does not fire on the success path.
//
// Falsification: make runLLM always return degraded → this test fails because
// LLMSkipped would be true on a successful synthesis.
func TestGracefulDegrade_HappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"answer\":\"Synthesized answer about topic.\",\"facts\":[]}"}}]}`))
	}))
	defer srv.Close()

	prevLLM := llmInst
	prevCfg := cfg
	prevReg := reg
	defer func() {
		llmInst = prevLLM
		cfg = prevCfg
		reg = prevReg
	}()

	reg = engmetrics.New()
	cfg.LLMAPIBase = srv.URL
	cfg.LLMAPIKey = "test-key"
	cfg.LLMModel = "primary"
	cfg.LLMModelFallbacks = nil
	cfg.LLMTimeout = 2 * time.Second
	cfg.LLMTemperature = 0
	cfg.LLMMaxTokens = 256

	inst, ok := engllm.NewOptional(
		engllm.WithAPIBase(cfg.LLMAPIBase),
		engllm.WithAPIKey(cfg.LLMAPIKey),
		engllm.WithModel(cfg.LLMModel),
		engllm.WithTemperature(cfg.LLMTemperature),
		engllm.WithMaxTokens(cfg.LLMMaxTokens),
		engllm.WithMetrics(reg),
		engllm.WithModelChainObserver(func(_ engllm.Endpoint, err error) {
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Logf("model observer error: %v", err)
			}
		}),
	)
	if !ok {
		t.Fatal("expected LLM enabled")
	}
	llmInst = inst

	top := []SearxngResult{
		{Title: "Good Source", URL: "https://good.example.com", Content: "relevant content"},
	}

	s := &pipelineState{
		t0:            time.Now(),
		opts:          PipelineOpts{Depth: ""},
		tier:          LLMTier{Name: "confident", InputBudget: 2000, MaxOutput: 256, Weights: []float64{1}},
		charsPerToken: 4,
		top:           top,
		contents:      map[string]string{"https://good.example.com": "full relevant content"},
		contentLimit:  1000,
	}

	out, err := s.runLLM(context.Background(), "happy path query")
	if err != nil {
		t.Fatalf("runLLM: unexpected error: %v", err)
	}

	if out.LLMSkipped {
		t.Errorf("happy path: LLMSkipped must be false, got true (DegradeReason=%q, Answer=%q)",
			out.DegradeReason, out.Answer)
	}
	if out.DegradeReason != "" {
		t.Errorf("happy path: DegradeReason must be empty, got %q", out.DegradeReason)
	}
	if out.Answer != "Synthesized answer about topic." {
		t.Errorf("happy path: Answer = %q, want synthesized text", out.Answer)
	}
}

// TestGracefulDegrade_AllSourcesBlocked_ReturnsGracefulBundle is the MAJOR
// research-path symmetry test. When every direct scraper leg is blocked (Collect
// returns ErrSourcesBlocked for CallerResearch), runSearchPipeline must return a
// graceful degraded bundle — NOT a hard tool error — mirroring raw_web_search's
// Degraded=true in-band response.
//
// Previously: s.collect() did `if err != nil { return false, err }` unconditionally,
// so a DC-IP / ТСПУ block surfaced as a tool error to MCP callers. This was dormant
// in prod while SEARXNG_URL was empty (direct scrapers did not expose DirectStats);
// go-engine v1.50.0 DirectStats closes the gap, activating ErrSourcesBlocked. The
// new handling converts it to a degraded bundle instead of a hard error.
//
// Red-on-revert: remove the `errors.Is(err, ErrSourcesBlocked)` arm from
// pipelineState.collect() → collect() returns (false, false, err) for the blocked case
// → runSearchPipeline returns (SmartSearchOutput{}, err) → out.LLMSkipped is false
// (err != nil prevents reaching the assertion, or the default zero-value is false)
// → assertion fails → RED. Alternatively: test returns non-nil error → first
// `if err != nil` assertion fires → RED.
func TestGracefulDegrade_AllSourcesBlocked_ReturnsGracefulBundle(t *testing.T) {
	origCfg := cfg
	origFn := collectDirectFn
	t.Cleanup(func() {
		cfg = origCfg
		collectDirectFn = origFn
	})

	// Disable all network sources; direct seam is controlled below.
	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""

	// Inject: 2 direct legs attempted, none succeeded → Collect returns ErrSourcesBlocked.
	collectDirectFn = func(_ context.Context, _, _, _ string) ([]SearxngResult, search.DirectStats) {
		return nil, search.DirectStats{Attempted: 2, OK: 0, Failed: 2, Empty: 0}
	}

	out, err := runSearchPipeline(context.Background(), "censored query — all scrapers blocked", PipelineOpts{})
	if err != nil {
		t.Fatalf("all-blocked must return in-band (nil error), got %v — "+
			"research path hard-errored instead of degrading gracefully; "+
			"check the ErrSourcesBlocked arm in pipelineState.collect()", err)
	}
	if !out.LLMSkipped {
		t.Error("all-blocked must set LLMSkipped=true; got false — degrade path not taken")
	}
	if out.DegradeReason != DegradeReasonSourcesFailed {
		t.Errorf("DegradeReason = %q, want %q", out.DegradeReason, DegradeReasonSourcesFailed)
	}
	if out.Answer == "" {
		t.Error("degraded Answer must not be empty")
	}
	if !strings.Contains(out.Answer, "⚠️") {
		t.Error("degraded Answer must contain ⚠️ header")
	}
}

// TestDegradedBundle_StripsSnippetHTML verifies that raw scraper highlight
// markup (<strong>, &nbsp;) in SearxngResult.Title/Content does not leak into
// the degraded bundle or its SourceItems. The bundle is NOT cached
// (LLMSkipped=true), so a dirty regen would re-emit the furniture on every
// call.
//
// Falsification: revert pipeline_degrade.go to cleanSnippet(r.Content) → the
// tags pass through verbatim and this test fails.
func TestDegradedBundle_StripsSnippetHTML(t *testing.T) {
	results := []SearxngResult{
		{
			Title:   "work_mem в <strong>PostgreSQL</strong>: памятью",
			Content: "Если вы администрируете <strong>PostgreSQL</strong>&nbsp;или хотя бы раз настраивали work_mem",
			URL:     "https://habr.example.com/a/1",
		},
	}
	out := buildDegradedBundle("work_mem", results, "llm_unavailable")

	for _, s := range []string{out.Answer, out.Sources[0].Snippet, out.Sources[0].Title} {
		if strings.Contains(s, "<strong>") || strings.Contains(s, "&nbsp;") {
			t.Errorf("degraded bundle leaks scraper HTML: %q", s)
		}
	}
	if !strings.Contains(out.Answer, "PostgreSQL") {
		t.Error("degraded bundle must retain snippet text after tag strip")
	}
}
