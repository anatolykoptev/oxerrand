package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/extract"
	"github.com/anatolykoptev/go-engine/fetch"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

// fetchCharRig wires FetchURLContent to a page server and an optional ox-browser
// /read stand-in (oxBody nil = ox-browser not configured).
func fetchCharRig(t *testing.T, pageStatus int, pageHTML string, oxBody map[string]any) string {
	t.Helper()
	origCirc, origCfg, origHTTP, origReg := oxCirc, cfg, httpClient, reg
	origProxy, origExtractor, origCache := fetcherProxy, extractorInst, cacheInst
	t.Cleanup(func() {
		oxCirc, cfg, httpClient, reg = origCirc, origCfg, origHTTP, origReg
		fetcherProxy, extractorInst, cacheInst = origProxy, origExtractor, origCache
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 10 * time.Second}
	cacheInst = nil

	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(pageStatus)
		_, _ = w.Write([]byte(pageHTML))
	}))
	t.Cleanup(page.Close)

	cfg.FetchTimeout = 10 * time.Second
	cfg.OxBrowserURL = ""
	if oxBody != nil {
		ox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(oxBody)
		}))
		t.Cleanup(ox.Close)
		cfg.OxBrowserURL = ox.URL
		withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)
	}
	fetcherProxy = fetch.New(fetch.WithTimeout(10*time.Second), fetch.WithTestNetwork(t, page.Listener.Addr().String()))
	extractorInst = extract.New(extract.WithMaxContentLen(6000), extract.WithFormat(extract.FormatMarkdown))
	return "http://" + fixtureHost + "/article"
}

const fetchCharHTML = `<!DOCTYPE html><html><head><title>Char Title</title></head>
<body><article><h1>Char Title</h1><p>Trafilatura body text for the characterization test.</p></article></body></html>`

func TestFetchURLContentCharacterization(t *testing.T) {
	t.Run("page error falls back to ox-browser content and title", func(t *testing.T) {
		u := fetchCharRig(t, http.StatusNotFound, "boom", map[string]any{
			"title": "Ox Title", "content": "Ox fallback content body.", "author": "Jane Doe",
		})
		title, content, err := FetchURLContent(context.Background(), u)
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if title != "Ox Title" || !strings.Contains(content, "Ox fallback content body.") || !strings.Contains(content, "Author: Jane Doe") {
			t.Fatalf("title=%q content=%q", title, content)
		}
	})
	t.Run("page error without ox returns mapped status error", func(t *testing.T) {
		u := fetchCharRig(t, http.StatusNotFound, "nope", nil)
		_, content, err := FetchURLContent(context.Background(), u)
		if err == nil || !strings.Contains(err.Error(), "404") || content != "" {
			t.Fatalf("content=%q err=%v", content, err)
		}
	})
	t.Run("page error with empty ox content returns status error", func(t *testing.T) {
		u := fetchCharRig(t, http.StatusForbidden, "no", map[string]any{"title": "x", "content": ""})
		_, _, err := FetchURLContent(context.Background(), u)
		if err == nil || !strings.Contains(err.Error(), "403") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no ox configured returns trafilatura title and content", func(t *testing.T) {
		u := fetchCharRig(t, http.StatusOK, fetchCharHTML, nil)
		title, content, err := FetchURLContent(context.Background(), u)
		if err != nil || title != "Char Title" || !strings.Contains(content, "Trafilatura body text") {
			t.Fatalf("title=%q content=%q err=%v", title, content, err)
		}
	})
	t.Run("ox failure leaves trafilatura result untouched", func(t *testing.T) {
		u := fetchCharRig(t, http.StatusOK, fetchCharHTML, map[string]any{"title": "Ox", "content": ""})
		title, content, err := FetchURLContent(context.Background(), u)
		if err != nil || title != "Char Title" || strings.Contains(content, "Ox") || !strings.Contains(content, "Trafilatura body text") {
			t.Fatalf("title=%q content=%q err=%v", title, content, err)
		}
	})
	t.Run("longer clean ox content wins and fills a missing title only", func(t *testing.T) {
		long := strings.Repeat("Clean ox extraction sentence number one. ", 12)
		u := fetchCharRig(t, http.StatusOK, fetchCharHTML, map[string]any{"title": "Ox Title", "content": long, "language": "en"})
		title, content, err := FetchURLContent(context.Background(), u)
		if err != nil || title != "Char Title" || !strings.Contains(content, "Clean ox extraction sentence") || strings.Contains(content, "Trafilatura body text") {
			t.Fatalf("title=%q content=%q err=%v", title, content, err)
		}
	})
	t.Run("refused URL never reaches the network", func(t *testing.T) {
		u := fetchCharRig(t, http.StatusOK, fetchCharHTML, nil)
		_ = u
		_, _, err := FetchURLContent(context.Background(), "http://127.0.0.1:1/x")
		if err == nil {
			t.Fatal("expected guard refusal")
		}
	})
}
