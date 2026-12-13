package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// fakeJeff serves a systemone score response. scoreFn receives the request's
// criteria and returns probabilities keyed by positional index (jeff's legend).
func fakeJeff(t *testing.T, scoreFn func(criteria []string) map[string]float64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var req jeffScoreRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		q, ok := req.Questions["aspects"]
		if !ok || q.Type != "score" {
			t.Errorf("no aspects score question in request")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"aspects": map[string]any{
					"type":          "score",
					"score":         1.0,
					"confidence":    0.6,
					"probabilities": scoreFn(q.Criteria),
				},
			},
		})
	}))
}

// positionalProbs maps index→prob literally (test controls candidate order).
func positionalProbs(probs map[string]float64) func([]string) map[string]float64 {
	return func([]string) map[string]float64 { return probs }
}

// winnerProbs gives `winner` 0.8 and spreads 0.2 across the rest — the winner
// clears the 1.5×uniform bar for any pool size ≥2.
func winnerProbs(winner string) func([]string) map[string]float64 {
	return func(criteria []string) map[string]float64 {
		probs := map[string]float64{}
		rest := float64(len(criteria) - 1)
		if rest < 1 {
			rest = 1
		}
		for i, c := range criteria {
			if c == winner {
				probs[strconv.Itoa(i)] = 0.8
			} else {
				probs[strconv.Itoa(i)] = 0.2 / rest
			}
		}
		return probs
	}
}

func setJeffCfg(t *testing.T, url string) {
	t.Helper()
	oldURL, oldKey, oldModel, oldTo := cfg.JeffURL, cfg.JeffAPIKey, cfg.JeffModel, cfg.JeffTimeout
	cfg.JeffURL, cfg.JeffModel, cfg.JeffTimeout = url, "gliformer-large-v1", 2*time.Second
	t.Cleanup(func() {
		cfg.JeffURL, cfg.JeffAPIKey, cfg.JeffModel, cfg.JeffTimeout = oldURL, oldKey, oldModel, oldTo
	})
}

func iterateTestState() *pipelineState {
	return &pipelineState{
		top: []SearxngResult{
			{Title: "SearXNG metasearch engine", Content: "self-hosted metasearch engine aggregating results"},
			{Title: "Vector databases compared", Content: "vector database backends for retrieval pipelines"},
		},
	}
}

func TestJeffFilterAspects_KeepsWinners(t *testing.T) {
	// 4 candidates → uniform 0.25, keep threshold 0.375. "vector database"
	// concentrates mass; junk stays below.
	srv := fakeJeff(t, positionalProbs(map[string]float64{"0": 0.65, "1": 0.05, "2": 0.10, "3": 0.20}))
	defer srv.Close()
	setJeffCfg(t, srv.URL)

	cands := []string{"vector database", "tutorial", "download", "latest"}
	got, ok := iterateTestState().jeffFilterAspects(context.Background(), cands)
	if !ok {
		t.Fatal("expected jeff answer to be used")
	}
	if len(got) != 1 || got[0] != "vector database" {
		t.Fatalf("expected [vector database], got %v", got)
	}
}

func TestJeffFilterAspects_OrdersByProbability(t *testing.T) {
	// "ollama" is first in df order but jeff scores it lower — the kept list
	// must be prob-sorted so a downstream cap keeps the real winner.
	srv := fakeJeff(t, positionalProbs(map[string]float64{"0": 0.40, "1": 0.45, "2": 0.10, "3": 0.05}))
	defer srv.Close()
	setJeffCfg(t, srv.URL)

	got, ok := iterateTestState().jeffFilterAspects(
		context.Background(), []string{"ollama", "vector database", "junkword", "filler"})
	if !ok || len(got) != 2 || got[0] != "vector database" || got[1] != "ollama" {
		t.Fatalf("expected prob-sorted [vector database ollama], got (%v,%v)", got, ok)
	}
}

func TestJeffFilterAspects_AllJunkIsValidEmpty(t *testing.T) {
	// Jeff answered but nothing cleared the bar → empty list, ok=true —
	// a real "no follow-ups" signal, not a fallback.
	srv := fakeJeff(t, positionalProbs(map[string]float64{"0": 0.26, "1": 0.25, "2": 0.25, "3": 0.24}))
	defer srv.Close()
	setJeffCfg(t, srv.URL)

	got, ok := iterateTestState().jeffFilterAspects(
		context.Background(), []string{"a", "b", "c", "d"})
	if !ok || len(got) != 0 {
		t.Fatalf("expected (empty, true), got (%v, %v)", got, ok)
	}
}

func TestJeffFilterAspects_UnreachableFallsBack(t *testing.T) {
	setJeffCfg(t, "http://127.0.0.1:1")
	got, ok := iterateTestState().jeffFilterAspects(
		context.Background(), []string{"vector database"})
	if ok || got != nil {
		t.Fatalf("expected fallback (nil,false), got (%v,%v)", got, ok)
	}
}

func TestJeffFilterAspects_Unconfigured(t *testing.T) {
	setJeffCfg(t, "")
	if got, ok := iterateTestState().jeffFilterAspects(
		context.Background(), []string{"x"}); ok || got != nil {
		t.Fatalf("expected (nil,false) when unconfigured, got (%v,%v)", got, ok)
	}
}

