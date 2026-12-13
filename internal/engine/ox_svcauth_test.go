package engine

// ox_svcauth_test.go — X-Internal-Secret on every ox-browser call (ox-browser#173).
//
// Falsification contract:
//   - TestOxClients_SendInternalSecret: revert oxPost to a bare
//     httpClient.Do(req) (internal/engine/ox_client.go) → the stand-in records
//     an empty X-Internal-Secret on /fetch and /read → every oxPost-driven
//     subtest goes RED.
//   - Revert (*oxGuardProxy).forwardOnce to a bare oxGuardProxyClient.Do(fwd)
//     (internal/engine/ox_guard_proxy.go) → the "guard proxy" subtest and the
//     "init wiring seam" subtest of TestGoEngineOxFallback_SendsInternalSecret
//     go RED.
//   - TestOxClients_NoSecretToOtherOrigins: the shared httpClient must carry
//     no secret to non-ox origins, and a redirect hop off the ox origin must
//     strip it (net/http copies arbitrary headers across a 302 — without the
//     svcauth strip the foreign server would see the secret → RED).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

// testOxSecret is the sentinel installed as INTERNAL_SERVICE_SECRET.
const testOxSecret = "ox-secret-under-test"

// oxSecretLog records the X-Internal-Secret value seen per request path.
type oxSecretLog struct {
	mu   sync.Mutex
	seen map[string][]string // path -> header values, one entry per inbound request
}

func newOxSecretLog() *oxSecretLog { return &oxSecretLog{seen: map[string][]string{}} }

func (l *oxSecretLog) add(path, secret string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen[path] = append(l.seen[path], secret)
}

func (l *oxSecretLog) got(path string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.seen[path]...)
}

// newOxStandIn starts an httptest ox-browser that records every inbound
// X-Internal-Secret and answers ox-shaped JSON: an oxReadResult envelope on
// /read, an oxFetchResponse envelope everywhere else.
func newOxStandIn(t *testing.T, log *oxSecretLog) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r.URL.Path, r.Header.Get("X-Internal-Secret"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/read" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"title": "stand-in", "content": "stand-in article text", "length": 21,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "body": "<html><body>stand-in</body></html>",
		})
	}))
}

// setupOxSvcAuth points the engine's ox calls at srv and installs the sentinel
// secret. Globals touched are restored on cleanup.
func setupOxSvcAuth(t *testing.T, srv *httptest.Server) {
	t.Helper()
	origCfg := cfg
	origReg := reg
	origHTTP := httpClient
	origCirc := oxCirc
	t.Cleanup(func() {
		cfg = origCfg
		reg = origReg
		httpClient = origHTTP
		oxCirc = origCirc
	})
	t.Setenv("INTERNAL_SERVICE_SECRET", testOxSecret)
	reg = kitmetrics.NewRegistry()
	// A plain client on the shared seam: the production wrap must apply at the
	// call site, not depend on how httpClient was constructed.
	httpClient = &http.Client{Timeout: 5 * time.Second}
	cfg.OxBrowserURL = srv.URL
	cfg.GoWowaRenderURL = ""
	cfg.OxFetchTimeoutSecs = 5
}

// assertSecretAt fails unless every request recorded at path carried the
// sentinel secret — and at least one request arrived (a no-op call must not
// count as success).
func assertSecretAt(t *testing.T, log *oxSecretLog, path string) {
	t.Helper()
	got := log.got(path)
	if len(got) == 0 {
		t.Fatalf("ox stand-in received no request on %s — the production path did not run", path)
	}
	for i, s := range got {
		if s != testOxSecret {
			t.Fatalf("request %d to %s carried X-Internal-Secret %q; want the INTERNAL_SERVICE_SECRET value (ox-browser#173)", i, path, s)
		}
	}
}

