package engine

// Extractive-answer quality (RESEARCH_DISABLE_LLM): each test pins one cause
// of the ~50% rubric coverage seen live, with deterministic fake embeddings
// and CE scores. Mutations are listed per test (FILE:LINE of the production
// call site); each was run RED before landing.

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	kitembed "github.com/anatolykoptev/go-kit/embed"
	"github.com/anatolykoptev/go-kit/rerank"
)

// fakeEmbedder maps text to a fixed vector by a caller-supplied function.
// The E5 query/passage prefixes are stripped first.
type fakeEmbedder struct{ vec func(text string) []float32 }

func (f fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		t = strings.TrimPrefix(strings.TrimPrefix(t, kitembed.E5QueryPrefix), kitembed.E5PassagePrefix)
		out[i] = f.vec(t)
	}
	return out, nil
}
func (f fakeEmbedder) EmbedQuery(ctx context.Context, t string) ([]float32, error) {
	v, err := f.Embed(ctx, []string{t})
	return v[0], err
}
func (fakeEmbedder) Dimension() int { return 4 }
func (fakeEmbedder) Close() error   { return nil }

func withFakeEmbedder(t *testing.T, vec func(string) []float32) {
	t.Helper()
	prev := embedInst
	embedInst = fakeEmbedder{vec: vec}
	t.Cleanup(func() { embedInst = prev })
}

func snapshotCfg(t *testing.T) {
	t.Helper()
	prev := cfg
	t.Cleanup(func() { cfg = prev })
}

// (a) A definition at position 10 of a page must reach the answer.
// Mutation: embedding_answer.go collectSentences — replace
//
//	pickBySharedTerms(p.sentences, terms, share)
//
// with pickBySharedTerms(p.sentences, terms, min(share, 6)) (the old 6-per-page cap).
func TestBuildEmbeddingAnswer_DeepDefinitionReachesAnswer(t *testing.T) {
	const definition = "Atomicity guarantees that a transaction either commits completely or leaves no trace."
	withFakeEmbedder(t, func(s string) []float32 {
		switch {
		case strings.HasPrefix(s, "what is ACID"):
			return []float32{1, 0, 0, 0}
		case s == definition:
			return []float32{0.95, 0.3, 0, 0}
		default:
			return []float32{0.1, 1, 0, 0} // generic filler: near-orthogonal to the query
		}
	})

	var b strings.Builder
	for i := 0; i < 14; i++ {
		if i == 10 {
			b.WriteString(definition + " ")
			continue
		}
		fmt.Fprintf(&b, "Filler paragraph number %d talks about unrelated storage trivia. ", i)
	}
	results := []SearxngResult{{Title: "DB guide", URL: "https://db.example/acid"}}
	contents := map[string]string{"https://db.example/acid": b.String()}

	out := BuildEmbeddingAnswer(context.Background(), "what is ACID in databases", results, contents)
	if !strings.Contains(out.Answer, definition) {
		t.Fatalf("definition at sentence 10 must reach the answer; answer=%q", out.Answer)
	}
}

// (b) Near-duplicate top sentences must not crowd out distinct aspects.
// Mutation: embedding_answer.go buildAnswerFromSentences — replace
//
//	candidates := diversify(scored, maxFacts)
//
// with candidates := scored (raw similarity order).
func TestBuildAnswerFromSentences_NearDuplicatesYieldDistinctAspects(t *testing.T) {
	mk := func(text string, score float32, vec []float32) scoredSentence {
		return scoredSentence{sourceSentence: sourceSentence{text: text, sourceIdx: 0}, score: score, vec: vec}
	}
	scored := []scoredSentence{
		mk("ACID is an acronym for four database transaction properties.", 0.90, []float32{1, 0.01, 0, 0}),
		mk("ACID is an acronym naming four properties of database transactions.", 0.89, []float32{1, 0.02, 0, 0}),
		mk("ACID stands for four properties that database transactions guarantee.", 0.88, []float32{1, 0.03, 0, 0}),
		mk("Atomicity means a transaction applies fully or not at all.", 0.84, []float32{0.3, 1, 0, 0}),
		mk("Isolation means concurrent transactions do not see each other's partial work.", 0.83, []float32{0.3, 0, 1, 0}),
		mk("Durability means committed data survives a crash.", 0.82, []float32{0.3, 0, 0, 1}),
	}
	results := []SearxngResult{{Title: "A", URL: "https://a.example"}}

	out := buildAnswerFromSentences("what is ACID", scored, results, 8)
	dups := 0
	for _, f := range out.Facts[:embAnswerTopK] {
		if strings.Contains(f.Point, "acronym") || strings.Contains(f.Point, "stands for") {
			dups++
		}
	}
	if dups > 1 {
		t.Fatalf("top %d facts hold %d near-duplicate definitions; want <=1. facts=%+v", embAnswerTopK, dups, out.Facts[:embAnswerTopK])
	}
}

