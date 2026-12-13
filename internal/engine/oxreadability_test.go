package engine

// oxreadability_test.go — tests for the updated /read integration:
// format:"llm", full ReadOutput fields, extraction_note gate-fallback
// detection, metadata prefix, and per-call timeout forwarding.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/extract"
	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-kit/breaker"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

// TestOxReadability_FormatLLM verifies that /read is called with
// format:"llm" (not "markdown"). Mutation: revert to "markdown" → the
// server captures "markdown" → assertion RED.
func TestOxReadability_FormatLLM(t *testing.T) {
	origCirc := oxCirc
	origCfg := cfg
	origHTTP := httpClient
	origReg := reg
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
		httpClient = origHTTP
		reg = origReg
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 5 * time.Second}

	var capturedFormat string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			URL    string `json:"url"`
			Format string `json:"format"`
		}
		_ = json.Unmarshal(body, &req)
		capturedFormat = req.Format
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":   "t",
			"content": "c",
		})
	}))
	defer srv.Close()
	cfg.OxBrowserURL = srv.URL
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

	_, err := oxReadability(context.Background(), "https://example.com/page")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capturedFormat != oxFormatLLM {
		t.Fatalf("expected format:llm, got %q — format:llm reduces token consumption for LLM summarization", capturedFormat)
	}
}

// TestOxReadability_FullReadOutput verifies that metadata fields
// (published_at, author, language) and extraction_note are parsed from
// the /read response and available on the returned oxReadResult.
func TestOxReadability_FullReadOutput(t *testing.T) {
	origCirc := oxCirc
	origCfg := cfg
	origHTTP := httpClient
	origReg := reg
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
		httpClient = origHTTP
		reg = origReg
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 5 * time.Second}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":           "Article Title",
			"content":         "Article body text.",
			"author":          "Jane Doe",
			"published_at":    "2024-06-15",
			"language":        "en",
			"excerpt":         "A short excerpt.",
			"site_name":       "Example Blog",
			"tags":            []string{"tech", "go"},
			"extraction_note": "",
		})
	}))
	defer srv.Close()
	cfg.OxBrowserURL = srv.URL
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

	res, err := oxReadability(context.Background(), "https://example.com/article")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Author != "Jane Doe" {
		t.Errorf("Author: expected 'Jane Doe', got %q", res.Author)
	}
	if res.PublishedAt != "2024-06-15" {
		t.Errorf("PublishedAt: expected '2024-06-15', got %q", res.PublishedAt)
	}
	if res.Language != "en" {
		t.Errorf("Language: expected 'en', got %q", res.Language)
	}
	if len(res.Tags) != 2 || res.Tags[0] != "tech" {
		t.Errorf("Tags: expected [tech, go], got %v", res.Tags)
	}
	if res.extractionRejected() {
		t.Error("extractionRejected: expected false for a clean extraction")
	}
}

// TestOxReadability_ExtractionRejected verifies that extraction_note
// "extraction_rejected_low_text_ratio" is detected by extractionRejected().
// This signal prevents FetchURLContent from preferring a gate-fallback
// (whole document) over a clean trafilatura extraction.
func TestOxReadability_ExtractionRejected(t *testing.T) {
	origCirc := oxCirc
	origCfg := cfg
	origHTTP := httpClient
	origReg := reg
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
		httpClient = origHTTP
		reg = origReg
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 5 * time.Second}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":           "t",
			"content":         "whole document fallback",
			"extraction_note": oxExtractionRejectedNote,
		})
	}))
	defer srv.Close()
	cfg.OxBrowserURL = srv.URL
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

	res, err := oxReadability(context.Background(), "https://example.com/spa")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.extractionRejected() {
		t.Fatal("extractionRejected: expected true when extraction_note is 'extraction_rejected_low_text_ratio' — " +
			"without this, FetchURLContent prefers gate-fallback over clean trafilatura")
	}
}

// TestOxReadResult_MetaPrefix verifies that metaPrefix builds a compact
// metadata line from available fields, and returns empty when no metadata
// is present.
func TestOxReadResult_MetaPrefix(t *testing.T) {
	tests := []struct {
		name string
		r    oxReadResult
		want string
	}{
		{
			name: "all fields",
			r: oxReadResult{
				PublishedAt: "2024-06-15",
				Author:      "Jane Doe",
				Language:    "en",
			},
			want: "[Published: 2024-06-15 | Author: Jane Doe | Lang: en]\n",
		},
		{
			name: "only published",
			r:    oxReadResult{PublishedAt: "2024-01-01"},
			want: "[Published: 2024-01-01]\n",
		},
		{
			name: "no metadata",
			r:    oxReadResult{},
			want: "",
		},
		{
			name: "only author+lang",
			r:    oxReadResult{Author: "John", Language: "ru"},
			want: "[Author: John | Lang: ru]\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.r.metaPrefix()
			if got != tc.want {
				t.Errorf("metaPrefix: expected %q, got %q", tc.want, got)
			}
		})
	}
}

