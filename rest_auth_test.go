package main

// rest_auth_test.go — behavior matrix for the REST bridge auth middleware
// (#238). Soft-rollout contract:
//   missing token → allow + count in soft, 401 in required
//   wrong token   → 401 in any active mode
//   valid token   → 200, scope enforced, counted by {consumer,tool}
//
// Falsification contract:
//   (1) TestSoft_MissingToken_AdmitsAndCounts: remove the
//       metricRestUnauthenticated increment → counter stays 0 → RED.
//   (2) TestSoft_WrongToken_Rejected: change matchConsumer to always succeed
//       → request passes → RED.
//   (3) TestSoft_ValidToken_ScopeForbidden: skip the toolSet check →
//       out-of-scope call returns 200 → RED.

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
}

func testConsumers() map[string]*restConsumer {
	return map[string]*restConsumer{
		"scoped-client": {
			Token:   "job-token-abc",
			Tools:   []string{"raw_web_search"},
			toolSet: map[string]bool{"raw_web_search": true},
		},
		"full-client": {
			Token: "full-token-xyz", // no toolSet → all tools
		},
	}
}

func callTool(mw func(http.Handler) http.Handler, path, auth string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, nil)
	req.RemoteAddr = "192.0.2.99:1234"
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rr := httptest.NewRecorder()
	mw(okHandler()).ServeHTTP(rr, req)
	return rr
}

func TestRestAuth_Disabled_NoConsumers(t *testing.T) {
	if mw := restAuthMiddleware(nil, nil, restAuthRequired); mw != nil {
		t.Fatal("middleware must be nil when no consumers are configured")
	}
	if mw := restAuthMiddleware(nil, testConsumers(), restAuthOff); mw != nil {
		t.Fatal("middleware must be nil when mode=off")
	}
}

func TestSoft_MissingToken_AdmitsAndCounts(t *testing.T) {
	reg := kitmetrics.NewRegistry()
	mw := restAuthMiddleware(reg, testConsumers(), restAuthSoft)

	rr := callTool(mw, "/api/tools/research", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("soft mode must admit missing token; got %d", rr.Code)
	}
	if got := reg.Value(metricRestUnauthenticated); got != 1 {
		t.Fatalf("metricRestUnauthenticated must be 1; got %d — "+
			"remove the increment to see RED", got)
	}
}

func TestRequired_MissingToken_Rejected(t *testing.T) {
	reg := kitmetrics.NewRegistry()
	mw := restAuthMiddleware(reg, testConsumers(), restAuthRequired)

	rr := callTool(mw, "/api/tools/research", "")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("required mode must 401 a missing token; got %d", rr.Code)
	}
	if got := reg.Value(metricRestUnauthenticated); got != 0 {
		t.Fatalf("unauthenticated counter must stay 0 in required mode; got %d", got)
	}
}

func TestSoft_WrongToken_Rejected(t *testing.T) {
	reg := kitmetrics.NewRegistry()
	mw := restAuthMiddleware(reg, testConsumers(), restAuthSoft)

	rr := callTool(mw, "/api/tools/research", "Bearer wrong-token")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("a present-but-wrong token must 401 even in soft mode; got %d — "+
			"make matchConsumer always succeed to see RED", rr.Code)
	}
	if got := reg.Value(metricRestAuthRejected); got != 1 {
		t.Fatalf("metricRestAuthRejected must be 1; got %d", got)
	}
}

func TestSoft_ValidToken_InScope_Counted(t *testing.T) {
	old := registeredTools.Load()
	setRegisteredTools(map[string]bool{"raw_web_search": true})
	t.Cleanup(func() { registeredTools.Store(old) })
	reg := kitmetrics.NewRegistry()
	mw := restAuthMiddleware(reg, testConsumers(), restAuthSoft)

	rr := callTool(mw, "/api/tools/raw_web_search", "Bearer job-token-abc")
	if rr.Code != http.StatusOK {
		t.Fatalf("in-scope call must pass; got %d", rr.Code)
	}
	series := reg.Snapshot()
	found := false
	for name := range series {
		if name == "rest_tool_calls_total{consumer=scoped-client,tool=raw_web_search}" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected rest_tool_calls_total{consumer=scoped-client,tool=raw_web_search}; got %v", series)
	}
}

func TestSoft_ValidToken_ScopeForbidden(t *testing.T) {
	reg := kitmetrics.NewRegistry()
	mw := restAuthMiddleware(reg, testConsumers(), restAuthSoft)

	// scoped-client is allowlisted to raw_web_search only; research is out of scope.
	rr := callTool(mw, "/api/tools/research", "Bearer job-token-abc")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("out-of-scope tool must 403 for an identified consumer; got %d — "+
			"skip the toolSet check to see RED", rr.Code)
	}
	if got := reg.Value(metricRestAuthForbidden); got != 1 {
		t.Fatalf("metricRestAuthForbidden must be 1; got %d", got)
	}
}

func TestSoft_ValidToken_NoAllowlist_AllTools(t *testing.T) {
	reg := kitmetrics.NewRegistry()
	mw := restAuthMiddleware(reg, testConsumers(), restAuthSoft)

	rr := callTool(mw, "/api/tools/research", "Bearer full-token-xyz")
	if rr.Code != http.StatusOK {
		t.Fatalf("a consumer without an allowlist may call any tool; got %d", rr.Code)
	}
}