// extractiveFixture builds a pipelineState holding one on-topic page and one
// off-topic page, a CE stub scoring the chemistry page low, and an embedder
// that (like the live bug) rates the chemistry text as the closest match.
func extractiveFixture(t *testing.T) (*pipelineState, *int32) {
	t.Helper()
	snapshotCfg(t)
	cfg.ResearchDisableLLM = true
	cfg.ResearchPassageCE = true
	cfg.CEDeepFetchMin = 0.20

	var ceCalls int32
	srv := newCEStubServer(t, func(docs []string) []float64 {
		atomic.AddInt32(&ceCalls, 1)
		out := make([]float64, len(docs))
		for i, d := range docs {
			out[i] = 0.9
			if strings.Contains(d, "proton") {
				out[i] = 0.02
			}
		}
		return out
	})
	prev := ceClient
	ceClient = rerank.NewClient(srv.URL, rerank.WithModel("t"), rerank.WithTimeout(time.Second), rerank.WithMaxDocs(20))
	t.Cleanup(func() { ceClient = prev })

	withFakeEmbedder(t, func(s string) []float32 {
		switch {
		case strings.HasPrefix(s, "what is ACID"):
			return []float32{1, 0, 0, 0}
		case strings.Contains(s, "proton"):
			return []float32{1, 0, 0, 0} // lexical look-alike: top cosine
		default:
			return []float32{0.7, 0.7, 0, 0}
		}
	})

	db := SearxngResult{Title: "ACID in databases", URL: "https://db.example/acid"}
	chem := SearxngResult{Title: "Acid", URL: "https://chem.example/acid"}
	s := &pipelineState{
		opts:   PipelineOpts{},
		tier:   tierConfident,
		top:    []SearxngResult{db, chem},
		scored: []ScoredResult{{SearxngResult: db, Score: 0.8}, {SearxngResult: chem, Score: 0.7}},
		contents: map[string]string{
			db.URL:   "Atomicity means a transaction applies fully or not at all. Durability means committed data survives a crash.",
			chem.URL: "An acid is a substance that can donate a proton to a base. Strong acids fully release a proton in water.",
		},
	}
	return s, &ceCalls
}

// (c) An off-topic page is dropped and never contributes a fact.
// Mutation: pipeline.go extractiveAnswer — replace
//
//	sources := s.onTopicSources()
//
// with sources := s.top.
func TestExtractiveAnswer_OffTopicPageDropped(t *testing.T) {
	s, _ := extractiveFixture(t)
	out := s.extractiveAnswer(context.Background(), "what is ACID in databases")

	for _, f := range out.Facts {
		if strings.Contains(f.Point, "proton") {
			t.Errorf("off-topic chemistry fact leaked into the answer: %q", f.Point)
		}
	}
	for _, src := range out.Sources {
		if strings.Contains(src.URL, "chem.example") {
			t.Errorf("off-topic page must not be listed as a source: %+v", src)
		}
	}
	if !strings.Contains(out.Answer, "Atomicity") {
		t.Errorf("on-topic page must still answer: %q", out.Answer)
	}
}

// (d) Extractive mode runs the passage CE even at tier=confident; LLM mode
// at the same tier does not (unchanged behaviour).
// Mutation: pipeline_state.go ceRerankFulltext — drop `&& !extractive` from
// the skip condition.
func TestCeRerankFulltext_ExtractiveRunsAtConfidentTier(t *testing.T) {
	s, calls := extractiveFixture(t)
	s.ceRerankFulltext(context.Background(), "what is ACID in databases")
	if atomic.LoadInt32(calls) == 0 || len(s.passages) == 0 {
		t.Fatalf("extractive mode at tier=confident must run the passage CE: calls=%d passages=%d", atomic.LoadInt32(calls), len(s.passages))
	}

	llm, llmCalls := extractiveFixture(t)
	cfg.ResearchDisableLLM = false
	llm.ceRerankFulltext(context.Background(), "what is ACID in databases")
	if atomic.LoadInt32(llmCalls) != 0 {
		t.Fatalf("LLM mode at tier=confident must still skip the passage CE, got %d CE calls", atomic.LoadInt32(llmCalls))
	}
}