// TestOxReadability_TimeoutForwarded verifies that when the context has a
// deadline, the timeout is forwarded to ox-browser as a per-call bound.
// Without this, ox-browser's internal retry/solver loop can continue after
// go-search has cancelled the context.
func TestOxReadability_TimeoutForwarded(t *testing.T) {
	origCirc := oxCirc
	origCfg := cfg
	origHTTP := httpClient
	origReg := reg
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
		httpClient = origHTTP
		reg = origReg
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 10 * time.Second}

	var capturedTimeout int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			URL     string `json:"url"`
			Timeout int    `json:"timeout"`
		}
		_ = json.Unmarshal(body, &req)
		capturedTimeout = req.Timeout
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":   "t",
			"content": "c",
		})
	}))
	defer srv.Close()
	cfg.OxBrowserURL = srv.URL
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := oxReadability(ctx, "https://example.com/page")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capturedTimeout < 10 || capturedTimeout > 15 {
		t.Fatalf("expected timeout forwarded as ~15 (clamped to [10,15] given deadline rounding), got %d — "+
			"without timeout forwarding ox-browser's internal retry loop is unbounded by go-search's context", capturedTimeout)
	}
}

// TestOxReadability_NoTimeoutWhenNoDeadline verifies that when the context
// has NO deadline, no timeout field is sent (ox-browser uses its default).
func TestOxReadability_NoTimeoutWhenNoDeadline(t *testing.T) {
	origCirc := oxCirc
	origCfg := cfg
	origHTTP := httpClient
	origReg := reg
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
		httpClient = origHTTP
		reg = origReg
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 10 * time.Second}

	var requestFields map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &requestFields)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":   "t",
			"content": "c",
		})
	}))
	defer srv.Close()
	cfg.OxBrowserURL = srv.URL
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

	_, err := oxReadability(context.Background(), "https://example.com/page")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, hasTimeout := requestFields["timeout"]; hasTimeout {
		t.Error("expected no timeout field when context has no deadline, but got one — " +
			"ox-browser should use its default in this case")
	}
}

// TestOxReadResult_ExtractionRejectedFlag is a unit test on the flag method.
func TestOxReadResult_ExtractionRejectedFlag(t *testing.T) {
	r := oxReadResult{ExtractionNote: oxExtractionRejectedNote}
	if !r.extractionRejected() {
		t.Fatal("extractionRejected must be true for 'extraction_rejected_low_text_ratio'")
	}

	r2 := oxReadResult{ExtractionNote: ""}
	if r2.extractionRejected() {
		t.Fatal("extractionRejected must be false for empty extraction_note")
	}

	r3 := oxReadResult{ExtractionNote: "some_other_note"}
	if r3.extractionRejected() {
		t.Fatal("extractionRejected must be false for unknown extraction_note values")
	}
}