// TestOxClients_SendInternalSecret drives every go-search-owned ox-browser
// call site through its real production path and asserts the header arrived.
func TestOxClients_SendInternalSecret(t *testing.T) {
	log := newOxSecretLog()
	oxSrv := newOxStandIn(t, log)
	defer oxSrv.Close()
	setupOxSvcAuth(t, oxSrv)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// /fetch — the ox-escalation transport (browser.go fetchViaOxBrowserFetch).
	t.Run("fetch", func(t *testing.T) {
		if _, err := fetchViaOxBrowserFetch(ctx, "https://example.com/page"); err != nil {
			t.Fatalf("fetchViaOxBrowserFetch: %v", err)
		}
		assertSecretAt(t, log, "/fetch")
	})

	// /read — the readability transport (oxreadability.go → oxPost).
	t.Run("readability", func(t *testing.T) {
		if _, err := oxReadability(ctx, "https://example.com/article"); err != nil {
			t.Fatalf("oxReadability: %v", err)
		}
		assertSecretAt(t, log, "/read")
	})

	// The always-on parallel DDG leg (search_oxbrowser.go → oxExecute → oxPost).
	t.Run("search leg", func(t *testing.T) {
		_ = searchViaOxBrowser(ctx, "test query", "")
		assertSecretAt(t, log, "/fetch")
	})

	// The OxBrowserFetch injected into go-engine's SearchDirect — driven
	// through the real wiring (search.go directSearchConfig).
	t.Run("injected OxBrowserFetch", func(t *testing.T) {
		origFD, origFP := fetcherDirect, fetcherProxy
		origEsc, origConc := cfg.OxBrowserEscalate, cfg.OxBrowserConcurrency
		t.Cleanup(func() {
			fetcherDirect, fetcherProxy = origFD, origFP
			cfg.OxBrowserEscalate, cfg.OxBrowserConcurrency = origEsc, origConc
		})
		fetcherDirect = fetch.New(fetch.WithDirectFirst(true))
		fetcherProxy = fetch.New()
		cfg.OxBrowserEscalate = true
		cfg.OxBrowserConcurrency = 2
		dcfg := directSearchConfig()
		if dcfg.OxBrowserFetch == nil {
			t.Fatal("directSearchConfig did not inject OxBrowserFetch — the escalation wiring changed")
		}
		if _, err := dcfg.OxBrowserFetch(ctx, "https://eng.example/serp?q=x"); err != nil {
			t.Fatalf("dcfg.OxBrowserFetch: %v", err)
		}
		assertSecretAt(t, log, "/fetch")
	})

	// The guard proxy forwarder (ox_guard_proxy.go → real upstream).
	t.Run("guard proxy", func(t *testing.T) {
		gp := startOxGuardProxy(oxSrv.URL)
		if gp == nil {
			t.Fatal("startOxGuardProxy returned nil")
		}
		t.Cleanup(func() { gp.close() })
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			"http://"+gp.addr+"/fetch-smart", strings.NewReader(`{"url":"https://example.com/t"}`))
		if err != nil {
			t.Fatalf("build proxy request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("guard proxy call: %v", err)
		}
		_ = resp.Body.Close()
		assertSecretAt(t, log, "/fetch-smart")
	})
}

