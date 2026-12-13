package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/extract"
	"github.com/anatolykoptev/go-engine/fetch"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

// A URL go-engine's destination guard refuses must not be answered from the
// parallel ox-browser /read result: the refusal is terminal. The ox stand-in here
// returns content for any URL, as an unguarded renderer would.
// Mutation: internal/engine/fetch.go FetchURLContent, delete the
// errors.Is(err, fetch.ErrSSRFBlocked) clause of the early return.
func TestFetchURLContent_GuardRefusal_IsTerminal_NoOxSubstitution(t *testing.T) {
	assertNoOxSubstitution(t, func(t *testing.T, internalURL string) (string, error) {
		_, content, err := FetchURLContent(context.Background(), internalURL+"/health")
		return content, err
	}, fetch.ErrSSRFBlocked)
}

// A name that does not resolve is refused fail closed by go-engine
// (fetch.ErrResolveFailed), and that is terminal too: ox-browser could resolve it
// to an address the local lookup never saw. The .invalid TLD never resolves
// (RFC 6761); whether the lookup fails or times out, the result is the same.
// Mutation: internal/engine/fetch.go FetchURLContent, delete the
// errors.Is(err, fetch.ErrResolveFailed) clause of the early return.
func TestFetchURLContent_ResolveFailure_IsTerminal_NoOxSubstitution(t *testing.T) {
	assertNoOxSubstitution(t, func(t *testing.T, _ string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, content, err := FetchURLContent(ctx, "http://no-such-host.invalid/page")
		return content, err
	}, fetch.ErrResolveFailed)
}

// assertNoOxSubstitution runs fetchFn with an ox stand-in that answers any URL
// with content, and requires the call to fail with want and no content.
func assertNoOxSubstitution(t *testing.T, fetchFn func(t *testing.T, internalURL string) (string, error), want error) {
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

	var internalHits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		internalHits.Add(1)
		_, _ = w.Write([]byte("<html><body>internal service body</body></html>"))
	}))
	defer internal.Close()

	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":   "From ox",
			"content": "content an unguarded renderer would return for an internal URL",
		})
	}))
	defer oxSrv.Close()

	cfg.OxBrowserURL = oxSrv.URL
	cfg.FetchTimeout = 10 * time.Second
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

	// No proxy, direct-first off: the configuration production ran with.
	fetcherProxy = fetch.New(fetch.WithTimeout(10 * time.Second))
	extractorInst = extract.New(extract.WithMaxContentLen(6000), extract.WithFormat(extract.FormatMarkdown))

	content, err := fetchFn(t, internal.URL)
	if !errors.Is(err, want) {
		t.Fatalf("FetchURLContent error = %v (content %q), want errors.Is %v", err, content, want)
	}
	if content != "" {
		t.Fatalf("content = %q, want none for a refused URL", content)
	}
	if got := internalHits.Load(); got != 0 {
		t.Fatalf("internal server saw %d request(s), want 0", got)
	}
}
