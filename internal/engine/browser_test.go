package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestFetchWithWowaRender_Transport covers the fetchWithWowaRender function
// with a stub HTTP server standing in for renderer.
//
// Falsification: revert fetchWithWowaRender to the old ox-browser /fetch path
// (remove the wowaRenderResponse decode + error checks) → the empty-html and
// remote-error cases stop returning errors → those subtests go RED.
func TestFetchWithWowaRender_Transport(t *testing.T) {
	cases := []struct {
		name       string
		response   func() wowaRenderResponse
		rawBody    []byte // when non-nil, written verbatim instead of JSON-encoding response
		httpStatus int
		wantHTML   string
		wantErrSub string // non-empty → expect an error containing this substring
	}{
		{
			name: "happy path returns rendered HTML",
			response: func() wowaRenderResponse {
				return wowaRenderResponse{
					URL:       "https://duckduckgo.com/html/",
					HTML:      "<html><body><div class='result__snippet'>hello</div></body></html>",
					Title:     "DuckDuckGo Search",
					Status:    200,
					ElapsedMS: 1750,
				}
			},
			httpStatus: http.StatusOK,
			wantHTML:   "<html>",
		},
		{
			name: "empty html without error field returns error",
			response: func() wowaRenderResponse {
				return wowaRenderResponse{
					URL:    "https://duckduckgo.com/html/",
					HTML:   "",
					Status: 200,
				}
			},
			httpStatus: http.StatusOK,
			wantErrSub: "empty html",
		},
		{
			name: "non-empty error field returns error regardless of html",
			response: func() wowaRenderResponse {
				return wowaRenderResponse{
					URL:   "https://duckduckgo.com/html/",
					HTML:  "",
					Error: "render timeout after 20s",
				}
			},
			httpStatus: http.StatusOK,
			wantErrSub: "remote error",
		},
		{
			name: "non-200 HTTP status returns error",
			response: func() wowaRenderResponse {
				return wowaRenderResponse{}
			},
			httpStatus: http.StatusInternalServerError,
			wantErrSub: "status 500",
		},
		{
			name:       "invalid json response returns error",
			rawBody:    []byte("not-json{{{"),
			httpStatus: http.StatusOK,
			wantErrSub: "decode",
		},
		{
			// Falsification: remove the truncation-detection block in
			// fetchWithWowaRender → len(raw)==limit falls through to
			// json.Unmarshal which returns "unexpected end of JSON input"
			// → wantErrSub "truncated" no longer matches → RED.
			name:       "body at size limit returns truncated error not decode error",
			rawBody:    bytes.Repeat([]byte("x"), wowaRenderBodyLimit+100),
			httpStatus: http.StatusOK,
			wantErrSub: "truncated",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("expected POST, got %s", r.Method)
				}
				if ct := r.Header.Get("Content-Type"); ct != "application/json" {
					t.Errorf("expected Content-Type application/json, got %s", ct)
				}

				w.WriteHeader(tc.httpStatus)

				if tc.rawBody != nil {
					_, _ = w.Write(tc.rawBody)
					return
				}
				_ = json.NewEncoder(w).Encode(tc.response())
			}))
			defer srv.Close()

			// Point the package cfg at our stub server.
			origCfg := cfg
			cfg.GoWowaRenderURL = srv.URL
			t.Cleanup(func() { cfg = origCfg })

			html, err := fetchWithWowaRender(context.Background(), "https://duckduckgo.com/html/")

			if tc.wantErrSub != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil (html=%q)", tc.wantErrSub, html)
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Errorf("error %q does not contain %q", err.Error(), tc.wantErrSub)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(html, tc.wantHTML) {
				t.Errorf("html %q does not contain %q", html, tc.wantHTML)
			}
		})
	}
}

