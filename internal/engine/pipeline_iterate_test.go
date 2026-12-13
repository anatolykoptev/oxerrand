package engine

// pipeline_iterate_test.go — tests for the bounded iterative second collection
// pass in depth=deep (issue #266).
//
// Mutation (RED): delete the `if s.opts.Depth == "deep"` iterateCollect call
// site in runSearchPipeline → collectDirectFn is invoked exactly once → the
// "second collect ran" assertion fails → RED.
// (Removing the call site does not break compilation — the test must fail
// behaviorally, not via a build error.)

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/search"
)

// sharedConfigForIterate pins the cfg fields the pipeline consults so the
// test exercises collect→dedup→rerank→iterate→answer deterministically.
func sharedConfigForIterate() {
	cfg.ResearchDisableLLM = true
	cfg.SearxngURL = ""
	cfg.OxBrowserURL = ""
	cfg.DirectBraveAPI = false
	cfg.BraveAPIKey = ""
	cfg.RequirePositiveCE = false
	cfg.MinTopScore = 0
	cfg.MaxFetchURLs = 8
	cfg.MaxContentChars = 6000
	cfg.FetchTimeout = 50 * time.Millisecond // no real fetches
}

func TestDeepIterate_SecondCollectMerges(t *testing.T) {
	_, cleanup := wireLLMForDegrade(t)
	defer cleanup()

	origFn := collectDirectFn
	t.Cleanup(func() { collectDirectFn = origFn })
	sharedConfigForIterate()

	const origQuery = "self hosted research stack"
	var calls []string
	collectDirectFn = func(_ context.Context, q, _, _ string) ([]SearxngResult, search.DirectStats) {
		calls = append(calls, q)
		if q == origQuery {
			// First pass: "vector database" appears adjacent in both docs →
			// bigram df=2 outranks unigram aspects; the follow-up must use it.
			return []SearxngResult{
				{Title: "Running ollama over a vector database", URL: "https://a.example.com", Content: "vector database embeddings locally"},
				{Title: "vector database with ollama backend", URL: "https://b.example.com", Content: "ollama summarization"},
			}, search.DirectStats{Attempted: 2, OK: 2}
		}
		return []SearxngResult{
			{Title: "vector database deployment guide", URL: "https://c.example.com", Content: "install steps"},
		}, search.DirectStats{Attempted: 1, OK: 1}
	}

	out, err := runSearchPipeline(context.Background(), origQuery, PipelineOpts{Depth: "deep"})
	if err != nil {
		t.Fatalf("deep pipeline must not error: %v", err)
	}
	if len(calls) < 2 {
		t.Fatalf("iterate pass never ran: collectDirectFn calls=%v — the deep iterate call site is dead", calls)
	}
	if calls[1] != "self hosted research stack vector database" {
		t.Errorf("follow-up query = %q, want mined bigram %q", calls[1], "self hosted research stack vector database")
	}
	found := false
	for _, s := range out.Sources {
		if strings.Contains(s.URL, "c.example.com") {
			found = true
		}
	}
	if !found {
		t.Errorf("pass-2 result c.example.com missing from Sources — iterate merge is broken")
	}
}

