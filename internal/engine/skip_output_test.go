package engine

import (
	"strings"
	"testing"
)

func TestExtractKeySentences(t *testing.T) {
	text := "Go is a programming language. It was designed at Google. The language features garbage collection. Go compiles to native code quickly."
	got := ExtractKeySentences(text, "Go programming language", 3)
	if len(got) == 0 {
		t.Fatal("expected at least 1 key sentence")
	}
	if len(got) > 3 {
		t.Errorf("expected max 3 sentences, got %d", len(got))
	}
	if !strings.Contains(got[0], "Go") {
		t.Errorf("expected first sentence to contain 'Go', got %q", got[0])
	}
}

func TestExtractKeySentences_NoMatch(t *testing.T) {
	text := "The weather is nice today. Birds are singing outside."
	got := ExtractKeySentences(text, "golang kubernetes", 3)
	if len(got) == 0 {
		t.Fatal("expected fallback sentences")
	}
}

func TestExtractKeySentences_Empty(t *testing.T) {
	got := ExtractKeySentences("", "test", 3)
	if len(got) != 0 {
		t.Errorf("expected 0 for empty text, got %d", len(got))
	}
}

// A "." inside a token ("dev.to", "00.000Z", "v1.34") is not a sentence
// boundary — splitting there is what leaked "io/docs/…", "to/nurudeen…"
// and "000Z | Lang: en]" fragments into answer facts.
func TestSplitSentences_MidTokenDotNotBoundary(t *testing.T) {
	in := "Details at dev.to/nurudeen/post-3jj1 today. Real answer sentence follows."
	got := splitSentences(in)
	for _, s := range got {
		if strings.HasPrefix(s, "to/nurudeen") || strings.HasPrefix(s, "dev.") {
			t.Fatalf("mid-URL fragment sentence: %q", s)
		}
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 sentences, got %d: %v", len(got), got)
	}
}

// A terminator before a closing quote/bracket still ends the sentence —
// '"Done." Next' must not merge into one fact.
func TestSplitSentences_QuotedTerminatorBoundary(t *testing.T) {
	in := `The service replied "Done." Another request started.`
	got := splitSentences(in)
	if len(got) != 2 {
		t.Fatalf("quoted sentences merged: %v", got)
	}
	if !strings.HasSuffix(got[0], `Done."`) {
		t.Fatalf("closing quote separated from its sentence: %q", got[0])
	}
}

func TestSplitSentences_VersionAndTimestampKept(t *testing.T) {
	in := "Running v1.34 of the tool. Published 2026-01-01T00:00:00.000Z yesterday."
	got := splitSentences(in)
	if len(got) != 2 {
		t.Fatalf("expected 2 sentences, got %d: %v", len(got), got)
	}
	if !strings.Contains(got[0], "v1.34") || !strings.Contains(got[1], "000Z") {
		t.Fatalf("mid-token cut produced fragments: %v", got)
	}
}

func TestBuildSkipAnswer(t *testing.T) {
	results := []SearxngResult{
		{Title: "Go Guide", URL: "https://a.com", Content: "Go is great for web services."},
		{Title: "K8s Guide", URL: "https://b.com", Content: "Kubernetes orchestrates containers."},
	}
	contents := map[string]string{
		"https://a.com": "Go is a compiled language. It has excellent concurrency support. The standard library is comprehensive.",
	}
	out := BuildSkipAnswer("golang concurrency", results, contents)
	if out.Query != "golang concurrency" {
		t.Errorf("expected query in output, got %q", out.Query)
	}
	if out.Answer == "" {
		t.Error("expected non-empty answer")
	}
	if len(out.Sources) == 0 {
		t.Error("expected sources")
	}
}
