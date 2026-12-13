package engine

import (
	"fmt"
	"strings"
	"testing"
)

func TestScoreSentences(t *testing.T) {
	sentences := []sourceSentence{
		{text: "Go has excellent concurrency.", sourceIdx: 0},
		{text: "Python is popular for data science.", sourceIdx: 1},
		{text: "Go goroutines enable concurrent programming.", sourceIdx: 0},
	}
	queryVec := []float32{1, 0, 0}
	sentVecs := [][]float32{
		{0.9, 0, 0},
		{0, 1, 0},
		{0.85, 0, 0},
	}

	scored := scoreSentences(sentences, queryVec, sentVecs)
	if len(scored) != 3 {
		t.Fatalf("expected 3, got %d", len(scored))
	}
	if scored[0].sourceIdx != 0 {
		t.Errorf("expected source 0 first, got %d", scored[0].sourceIdx)
	}
}

func TestBuildAnswerFromSentences(t *testing.T) {
	scored := []scoredSentence{
		{sourceSentence: sourceSentence{text: "Go is fast.", sourceIdx: 0}, score: 0.95},
		{sourceSentence: sourceSentence{text: "Go has goroutines.", sourceIdx: 0}, score: 0.90},
		{sourceSentence: sourceSentence{text: "Python is slow.", sourceIdx: 1}, score: 0.50},
	}
	results := []SearxngResult{
		{Title: "Go Guide", URL: "https://go.dev"},
		{Title: "Python Guide", URL: "https://python.org"},
	}

	out := buildAnswerFromSentences("golang performance", scored, results, 10)
	if out.Query != "golang performance" {
		t.Errorf("expected query, got %q", out.Query)
	}
	if out.Answer == "" {
		t.Error("expected non-empty answer")
	}
	if len(out.Sources) != 2 {
		t.Errorf("expected 2 sources, got %d", len(out.Sources))
	}
	if len(out.Facts) == 0 {
		t.Error("expected facts")
	}
}

func TestBuildAnswerFromSentences_Empty(t *testing.T) {
	out := buildAnswerFromSentences("test", nil, nil, 10)
	if !strings.Contains(out.Answer, "No") {
		t.Errorf("expected fallback answer, got %q", out.Answer)
	}
}

func TestBuildAnswerFromSentences_Dedup(t *testing.T) {
	scored := []scoredSentence{
		{sourceSentence: sourceSentence{text: "Go is fast.", sourceIdx: 0}, score: 0.95},
		{sourceSentence: sourceSentence{text: "go is fast.", sourceIdx: 1}, score: 0.90},
		{sourceSentence: sourceSentence{text: "Go has goroutines.", sourceIdx: 0}, score: 0.80},
	}
	results := []SearxngResult{
		{Title: "A", URL: "https://a.com"},
		{Title: "B", URL: "https://b.com"},
	}

	out := buildAnswerFromSentences("test", scored, results, 10)
	if len(out.Facts) != 2 {
		t.Errorf("expected 2 facts after dedup, got %d", len(out.Facts))
	}
}

func TestCollectSentences_FairShareOverWholeBody(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&b, "This is sufficiently long sentence number %d for the pool. ", i)
	}
	long := b.String()
	var results []SearxngResult
	contents := map[string]string{}
	for i := 0; i < 8; i++ {
		u := fmt.Sprintf("https://site%d.com", i)
		results = append(results, SearxngResult{Title: u, URL: u})
		contents[u] = long
	}

	sentences := collectSentences("sentence pool", results, contents)
	if len(sentences) != embAnswerPoolCap {
		t.Fatalf("pool must fill to the cap with long pages: got %d, want %d", len(sentences), embAnswerPoolCap)
	}
	perSrc := make(map[int]int)
	for _, s := range sentences {
		perSrc[s.sourceIdx]++
	}
	want := embAnswerPoolCap / len(results)
	for i := range results {
		if perSrc[i] != want {
			t.Errorf("source %d: expected fair share %d, got %d", i, want, perSrc[i])
		}
	}
}