// The iterate pass's learnings must reach the output: covered aspects (what
// the corpus already established) + the follow-up queries actually issued.
// Mutation: drop the withLearnings wrap on the answerWithoutLLM return in
// runSearchPipeline → both fields stay empty → RED.
func TestDeepIterate_LearningsSurfaced(t *testing.T) {
	_, cleanup := wireLLMForDegrade(t)
	defer cleanup()

	origFn := collectDirectFn
	t.Cleanup(func() { collectDirectFn = origFn })
	sharedConfigForIterate()

	var calls []string
	collectDirectFn = func(_ context.Context, q, _, _ string) ([]SearxngResult, search.DirectStats) {
		calls = append(calls, q)
		if len(calls) == 1 {
			return []SearxngResult{
				{Title: "Running ollama over a vector database", URL: "https://a.example.com", Content: "vector database embeddings locally"},
				{Title: "vector database with ollama backend", URL: "https://b.example.com", Content: "ollama summarization"},
			}, search.DirectStats{Attempted: 2, OK: 2}
		}
		return []SearxngResult{
			{Title: "vector database deployment guide", URL: "https://c.example.com", Content: "install steps"},
		}, search.DirectStats{Attempted: 1, OK: 1}
	}

	out, err := runSearchPipeline(context.Background(), "self hosted research stack", PipelineOpts{Depth: "deep"})
	if err != nil {
		t.Fatalf("deep pipeline must not error: %v", err)
	}
	if len(out.CoveredAspects) == 0 || out.CoveredAspects[0] != "vector database" {
		t.Errorf("CoveredAspects = %v, want [vector database ...]", out.CoveredAspects)
	}
	if len(out.IteratedQueries) == 0 || out.IteratedQueries[0] != "self hosted research stack vector database" {
		t.Errorf("IteratedQueries = %v, want the mined follow-up first", out.IteratedQueries)
	}
}

// A saturated first pass is itself a coverage claim — the learnings
// accumulator must still record the covered aspects even though the second
// collect is skipped. Mutation: remove the coveredAspects assignment in the
// saturated branch → the assertion on s.coveredAspects fails → RED.
func TestDeepIterate_SaturatedStillRecordsCovered(t *testing.T) {
	s := &pipelineState{
		maxFetchURLs: 1,
		deadline:     time.Now().Add(time.Minute),
	}
	s.top = []SearxngResult{
		{Title: "Vector database roundup", URL: "https://a.example.com", Content: "vector database embeddings"},
		{Title: "Choosing a vector database", URL: "https://b.example.com", Content: "vector database setup"},
	}
	s.scored = []ScoredResult{{Reranked: true, CEScore: 0.9}}
	s.iterateCollect(context.Background(), "local research stack")
	if len(s.coveredAspects) == 0 || s.coveredAspects[0] != "vector database" {
		t.Fatalf("saturated skip must still record covered aspects, got %v", s.coveredAspects)
	}
}

// Medium and fast must NOT iterate — the extra pass is a deep-only contract.
func TestDeepIterate_MediumDoesNotIterate(t *testing.T) {
	_, cleanup := wireLLMForDegrade(t)
	defer cleanup()

	origFn := collectDirectFn
	t.Cleanup(func() { collectDirectFn = origFn })
	sharedConfigForIterate()

	var calls int
	collectDirectFn = func(_ context.Context, _, _, _ string) ([]SearxngResult, search.DirectStats) {
		calls++
		return []SearxngResult{
			{Title: "ollama research", URL: "https://a.example.com", Content: "ollama"},
			{Title: "ollama deep dive", URL: "https://b.example.com", Content: "ollama"},
		}, search.DirectStats{Attempted: 1, OK: 1}
	}

	if _, err := runSearchPipeline(context.Background(), "self hosted research", PipelineOpts{Depth: "medium"}); err != nil {
		t.Fatalf("medium pipeline must not error: %v", err)
	}
	if calls != 1 {
		t.Errorf("medium must collect exactly once, got %d calls — iterate gate leaked into non-deep", calls)
	}
}