// TestFetchURLContent_GateFallbackNotPreferred is an integration test verifying
// that FetchURLContent does NOT prefer ox-browser gate-fallback content over
// trafilatura when extractionRejected is true, but DOES prepend metadata.
// This is the core answer-quality improvement: the LLM gets clean extracted
// text + metadata context, not a raw document dump.
//
// Setup: a mock HTTP server returns simple HTML (trafilatura extracts short
// content from it). A mock ox-browser /read server returns LONG content with
// extraction_note="extraction_rejected_low_text_ratio" + metadata. The merge
// logic must pick the short clean trafilatura content, not the long
// gate-fallback, and prepend the metadata prefix.
func TestFetchURLContent_GateFallbackNotPreferred(t *testing.T) {
	origCirc := oxCirc
	origCfg := cfg
	origHTTP := httpClient
	origReg := reg
	origProxy := fetcherProxy
	origExtractor := extractorInst
	origCache := cacheInst
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
		httpClient = origHTTP
		reg = origReg
		fetcherProxy = origProxy
		extractorInst = origExtractor
		cacheInst = origCache
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 10 * time.Second}
	cacheInst = nil // disable cache so FetchURLContent doesn't short-circuit

	// Mock HTTP server — returns simple HTML that trafilatura will extract
	// as short clean content.
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Test Article</title></head>
<body><article><h1>Test Article</h1><p>Clean trafilatura extraction content.</p></article></body></html>`))
	}))
	defer htmlSrv.Close()

	// Mock ox-browser /read server — returns LONG gate-fallback content with
	// extraction_rejected_low_text_ratio + metadata. The content is longer
	// than trafilatura's output so the old "pick longer" logic would have
	// preferred it.
	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":           "Test Article",
			"content":         "This is a very long gate-fallback whole document dump that is longer than the trafilatura extraction and should NOT be preferred because extraction was rejected by the quality gate.",
			"published_at":    "2024-06-15",
			"author":          "Jane Doe",
			"language":        "en",
			"extraction_note": oxExtractionRejectedNote,
		})
	}))
	defer oxSrv.Close()

	cfg.OxBrowserURL = oxSrv.URL
	cfg.FetchTimeout = 10 * time.Second
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

	// Real fetcher + extractor — fetcherProxy.FetchBody hits htmlSrv, extractorInst
	// extracts from the returned HTML.
	fetcherProxy = fetch.New(fetch.WithTimeout(10*time.Second), fetch.WithTestNetwork(t, htmlSrv.Listener.Addr().String()))
	extractorInst = extract.New(
		extract.WithMaxContentLen(6000),
		extract.WithFormat(extract.FormatMarkdown),
	)

	_, content, err := FetchURLContent(context.Background(), "http://"+fixtureHost+"/article")
	if err != nil {
		t.Fatalf("FetchURLContent: unexpected error: %v", err)
	}

	// The gate-fallback content must NOT be in the result — trafilatura's
	// clean extraction should win despite being shorter.
	if strings.Contains(content, "gate-fallback whole document dump") {
		t.Fatal("FetchURLContent returned gate-fallback content — extractionRejected " +
			"was not checked; the old 'pick longer' logic is still in place")
	}

	// The clean trafilatura content must be present.
	if !strings.Contains(content, "Clean trafilatura extraction") {
		t.Fatalf("FetchURLContent did not return trafilatura content; got: %q", content)
	}

	// Metadata prefix must be prepended (trafilatura won, so metaPrefix is added).
	if !strings.Contains(content, "Published: 2024-06-15") {
		t.Errorf("metadata prefix (Published) not prepended; got: %q", content)
	}
	if !strings.Contains(content, "Author: Jane Doe") {
		t.Errorf("metadata prefix (Author) not prepended; got: %q", content)
	}
}

// TestFetchURLContent_CleanOxPreferredOverTrafilatura verifies that when
// ox-browser returns a CLEAN extraction (no extraction_note) that is longer
// than trafilatura, it IS preferred — the extractionRejected gate only
// blocks gate-fallback, not clean extractions.
func TestFetchURLContent_CleanOxPreferredOverTrafilatura(t *testing.T) {
	origCirc := oxCirc
	origCfg := cfg
	origHTTP := httpClient
	origReg := reg
	origProxy := fetcherProxy
	origExtractor := extractorInst
	origCache := cacheInst
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
		httpClient = origHTTP
		reg = origReg
		fetcherProxy = origProxy
		extractorInst = origExtractor
		cacheInst = origCache
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 10 * time.Second}
	cacheInst = nil

	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Short</title></head>
<body><article><p>Short.</p></article></body></html>`))
	}))
	defer htmlSrv.Close()

	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":   "Clean Ox Title",
			"content": "This is a clean ox-browser extraction that is longer than trafilatura output and should be preferred because there is no extraction_note.",
		})
	}))
	defer oxSrv.Close()

	cfg.OxBrowserURL = oxSrv.URL
	cfg.FetchTimeout = 10 * time.Second
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

	fetcherProxy = fetch.New(fetch.WithTimeout(10*time.Second), fetch.WithTestNetwork(t, htmlSrv.Listener.Addr().String()))
	extractorInst = extract.New(
		extract.WithMaxContentLen(6000),
		extract.WithFormat(extract.FormatMarkdown),
	)

	title, content, err := FetchURLContent(context.Background(), "http://"+fixtureHost+"/article")
	if err != nil {
		t.Fatalf("FetchURLContent: unexpected error: %v", err)
	}

	// Clean ox content (longer, no extraction_note) must be preferred.
	if !strings.Contains(content, "clean ox-browser extraction") {
		t.Fatalf("FetchURLContent did not return clean ox content; got: %q — "+
			"extractionRejected gate is too aggressive (blocks clean extractions too)", content)
	}
	// Title: trafilatura already set it from <title> — ox title only overrides
	// when trafilatura title is empty (existing merge behavior, not changed).
	if title != "Short" {
		t.Errorf("title: expected 'Short' (trafilatura wins title), got %q", title)
	}
}

// TestOxFetch_TimeoutForwarded verifies that /fetch also forwards the
// context deadline as a per-call timeout.
func TestOxFetch_TimeoutForwarded(t *testing.T) {
	origCirc := oxCirc
	origCfg := cfg
	origHTTP := httpClient
	origReg := reg
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
		httpClient = origHTTP
		reg = origReg
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 10 * time.Second}

	var capturedTimeout int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			URL     string `json:"url"`
			Timeout int    `json:"timeout"`
		}
		_ = json.Unmarshal(body, &req)
		capturedTimeout = req.Timeout
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200,
			"body":   "<html>ok</html>",
		})
	}))
	defer srv.Close()
	cfg.OxBrowserURL = srv.URL
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	_, err := fetchViaOxBrowserFetch(ctx, "https://example.com/page")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capturedTimeout < 8 || capturedTimeout > 12 {
		t.Fatalf("expected timeout forwarded as ~12 (clamped), got %d — "+
			"without timeout forwarding ox-browser's retry loop is unbounded", capturedTimeout)
	}
}

// Ensure breaker is imported (used by newOxCircuit via withTestOxCircuit).
var _ = breaker.ErrOpen