func TestNonToolsPath_NotGated(t *testing.T) {
	reg := kitmetrics.NewRegistry()
	mw := restAuthMiddleware(reg, testConsumers(), restAuthRequired)

	rr := callTool(mw, "/health", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("non-/api/tools paths must not be gated; got %d", rr.Code)
	}
	rr = callTool(mw, "/api/openapi.json", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("openapi must not be gated; got %d", rr.Code)
	}
}

func TestParseRestConsumers(t *testing.T) {
	if got := parseRestConsumers(""); got != nil {
		t.Fatalf("empty string → nil; got %v", got)
	}
	if got := parseRestConsumers("{bad json"); got != nil {
		t.Fatalf("malformed JSON → nil; got %v", got)
	}
	raw, _ := json.Marshal(map[string]any{
		"good":  map[string]any{"token": "tok-1", "tools": []string{"a"}},
		"empty": map[string]any{"token": ""},
	})
	got := parseRestConsumers(string(raw))
	if len(got) != 1 || got["good"] == nil {
		t.Fatalf("empty-token consumer must be dropped; got %v", got)
	}
	if !got["good"].toolSet["a"] {
		t.Fatal("toolSet must be built from tools")
	}
}

func TestParseRestConsumers_SharedTokenDropsBoth(t *testing.T) {
	got := parseRestConsumers(`{"a":{"token":"same","tools":["x"]},"b":{"token":"same"},"c":{"token":"own"}}`)
	if len(got) != 1 || got["c"] == nil {
		t.Fatalf("consumers sharing a token must both be dropped; got %v", got)
	}
}

func TestParseRestConsumers_WarnsOnUnscopedConsumer(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	_ = parseRestConsumers(`{"scoped":{"token":"t1","tools":["x"]},"open":{"token":"secret-t2"}}`)
	out := buf.String()
	if !strings.Contains(out, "consumer=open") || strings.Contains(out, "consumer=scoped") {
		t.Errorf("want one all-tools warning for `open` only; got %s", out)
	}
	if strings.Contains(out, "secret-t2") {
		t.Error("a token must never be logged")
	}
}

func TestRestList_ScopedConsumerSeesOnlyItsTools(t *testing.T) {
	list := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"name":"raw_web_search"},{"name":"web_url_read"}]`))
	})
	mw := restAuthMiddleware(nil, testConsumers(), restAuthSoft)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/tools", nil)
	req.Header.Set("Authorization", "Bearer job-token-abc")
	rr := httptest.NewRecorder()
	mw(list).ServeHTTP(rr, req)
	if body := rr.Body.String(); !strings.Contains(body, "raw_web_search") || strings.Contains(body, "web_url_read") {
		t.Errorf("scoped list = %s", body)
	}
}

// The tool segment of /api/tools/{name} is client-controlled too.
func TestRest_UnknownToolPath_LabelledUnknown(t *testing.T) {
	old := registeredTools.Load()
	setRegisteredTools(map[string]bool{"raw_web_search": true})
	t.Cleanup(func() { registeredTools.Store(old) })
	reg := kitmetrics.NewRegistry()
	mw := restAuthMiddleware(reg, testConsumers(), restAuthSoft)
	_ = callTool(mw, "/api/tools/made-up-tool", "Bearer full-token-xyz")
	snap := reg.Snapshot()
	if snap["rest_tool_calls_total{consumer=full-client,tool=unknown}"] != 1 || len(snap) != 1 {
		t.Errorf("series = %v, want one tool=unknown", snap)
	}
}

// failClosedEmpty: with MCP in enforce and no REST consumers, the REST bridge
// must not be left open behind a closed /mcp.
func TestRestAuthMiddlewareOpts_FailClosedEmpty(t *testing.T) {
	cases := []struct {
		name     string
		mode     string
		failEmpt bool
		wantGate bool
	}{
		{"required+failClosed builds a deny-all gate", restAuthRequired, true, true},
		{"soft+failClosed stays off", restAuthSoft, true, false},
		{"required without failClosed stays off", restAuthRequired, false, false},
		{"off+failClosed stays off", restAuthOff, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mw := restAuthMiddlewareOpts(nil, nil, c.mode, c.failEmpt)
			if (mw != nil) != c.wantGate {
				t.Fatalf("gate built = %v, want %v", mw != nil, c.wantGate)
			}
			if mw != nil {
				if rr := callTool(mw, "/api/tools/x", ""); rr.Code != http.StatusUnauthorized {
					t.Fatalf("tokenless call = %d, want 401", rr.Code)
				}
			}
		})
	}
}

func TestAuthMiddlewares_EnforceEmptyConsumers_RESTClosed(t *testing.T) {
	oldJSON, oldMCP, oldREST := restConsumersJSON, mcpAuthMode, restAuthMode
	restConsumersJSON, mcpAuthMode, restAuthMode = "", "enforce", restAuthSoft
	t.Cleanup(func() { restConsumersJSON, mcpAuthMode, restAuthMode = oldJSON, oldMCP, oldREST })

	h := okHandler()
	for _, mw := range authMiddlewares() {
		h = mw(h)
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/tools/x", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("REST with MCP enforce and no consumers = %d, want 401", rr.Code)
	}
}