// When the pipeline deadline leaves less than deepIterateMinRemaining, the
// second pass must be skipped entirely — never a hang waiting on collect.
func TestDeepIterate_SkipsOnTightDeadline(t *testing.T) {
	_, cleanup := wireLLMForDegrade(t)
	defer cleanup()

	origFn := collectDirectFn
	t.Cleanup(func() { collectDirectFn = origFn })
	sharedConfigForIterate()

	var calls int
	collectDirectFn = func(_ context.Context, _, _, _ string) ([]SearxngResult, search.DirectStats) {
		calls++
		return []SearxngResult{
			{Title: "ollama a", URL: "https://a.example.com", Content: "ollama"},
			{Title: "ollama b", URL: "https://b.example.com", Content: "ollama"},
		}, search.DirectStats{Attempted: 1, OK: 1}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := runSearchPipeline(ctx, "self hosted research", PipelineOpts{Depth: "deep"}); err != nil {
		t.Fatalf("deep pipeline must not error: %v", err)
	}
	if calls != 1 {
		t.Errorf("tight deadline must skip iterate: collectDirectFn called %d times — the min-remaining guard is not enforced", calls)
	}
}

// Fact lookups ("who is", "what is the", price/date questions) don't need an
// aspect sweep — effort must scale with query complexity.
func TestDeepIterate_SkipsFactQuery(t *testing.T) {
	_, cleanup := wireLLMForDegrade(t)
	defer cleanup()

	origFn := collectDirectFn
	t.Cleanup(func() { collectDirectFn = origFn })
	sharedConfigForIterate()

	var calls int
	collectDirectFn = func(_ context.Context, _, _, _ string) ([]SearxngResult, search.DirectStats) {
		calls++
		return []SearxngResult{
			{Title: "ollama creator details embeddings", URL: "https://a.example.com", Content: "ollama embeddings"},
			{Title: "ollama team embeddings background", URL: "https://b.example.com", Content: "embeddings notes"},
		}, search.DirectStats{Attempted: 1, OK: 1}
	}

	if _, err := runSearchPipeline(context.Background(), "who is the creator of ollama", PipelineOpts{Depth: "deep"}); err != nil {
		t.Fatalf("deep pipeline must not error: %v", err)
	}
	if calls != 1 {
		t.Errorf("fact query must skip iterate: collectDirectFn called %d times — the QtFact gate is not enforced", calls)
	}
}

// Snippets carry raw HTML (searxng highlight tags, &nbsp; entities). Tag and
// entity names must never be mined as aspects — observed in prod as
// "strong strong" / "strong nbsp" follow-up queries.
func TestMineAspects_StripsHTMLMarkup(t *testing.T) {
	top := []SearxngResult{
		{Title: "TLS with <strong>private CA</strong>", Content: "mTLS&nbsp;rotation for private CA"},
		{Title: "Internal CA&nbsp;<strong>private</strong> guide", Content: "private CA &amp; mTLS setup"},
	}
	got := mineAspectPhrases("certificate management", top, 8)
	for _, a := range got {
		for _, tok := range strings.Fields(a) {
			if tok == "strong" || tok == "nbsp" || tok == "amp" {
				t.Fatalf("HTML markup leaked into aspects: %v", got)
			}
		}
	}
	if len(got) == 0 {
		t.Fatal("expected real aspects to survive HTML stripping")
	}
}

// When the first pass filled the pool AND top-1 CE is strongly positive, the
// second pass's measured yield is ~0 — the pass must be skipped.
func TestDeepIterate_SkipsSaturatedPool(t *testing.T) {
	s := &pipelineState{maxFetchURLs: 2}
	s.top = []SearxngResult{{URL: "a"}, {URL: "b"}}
	s.scored = []ScoredResult{{Reranked: true, CEScore: 0.9}}
	if !s.iterateSaturated() {
		t.Error("full pool + CE 0.9 must report saturated")
	}
	s.scored[0].CEScore = 0.1
	if s.iterateSaturated() {
		t.Error("weak top CE must not report saturated")
	}
	s.scored[0].CEScore = 0.9
	s.scored[0].Reranked = false
	if s.iterateSaturated() {
		t.Error("unreranked top must not report saturated (no CE evidence)")
	}
}

// The aspect token filter must count RUNES not bytes — a 3-letter RU word is
// 6 bytes and previously passed len(w)>=4. Pure 4+ digit years are junk too.
func TestAspectTokenOK_RunesAndDigits(t *testing.T) {
	qt := map[string]bool{}
	cases := map[string]bool{
		"что":      false, // 3 runes, 6 bytes — the byte-length bug
		"как":      false,
		"2026":     false, // pure year
		"searxng":  true,
		"gpt4":     true, // mixed alnum passes
		"resource": true,
	}
	for tok, want := range cases {
		if got := aspectTokenOK(tok, qt); got != want {
			t.Errorf("aspectTokenOK(%q) = %v, want %v", tok, got, want)
		}
	}
}
