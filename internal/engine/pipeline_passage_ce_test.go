package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/go-kit/rerank"
)

func longFiller(word string, n int) string {
	return strings.Repeat(word+" ", n)
}

func TestCERerankPassages_ReordersByBestChunk(t *testing.T) {
	// The needle sits past the first ~1000 chars of docA — inside its second
	// passage. Whole-doc blob scoring dilutes it; passage scoring must find it.
	srv := newCEStubServer(t, func(docs []string) []float64 {
		out := make([]float64, len(docs))
		for i, d := range docs {
			if strings.Contains(d, "needle routing architecture") {
				out[i] = 0.9
			} else {
				out[i] = 0.1
			}
		}
		return out
	})
	defer srv.Close()
	prev := ceClient
	ceClient = rerank.NewClient(srv.URL, rerank.WithModel("t"), rerank.WithTimeout(time.Second), rerank.WithMaxDocs(20))
	t.Cleanup(func() { ceClient = prev })

	input := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "uA", Title: "alpha"}},
		{SearxngResult: SearxngResult{URL: "uB", Title: "beta"}},
		{SearxngResult: SearxngResult{URL: "uC", Title: "gamma"}},
	}
	contents := map[string]string{
		"uA": longFiller("alpha.", 200) + " the needle routing architecture details.",
		"uB": longFiller("beta.", 80),
		"uC": longFiller("gamma.", 70),
	}
	got, passages := CERerankPassages(context.Background(), "routing", input, contents, nil, nil)
	if got[0].URL != "uA" {
		t.Fatalf("doc with needle chunk must rank first: %v", []string{got[0].URL, got[1].URL, got[2].URL})
	}
	if !strings.Contains(passages["uA"], "needle routing architecture") {
		t.Fatalf("best passage for uA must contain the needle: %q", passages["uA"])
	}
	if passages["uB"] == "" || passages["uC"] == "" {
		t.Fatalf("every scored doc must contribute passages: %v", passages)
	}
}

func TestCERerankPassages_NoClient_Passthrough(t *testing.T) {
	prev := ceClient
	ceClient = nil
	t.Cleanup(func() { ceClient = prev })

	input := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "u0"}, Score: 0.7},
		{SearxngResult: SearxngResult{URL: "u1"}, Score: 0.6},
	}
	got, passages := CERerankPassages(context.Background(), "q", input, nil, nil, nil)
	if len(got) != 2 || got[0].URL != "u0" || passages != nil {
		t.Fatalf("passthrough broken: %v %v", got, passages)
	}
}

func TestCERerankPassages_RespectsCallCap(t *testing.T) {
	// With MaxDocs=4 and 3 docs producing multiple chunks, the call must cap
	// at 4 docs — and round-robin must still give every doc a scored chunk.
	var gotDocs []string
	srv := newCEStubServer(t, func(docs []string) []float64 {
		gotDocs = docs
		out := make([]float64, len(docs))
		for i := range docs {
			out[i] = 0.5
		}
		return out
	})
	defer srv.Close()
	prev := ceClient
	ceClient = rerank.NewClient(srv.URL, rerank.WithModel("t"), rerank.WithTimeout(time.Second), rerank.WithMaxDocs(4))
	prevCap := cfg.CrossEncoderMaxDocs
	cfg.CrossEncoderMaxDocs = 4
	t.Cleanup(func() { ceClient = prev; cfg.CrossEncoderMaxDocs = prevCap })

	input := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "uA"}},
		{SearxngResult: SearxngResult{URL: "uB"}},
		{SearxngResult: SearxngResult{URL: "uC"}},
	}
	contents := map[string]string{
		"uA": longFiller("alpha.", 400),
		"uB": longFiller("beta.", 400),
		"uC": longFiller("gamma.", 400),
	}
	CERerankPassages(context.Background(), "q", input, contents, nil, nil)
	if len(gotDocs) > 4 {
		t.Fatalf("call exceeded cap: %d docs sent", len(gotDocs))
	}
	// Round-robin: first three docs sent must be chunk-0 of uA/uB/uC.
	if !strings.Contains(gotDocs[0], "alpha") || !strings.Contains(gotDocs[1], "beta") || !strings.Contains(gotDocs[2], "gamma") {
		t.Fatalf("round-robin broken — a doc lost its first chunk: %v", gotDocs)
	}
}