// TestGoEngineOxFallback_SendsInternalSecret proves the bumped go-engine
// (v1.55.0) authenticates itself: its fetch fallback to ox-browser carries the
// header with only the env var present. The "library" subtest isolates the
// vendored client; the "init wiring seam" subtest runs the exact
// startOxGuardProxy + fetch.WithOxBrowser(gp.addr) sequence init.go uses, so
// the whole chain (go-engine → guard proxy → upstream) is covered.
func TestGoEngineOxFallback_SendsInternalSecret(t *testing.T) {
	// Primary returns 403 → FetchBody runs the ox-browser fallback.
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer primary.Close()

	log := newOxSecretLog()
	oxSrv := newOxStandIn(t, log)
	defer oxSrv.Close()
	setupOxSvcAuth(t, oxSrv)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	t.Run("library direct", func(t *testing.T) {
		f := fetch.New(fetch.WithTimeout(10*time.Second), fetch.WithOxBrowser(oxSrv.URL),
			fetch.WithTestNetwork(t, primary.Listener.Addr().String()))
		body, err := f.FetchBody(ctx, "http://"+fixtureHost+"/")
		if err != nil {
			t.Fatalf("FetchBody: %v", err)
		}
		if !strings.Contains(string(body), "stand-in") {
			t.Fatalf("fallback body = %q", string(body))
		}
		assertSecretAt(t, log, "/fetch")
	})

	t.Run("init wiring seam", func(t *testing.T) {
		gp := startOxGuardProxy(oxSrv.URL)
		if gp == nil {
			t.Fatal("startOxGuardProxy returned nil")
		}
		t.Cleanup(func() { gp.close() })
		// init.go verbatim: fetch.WithOxBrowser("http://" + gp.addr).
		orig := fetcherProxy
		t.Cleanup(func() { fetcherProxy = orig })
		fetcherProxy = fetch.New(
			fetch.WithTimeout(10*time.Second),
			fetch.WithOxBrowser("http://"+gp.addr),
			fetch.WithTestNetwork(t, primary.Listener.Addr().String()),
		)
		body, err := fetcherProxy.FetchBody(ctx, "http://"+fixtureHost+"/")
		if err != nil {
			t.Fatalf("FetchBody via guard proxy: %v", err)
		}
		if !strings.Contains(string(body), "stand-in") {
			t.Fatalf("fallback body = %q", string(body))
		}
		assertSecretAt(t, log, "/fetch")
	})
}

// TestOxClients_NoSecretToOtherOrigins proves the secret is scoped to the ox
// origin: the shared httpClient carries nothing to a foreign host, and a
// redirect off the ox origin strips it.
func TestOxClients_NoSecretToOtherOrigins(t *testing.T) {
	var mu sync.Mutex
	var otherSecrets []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		otherSecrets = append(otherSecrets, r.Header.Get("X-Internal-Secret"))
		mu.Unlock()
		_, _ = w.Write([]byte("ok"))
	}))
	defer other.Close()

	log := newOxSecretLog()
	// This stand-in 302s every request to the foreign origin.
	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r.URL.Path, r.Header.Get("X-Internal-Secret"))
		http.Redirect(w, r, other.URL+"/landing", http.StatusFound)
	}))
	defer oxSrv.Close()
	setupOxSvcAuth(t, oxSrv)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// (a) proxyRequestDirect is a real production caller to an arbitrary non-ox
	// URL. It now has its own destination-guarded client, which refuses the
	// loopback fixture; point it at the shared httpClient (the object this
	// assertion is about) through the test seam.
	origDirect := proxyDirectClient
	proxyDirectClient = httpClient
	t.Cleanup(func() { proxyDirectClient = origDirect })
	if _, err := proxyRequestDirect(ctx, http.MethodGet, other.URL+"/plain", nil, nil); err != nil {
		t.Fatalf("proxyRequestDirect: %v", err)
	}
	mu.Lock()
	if got := otherSecrets[len(otherSecrets)-1]; got != "" {
		t.Fatalf("shared httpClient leaked X-Internal-Secret to a non-ox origin: %q", got)
	}
	mu.Unlock()

	// (b) ox stand-in 302s to the foreign origin. The wrapped client follows
	// the hop; the secret must be stripped (net/http copies arbitrary headers
	// across redirects — without the svcauth strip it would leak).
	_, _ = fetchViaOxBrowserFetch(ctx, "https://example.com/redir")
	assertSecretAt(t, log, "/fetch") // the ox hop itself carried the secret
	mu.Lock()
	defer mu.Unlock()
	for i, s := range otherSecrets {
		if s != "" {
			t.Fatalf("request %d to a foreign origin carried X-Internal-Secret %q — secret must never leave the ox origin", i, s)
		}
	}
}