// TestFetchWithWowaRender_TimeoutConfig verifies that:
//   - The request body carries timeout_secs equal to GoWowaRenderTimeoutSecs.
//   - The request body carries wait="domcontentloaded" (faster than default "load").
//   - renderHTTPTimeout adds a 4s buffer above the per-render timeout, preserving
//     the ordering invariant (HTTP client deadline > render timeout_secs).
//
// Falsification: hardcode TimeoutSecs: 20 in fetchWithWowaRender (revert to old
// literal) → gotTimeoutSecs == 20 != wantTimeoutSecs (8) → RED.
// Falsification of wait: remove Wait field from wowaRenderRequest → gotWait == ""
// != "domcontentloaded" → RED.
// Falsification of ordering invariant: change renderHTTPTimeout to return
// time.Duration(n)*time.Second (no buffer) → the ordering subtest fails → RED.
func TestFetchWithWowaRender_TimeoutConfig(t *testing.T) {
	const wantTimeoutSecs = 8
	const wantWait = "domcontentloaded"

	var gotTimeoutSecs int
	var gotWait string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req wowaRenderRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("failed to decode request body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotTimeoutSecs = req.TimeoutSecs
		gotWait = req.Wait
		_ = json.NewEncoder(w).Encode(wowaRenderResponse{
			URL:  "https://duckduckgo.com/html/",
			HTML: "<html><body>ok</body></html>",
		})
	}))
	defer srv.Close()

	origCfg := cfg
	cfg.GoWowaRenderURL = srv.URL
	cfg.GoWowaRenderTimeoutSecs = wantTimeoutSecs
	t.Cleanup(func() { cfg = origCfg })

	if _, err := fetchWithWowaRender(context.Background(), "https://duckduckgo.com/html/"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// The configured timeout_secs must flow through to the request body.
	if gotTimeoutSecs != wantTimeoutSecs {
		t.Errorf("request body timeout_secs = %d, want %d", gotTimeoutSecs, wantTimeoutSecs)
	}

	// The wait strategy must be domcontentloaded (not the renderer default "load").
	if gotWait != wantWait {
		t.Errorf("request body wait = %q, want %q", gotWait, wantWait)
	}

	// HTTP client deadline must exceed the render timeout_secs (ordering invariant).
	httpDeadline := renderHTTPTimeout(wantTimeoutSecs)
	renderDeadline := time.Duration(wantTimeoutSecs) * time.Second
	if httpDeadline <= renderDeadline {
		t.Errorf("renderHTTPTimeout(%d) = %v, want > %v (ordering invariant: HTTP > render)",
			wantTimeoutSecs, httpDeadline, renderDeadline)
	}
}

// TestProbeWowaRender checks the startup reachability probe.
//
// Falsification: remove the probeWowaRender function body (return nil always)
// → the "unreachable endpoint" subtest expects an error but gets nil → RED.
func TestProbeWowaRender(t *testing.T) {
	t.Run("reachable endpoint returns nil", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Accepts HEAD (probe) and returns 405 for any other method — still reachable.
			w.WriteHeader(http.StatusMethodNotAllowed)
		}))
		defer srv.Close()

		if err := probeWowaRender(srv.URL); err != nil {
			t.Errorf("expected nil error for reachable endpoint, got: %v", err)
		}
	})

	t.Run("unreachable endpoint returns error", func(t *testing.T) {
		// Use a server URL after it has been closed — guaranteed to be unreachable.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		srv.Close()

		if err := probeWowaRender(srv.URL); err == nil {
			t.Error("expected error for unreachable endpoint, got nil")
		}
	})
}

// TestBrowserAvailable verifies that BrowserAvailable requires BOTH
// OxBrowserEscalate=true AND a non-empty OxBrowserURL.
//
// Falsification: change BrowserAvailable to return cfg.GoWowaRenderURL != ""
// (old behaviour) → the "escalate=false" subtest expects false but gets true → RED.
func TestBrowserAvailable(t *testing.T) {
	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })

	t.Run("escalate=false url=set → false", func(t *testing.T) {
		cfg.OxBrowserEscalate = false
		cfg.OxBrowserURL = "http://browser.example:8907"
		if BrowserAvailable() {
			t.Error("expected false when OxBrowserEscalate=false, got true")
		}
	})

	t.Run("escalate=true url=empty → false", func(t *testing.T) {
		cfg.OxBrowserEscalate = true
		cfg.OxBrowserURL = ""
		if BrowserAvailable() {
			t.Error("expected false when OxBrowserURL is empty, got true")
		}
	})

	t.Run("escalate=true url=set → true", func(t *testing.T) {
		cfg.OxBrowserEscalate = true
		cfg.OxBrowserURL = "http://browser.example:8907"
		if !BrowserAvailable() {
			t.Error("expected true when OxBrowserEscalate=true and URL set, got false")
		}
	})
}

// TestFetchViaWowaFallback_ErrorWrapping verifies that when the wowa render
// fallback fails, the returned error preserves BOTH the original ox-fetch error
// (origErr) and the render error — so the caller sees the real original cause,
// not just "circuit open" (finding F5: the pre-existing code dropped origErr).
//
// Mutation: revert the error wrapping to drop origErr (e.g. return only
// fmt.Errorf("wowa render fallback failed: %w", renderErr)) → the assertion
// "error contains origErr text" RED.
func TestFetchViaWowaFallback_ErrorWrapping(t *testing.T) {
	// renderer server that always fails (returns 500).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })
	cfg.GoWowaRenderURL = srv.URL
	cfg.GoWowaRenderTimeoutSecs = 2

	origErr := errors.New("ox fetch: circuit open")
	_, err := fetchViaWowaFallback(context.Background(), "https://example.com/page", origErr)
	if err == nil {
		t.Fatal("expected error from failed wowa fallback, got nil")
	}
	if !strings.Contains(err.Error(), "circuit open") {
		t.Fatalf("error must preserve origErr; got %q — "+
			"F5 regression: origErr was dropped from the error chain", err.Error())
	}
	if !strings.Contains(err.Error(), "wowa render fallback failed") {
		t.Fatalf("error must contain the wowa render failure; got %q", err.Error())
	}
}