// TestCeFulltextStage_UsesPassageCE proves the stage call site consumes the
// passage path when the flag is on — mutating the branch must turn it RED.
func TestCeFulltextStage_UsesPassageCE(t *testing.T) {
	srv := newCEStubServer(t, func(docs []string) []float64 {
		out := make([]float64, len(docs))
		for i, d := range docs {
			if strings.Contains(d, "needle routing architecture") {
				out[i] = 0.9
			} else {
				out[i] = 0.1
			}
		}
		return out
	})
	defer srv.Close()
	prev := ceClient
	ceClient = rerank.NewClient(srv.URL, rerank.WithModel("t"), rerank.WithTimeout(time.Second), rerank.WithMaxDocs(20))
	prevFlag := cfg.ResearchPassageCE
	cfg.ResearchPassageCE = true
	t.Cleanup(func() { ceClient = prev; cfg.ResearchPassageCE = prevFlag })

	s := &pipelineState{
		opts: PipelineOpts{Depth: "deep"},
		top: []SearxngResult{
			{URL: "uA", Title: "alpha"},
			{URL: "uB", Title: "beta"},
		},
		scored: []ScoredResult{
			{SearxngResult: SearxngResult{URL: "uA", Title: "alpha"}},
			{SearxngResult: SearxngResult{URL: "uB", Title: "beta"}},
		},
		contents: map[string]string{
			"uA": longFiller("alpha.", 200) + " the needle routing architecture details.",
			"uB": longFiller("beta.", 80),
		},
	}
	s.ceRerankFulltext(context.Background(), "routing")
	if len(s.passages) == 0 {
		t.Fatal("stage must populate s.passages when ResearchPassageCE is on")
	}
	if s.top[0].URL != "uA" {
		t.Fatalf("passage-CE reorder must surface uA: %v", s.top[0].URL)
	}
	merged := s.answerContents(s.contents)
	if !strings.Contains(merged["uA"], "needle routing architecture") {
		t.Fatalf("answerContents must overlay passages, got: %q", merged["uA"][:200])
	}
}

// TestAnswerContents_OverlayFocused: on a doc much larger than the kept
// passages, the overlay must drop the unscored bulk, not pad it.
func TestAnswerContents_OverlayFocused(t *testing.T) {
	full := longFiller("filler sentence here. ", 300) + " needle routing architecture tail."
	s := &pipelineState{passages: map[string]string{"uA": "needle routing architecture tail."}}
	merged := s.answerContents(map[string]string{"uA": full})
	if len(merged["uA"]) >= len(full)/2 {
		t.Fatalf("overlay must be focused, got %d of %d chars", len(merged["uA"]), len(full))
	}
	if !strings.Contains(merged["uA"], "needle routing architecture") {
		t.Fatal("overlay lost the needle")
	}
}

// TestCERerankPassages_KeepsShortTail: a page ending below the default
// MinChunkSize (150) must still reach the CE — regression guard for the
// chunker silently dropping short trailing pieces.
func TestCERerankPassages_KeepsShortTail(t *testing.T) {
	srv := newCEStubServer(t, func(docs []string) []float64 {
		out := make([]float64, len(docs))
		for i, d := range docs {
			if strings.Contains(d, "short tail needle") {
				out[i] = 0.95
			} else {
				out[i] = 0.1
			}
		}
		return out
	})
	defer srv.Close()
	prev := ceClient
	ceClient = rerank.NewClient(srv.URL, rerank.WithModel("t"), rerank.WithTimeout(time.Second), rerank.WithMaxDocs(20))
	t.Cleanup(func() { ceClient = prev })

	input := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "uA"}},
		{SearxngResult: SearxngResult{URL: "uB"}},
	}
	// The tail must land ALONE past a chunk boundary to exercise the
	// MinChunkSize drop: ~989 chars flush, then a 18-char needle piece.
	contents := map[string]string{
		"uA": longFiller("alpha body sentence. ", 47) + "\n\nshort tail needle.",
		"uB": longFiller("beta body sentence. ", 40),
	}
	got, passages := CERerankPassages(context.Background(), "q", input, contents, nil, nil)
	if got[0].URL != "uA" {
		t.Fatalf("tail-chunk doc must win: %v", got[0].URL)
	}
	if !strings.Contains(passages["uA"], "short tail needle") {
		t.Fatalf("short tail must be in passages: %q", passages["uA"])
	}
}

// TestCERerankPassages_MathFallbackNoPassages: on CE outage the math
// fallback scores every chunk of a doc identically — top-2 then equals the
// first chunks and the answer would silently read truncated pages. The
// overlay must be skipped so the answer sees full contents (today's path).
func TestCERerankPassages_MathFallbackNoPassages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	prev := ceClient
	ceClient = rerank.NewClient(srv.URL, rerank.WithModel("t"), rerank.WithTimeout(time.Second), rerank.WithMaxDocs(20))
	t.Cleanup(func() { ceClient = prev })

	input := []ScoredResult{
		{SearxngResult: SearxngResult{URL: "uA"}},
		{SearxngResult: SearxngResult{URL: "uB"}},
	}
	contents := map[string]string{
		"uA": longFiller("alpha body sentence. ", 80),
		"uB": longFiller("beta body sentence. ", 40),
	}
	embs := map[string][]float32{
		"uA": {1, 0, 0},
		"uB": {0, 1, 0},
	}
	got, passages := CERerankPassages(context.Background(), "q", input, contents, []float32{1, 0, 0}, embs)
	if len(got) != 2 {
		t.Fatalf("results lost: %v", got)
	}
	if passages != nil {
		t.Fatalf("math fallback must not emit passages, got %v", passages)
	}
}