// TestDeriveFollowUpQueries_UsesJeffOrder proves the call site consumes jeff's
// filtered set — mutation of the `ok` branch must turn this RED. Jeff drops
// every df-qualified candidate except "vector database", so exactly one
// follow-up may be produced regardless of df order.
func TestDeriveFollowUpQueries_UsesJeffOrder(t *testing.T) {
	srv := fakeJeff(t, winnerProbs("vector database"))
	defer srv.Close()
	setJeffCfg(t, srv.URL)

	s := &pipelineState{
		opts: PipelineOpts{Queries: []SearchQuery{{Query: "local research stack"}}},
		top: []SearxngResult{
			{Title: "Vector database roundup for ollama", Content: "vector database with ollama embeddings"},
			{Title: "Choosing a vector database", Content: "vector database ollama setup"},
		},
	}
	got := s.deriveFollowUpQueries(context.Background(), "local research stack")
	if len(got) != 1 || got[0].Query != "local research stack vector database" {
		t.Fatalf("expected jeff-selected aspect query, got %v", got)
	}
}

// When jeff's softmax spreads (nothing clears the bar), derive must keep one
// df-ranked probe instead of emitting zero follow-ups — mutation of the
// empty-keep fallback must turn this RED.
func TestDeriveFollowUpQueries_JeffEmptyFallsBackToDfTop(t *testing.T) {
	srv := fakeJeff(t, func(criteria []string) map[string]float64 {
		// Near-uniform: nothing reaches 1.5x uniform for any pool size.
		probs := map[string]float64{}
		for i := range criteria {
			probs[strconv.Itoa(i)] = 1.0 / float64(len(criteria))
		}
		return probs
	})
	defer srv.Close()
	setJeffCfg(t, srv.URL)

	s := &pipelineState{
		opts: PipelineOpts{Queries: []SearchQuery{{Query: "local research stack"}}},
		top: []SearxngResult{
			{Title: "Vector database roundup for ollama", Content: "vector database with ollama embeddings"},
			{Title: "Choosing a vector database", Content: "vector database ollama setup"},
		},
	}
	got := s.deriveFollowUpQueries(context.Background(), "local research stack")
	if len(got) != 1 || got[0].Query != "local research stack vector database" {
		t.Fatalf("expected df top-1 fallback query, got %v", got)
	}
}

// TestDeriveFollowUpQueries_ThinAspectReachesJeff proves the df==1 gap pool
// joins the jeff candidate set: a thin (under-covered) aspect jeff favors
// produces a follow-up that the covered-only pick order could not emit.
// Mutation: drop the selectThinAspects append in deriveFollowUpQueries →
// jeff never sees "chroma" → first query is "vector database" → RED.
func TestDeriveFollowUpQueries_ThinAspectReachesJeff(t *testing.T) {
	srv := fakeJeff(t, winnerProbs("chroma"))
	defer srv.Close()
	setJeffCfg(t, srv.URL)

	s := &pipelineState{
		top: []SearxngResult{
			{Title: "Vector database roundup", Content: "vector database embeddings ollama"},
			{Title: "Choosing a vector database", Content: "vector database setup chroma"},
		},
	}
	got := s.deriveFollowUpQueries(context.Background(), "local research stack")
	if len(got) == 0 || got[0].Query != "local research stack chroma" {
		t.Fatalf("expected jeff thin-aspect pick, got %v", got)
	}
	// The learnings accumulator records what the corpus already covers —
	// "vector database" (bigram df=2); "chroma" is df=1 so it stays a gap.
	if len(s.coveredAspects) != 1 || s.coveredAspects[0] != "vector database" {
		t.Fatalf("coveredAspects = %v, want [vector database]", s.coveredAspects)
	}
}

// Without jeff the candidate order is covered-first: a thin aspect may fill
// slots beyond the covered pool but never displaces a covered pick.
// Mutation: reorder dfAspects to thin-first → "chroma" leads → RED.
func TestDeriveFollowUpQueries_NoJeffKeepsCoveredFirst(t *testing.T) {
	setJeffCfg(t, "")
	s := &pipelineState{
		top: []SearxngResult{
			{Title: "Vector database roundup", Content: "vector database embeddings ollama"},
			{Title: "Choosing a vector database", Content: "vector database setup chroma"},
		},
	}
	got := s.deriveFollowUpQueries(context.Background(), "local research stack")
	if len(got) == 0 || got[0].Query != "local research stack vector database" {
		t.Fatalf("expected covered-first deterministic pick, got %v", got)
	}
}

func TestParseIterateStopwords(t *testing.T) {
	good := parseIterateStopwords([]byte(`{"en":["The"," a ",""],"ru":["и"],"junk_en":["tutorial"]}`))
	if len(good) != 4 || !good["the"] || !good["a"] || !good["и"] || !good["tutorial"] {
		t.Fatalf("expected flattened lowercase set, got %v", good)
	}
}

func TestParseIterateStopwords_BadInput(t *testing.T) {
	if m := parseIterateStopwords([]byte(`{nope`)); m != nil {
		t.Fatalf("expected nil on invalid JSON, got %v", m)
	}
	if m := parseIterateStopwords([]byte(`{"en":[]}`)); m != nil {
		t.Fatalf("expected nil on empty lists, got %v", m)
	}
}