// TestWowaCalls_SendInternalSecret: renderer rejects requests without
// X-Internal-Secret, so both the render call and the startup probe must send
// the configured INTERNAL_SERVICE_SECRET.
//
// Falsification: delete the setWowaAuth(req) call in
// fetchWithWowaRenderTimeout (browser.go) → the render subtest sees an empty
// header → RED. Same for the call in probeWowaRender.
func TestWowaCalls_SendInternalSecret(t *testing.T) {
	const secret = "s3cret"
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.Header.Get(wowaSecretHeader))
		_ = json.NewEncoder(w).Encode(wowaRenderResponse{URL: "https://x", HTML: "<html></html>"})
	}))
	defer srv.Close()

	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })
	cfg.GoWowaRenderURL = srv.URL
	cfg.GoWowaRenderTimeoutSecs = 2
	cfg.GoWowaInternalSecret = secret

	if _, err := fetchWithWowaRender(context.Background(), "https://x"); err != nil {
		t.Fatalf("render: %v", err)
	}
	if err := probeWowaRender(srv.URL); err != nil {
		t.Fatalf("probe: %v", err)
	}
	want := []string{http.MethodPost + " " + secret, http.MethodHead + " " + secret}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("requests = %q, want %q", got, want)
	}
}

// TestFetchWithOxBrowser_SpentParentBudget_ShortCircuits verifies that an
// already-spent parent leg budget never reaches oxExecute or the renderer
// fallback: fetchWithOxBrowser must fail immediately with the budget-spent
// error instead of deriving a doomed primary context and making noise.
//
// Falsification: remove the budget <= 0 short-circuit in fetchWithOxBrowser →
// the returned error is the ox transport's context error instead of
// "leg budget spent" → RED.
func TestFetchWithOxBrowser_SpentParentBudget_ShortCircuits(t *testing.T) {
	setLegTestEnv(t, time.Second)
	var oxHits, wowaHits atomic.Int32
	cfg.OxBrowserURL = hangServer(t, &oxHits).URL
	cfg.GoWowaRenderURL = hangServer(t, &wowaHits).URL
	cfg.GoWowaRenderTimeoutSecs = 5

	for _, tc := range []struct {
		name          string
		parentTimeout time.Duration
	}{
		{name: "already expired parent", parentTimeout: -time.Millisecond},
		{name: "nearly expired parent", parentTimeout: time.Nanosecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancel := context.WithTimeout(context.Background(), tc.parentTimeout)
			created := time.Now()
			_, err := fetchWithOxBrowser(parent, "https://html.duckduckgo.com/html/?q=x")
			elapsed := time.Since(created)
			cancel()

			if err == nil {
				t.Fatal("expected a budget-spent error, got nil")
			}
			if !strings.HasPrefix(err.Error(), "ox fetch: leg budget spent") {
				t.Fatalf("error %q is not the short-circuit budget-spent error", err.Error())
			}
			// The parent deadline is effectively zero. This bound is deliberately
			// loose for CI scheduling, but far below the detached multi-second
			// ox/wowa timeouts the parent deadline is meant to prevent.
			if elapsed > 50*time.Millisecond {
				t.Fatalf("fetchWithOxBrowser took %v with an already-spent parent deadline", elapsed)
			}
		})
	}

	if oxHits.Load() != 0 {
		t.Fatalf("ox primary must not be called with a spent parent budget; hits=%d", oxHits.Load())
	}
	if wowaHits.Load() != 0 {
		t.Fatalf("wowa fallback must not be called with a spent parent budget; hits=%d", wowaHits.Load())
	}
}

// TestInitBrowser_EmptyRenderURL: with GO_WOWA_RENDER_URL unset (the default)
// initBrowser reports escalation as disabled and must not probe an empty URL,
// even when OX_BROWSER_ESCALATE is on.
//
// Falsification: drop the `cfg.GoWowaRenderURL != ""` condition from the probe
// in initBrowser → a "render probe ... unreachable" warning is logged for the
// empty URL → this test goes RED.
func TestInitBrowser_EmptyRenderURL(t *testing.T) {
	origCfg := cfg
	origLog := slog.Default()
	t.Cleanup(func() {
		cfg = origCfg
		slog.SetDefault(origLog)
	})
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	cfg.GoWowaRenderURL = ""
	cfg.OxBrowserEscalate = true

	initBrowser()

	out := buf.String()
	if !strings.Contains(out, "browser: disabled (no GO_WOWA_RENDER_URL)") {
		t.Errorf("want a 'disabled' log line for an empty render URL, got: %s", out)
	}
	if strings.Contains(out, "render probe") {
		t.Errorf("empty render URL must not be probed, got: %s", out)
	}
}