func TestAnswerContents_NoPassages_Passthrough(t *testing.T) {
	s := &pipelineState{}
	contents := map[string]string{"u": "body"}
	if got := s.answerContents(contents); got["u"] != "body" || len(got) != 1 {
		t.Fatalf("must return contents unchanged: %v", got)
	}
}

// A merged passage span can begin at an overlap boundary mid-token — the
// observed "nection\n…" fact. trimWordFragments drops the partial word so
// the answer starts on a real boundary.
func TestJoinTopPassages_TrimsMidWordEdges(t *testing.T) {
	src := "The connection state machine handles retries. A second sentence follows here for length."
	// merged span starts inside "connection" (at 'n') — both parts are
	// adjacent chunks whose low startOff lands mid-token.
	start := strings.Index(src, "nnection")
	end := strings.Index(src, "follows") + len("follo")
	parts := []passageRef{
		{chunkIdx: 4, startOff: start, endOff: end - 10},
		{chunkIdx: 5, startOff: start + 20, endOff: end},
	}
	got := joinTopPassages(parts, src)
	if strings.HasPrefix(got, "nnection") {
		t.Fatalf("leading word fragment kept: %q", got)
	}
	if !strings.Contains(got, "state machine") {
		t.Fatalf("span content lost: %q", got)
	}
}

// A mid-line overlap cut inside a punctuation-bounded token — the observed
// "000Z | Lang: en]" and "com/docs/..." facts — leaves fragments the old
// word-char rule could not see ('.', '/', ':' are not word bytes). The
// whole partial leading line is dropped.
func TestJoinTopPassages_DropsMidLineFragment(t *testing.T) {
	src := "[Published: 2026-05-23T00:00:00.000Z | Lang: en]\nReal body sentence follows here."
	start := strings.Index(src, "000Z")
	parts := []passageRef{
		{chunkIdx: 4, startOff: start, endOff: start + 10},
		{chunkIdx: 5, startOff: start + 10, endOff: len(src)},
	}
	got := joinTopPassages(parts, src)
	if strings.Contains(got, "000Z") || strings.Contains(got, "Lang:") {
		t.Fatalf("metaPrefix fragment kept: %q", got)
	}
	if !strings.HasPrefix(got, "Real body") {
		t.Fatalf("expected clean line start, got: %q", got)
	}
}

// Non-adjacent top parts also carry the overlap prefix — each must be
// re-sliced and trimmed, not appended raw.
func TestJoinTopPassages_NonAdjacentPartsTrimmed(t *testing.T) {
	src := "See https://a.io/docs/x/y for details.\nBody one sentence lives here.\nBody two."
	start := strings.Index(src, "io/docs") // mid-URL after "a."
	end := strings.Index(src, "Body one") + len("Body one sentence lives here.")
	parts := []passageRef{
		{chunkIdx: 0, startOff: start, endOff: end},
		{chunkIdx: 3, startOff: strings.Index(src, "Body two"), endOff: len(src)},
	}
	got := joinTopPassages(parts, src)
	if strings.HasPrefix(got, "io/docs") {
		t.Fatalf("URL fragment kept: %q", got)
	}
	if !strings.Contains(got, "Body two") {
		t.Fatalf("second part lost: %q", got)
	}
}

// The snippet fallback in docTexts feeds CE chunking directly — raw
// SearxNG content with nav indent-art and inline links must be sanitized
// the same way fetched content is.
func TestDocTexts_SanitizesSnippetFallback(t *testing.T) {
	in := []ScoredResult{{SearxngResult: SearxngResult{
		URL:     "u",
		Title:   "T",
		Content: "Intro [docs](https://a.io/x) text.\n   \n   \nBody.",
	}}}
	got := docTexts(in, map[string]string{})
	if strings.Contains(got[0], "a.io") {
		t.Fatalf("inline link URL kept: %q", got[0])
	}
	if strings.Contains(got[0], "   \n") {
		t.Fatalf("indent art kept: %q", got[0])
	}
	if !strings.Contains(got[0], "Intro docs text.") {
		t.Fatalf("link text lost: %q", got[0])
	}
}