func TestCollectSentences_ManyPagesStayUnderCapAndAllContribute(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "This is sufficiently long sentence number %d for the pool. ", i)
	}
	long := b.String()
	var results []SearxngResult
	contents := map[string]string{}
	for i := 0; i < 30; i++ {
		u := fmt.Sprintf("https://site%d.com", i)
		results = append(results, SearxngResult{Title: u, URL: u})
		contents[u] = long
	}

	sentences := collectSentences("sentence pool", results, contents)
	if len(sentences) > embAnswerPoolCap {
		t.Fatalf("pool %d exceeds cap %d", len(sentences), embAnswerPoolCap)
	}
	perSrc := make(map[int]int)
	for _, s := range sentences {
		perSrc[s.sourceIdx]++
	}
	for i := range results {
		if perSrc[i] == 0 {
			t.Errorf("page %d starved: contributed no sentences (pool=%d)", i, len(sentences))
		}
	}
}

func TestBuildAnswerFromSentences_SourceDiversity(t *testing.T) {
	var scored []scoredSentence
	for i := 0; i < 8; i++ {
		scored = append(scored, scoredSentence{
			sourceSentence: sourceSentence{text: "Dominant source fact number " + string(rune('a'+i)) + ".", sourceIdx: 0},
			score:          0.9,
		})
	}
	scored = append(scored,
		scoredSentence{sourceSentence: sourceSentence{text: "Minor source fact one.", sourceIdx: 1}, score: 0.5},
		scoredSentence{sourceSentence: sourceSentence{text: "Minor source fact two.", sourceIdx: 1}, score: 0.4},
	)
	results := []SearxngResult{{Title: "A", URL: "https://a.com"}, {Title: "B", URL: "https://b.com"}}

	out := buildAnswerFromSentences("test", scored, results, 8)
	srcs := make(map[int]bool)
	for _, f := range out.Facts {
		for _, s := range f.Sources {
			srcs[s] = true
		}
	}
	if !srcs[2] {
		t.Error("expected facts from source 2 — per-source cap should let minority sources in")
	}
}

func TestCleanCandidate(t *testing.T) {
	cases := []struct {
		name, in, title, want string
	}{
		{"heading glued to sentence",
			"# How the TLS 1.3 handshake works\n\nEvery https connection begins with a handshake.",
			"", "Every https connection begins with a handshake."},
		{"nav blob dropped",
			"Learn→Rate Limiting→Fixed vs Sliding Window→5 of 6 ••• ⏱️",
			"", ""},
		{"bare title echo dropped",
			"Rate Limiting: Token Bucket vs Sliding Window",
			"Rate Limiting: Token Bucket vs Sliding Window", ""},
		{"normal sentence kept",
			"Token bucket permits bursts up to capacity while refilling at a fixed rate.",
			"", "Token bucket permits bursts up to capacity while refilling at a fixed rate."},
		{"list marker stripped",
			"- Isolation prevents concurrent transactions from interfering.",
			"", "Isolation prevents concurrent transactions from interfering."},
	}
	for _, c := range cases {
		if got := cleanCandidate(c.in, c.title); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// The "так как" lead exception matches any whitespace run between the words
// and excludes "раз" ("Так как раз и …" = "precisely").
func TestIsDependentOpener_TakKakWhitespaceAndRaz(t *testing.T) {
	cases := []struct {
		text      string
		dependent bool
	}{
		{"Так  как сервер недоступен", false}, // doubled space must match the exception
		{"Так как сервер недоступен", false},  // single space (existing behavior)
		{"Так как разработка продолжается", false},
		{"Так как разные источники расходятся", false},
		{"Так как раз и сервер", true}, // "precisely" is a leaning lead, not a conjunction
		{"Так как раз-таки он поступил", true},
	}
	for _, tc := range cases {
		if got := isDependentOpener(tc.text); got != tc.dependent {
			t.Errorf("isDependentOpener(%q) = %v, want %v", tc.text, got, tc.dependent)
		}
	}
}
