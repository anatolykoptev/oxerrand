package main

// mcp_auth_test.go — /mcp consumer auth (#423).
//
// Falsification contract (one mutant per guard; each goes RED):
//   (1) TestMCPAuth_Wiring_Enforce_*: drop `Middleware: authMiddlewares()` in
//       buildServerConfig → /mcp answers 200 without a token.
//   (2) TestMCPAuth_Enforce_RejectsMissingAndInvalid: make matchConsumer
//       always succeed (or skip the 401 branch) → unauthenticated request passes.
//   (3) TestMCPAuth_Wiring_ToolScope: drop `mcpConsumerScope()` from
//       MCPReceivingMiddleware → the out-of-scope tools/call executes.
//   (4) TestMCPAuth_Soft_AdmitsAndCounts: remove an incr → counter stays 0.
//   (5) TestParseMCPAuthMode: change the default branch to return off → a typo
//       leaves /mcp open.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	"github.com/anatolykoptev/go-mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func mcpDo(t *testing.T, method, url, token, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestParseMCPAuthMode(t *testing.T) {
	cases := map[string]string{
		"": mcpAuthOff, "off": mcpAuthOff, "OFF": mcpAuthOff,
		"soft": mcpAuthSoft, "enforce": mcpAuthEnforce, "required": mcpAuthEnforce,
		"enforse": mcpAuthEnforce, // typo fails closed
	}
	for in, want := range cases {
		if got := parseMCPAuthMode(in); got != want {
			t.Errorf("parseMCPAuthMode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMCPAuth_Off_NoMiddleware(t *testing.T) {
	if mw := mcpAuthMiddleware(nil, testConsumers(), mcpAuthOff); mw != nil {
		t.Fatal("mode=off must not install a middleware")
	}
}

func TestMCPAuth_Enforce_RejectsMissingAndInvalid(t *testing.T) {
	reg := kitmetrics.NewRegistry()
	mw := mcpAuthMiddleware(reg, testConsumers(), mcpAuthEnforce)
	for _, path := range []string{"/mcp", "/mcp/"} {
		if rr := callTool(mw, path, ""); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s no token: got %d, want 401", path, rr.Code)
		}
		if rr := callTool(mw, path, "Bearer wrong"); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s wrong token: got %d, want 401", path, rr.Code)
		}
		if rr := callTool(mw, path, "Bearer job-token-abc"); rr.Code != http.StatusOK {
			t.Errorf("%s valid token: got %d, want 200", path, rr.Code)
		}
	}
	for _, path := range []string{"/health", "/metrics", "/api/tools/x"} {
		if rr := callTool(mw, path, ""); rr.Code != http.StatusOK {
			t.Errorf("%s must stay outside the /mcp gate; got %d", path, rr.Code)
		}
	}
	if got := reg.Value(metricMCPAuthRejected); got != 4 {
		t.Errorf("rejected counter = %d, want 4", got)
	}
}

func TestMCPAuth_Soft_AdmitsAndCounts(t *testing.T) {
	reg := kitmetrics.NewRegistry()
	mw := mcpAuthMiddleware(reg, testConsumers(), mcpAuthSoft)
	if rr := callTool(mw, "/mcp", ""); rr.Code != http.StatusOK {
		t.Fatalf("soft must admit a missing token; got %d", rr.Code)
	}
	if rr := callTool(mw, "/mcp", "Bearer wrong"); rr.Code != http.StatusOK {
		t.Fatalf("soft must admit an invalid token; got %d", rr.Code)
	}
	if got := reg.Value(metricMCPUnauthenticated); got != 1 {
		t.Errorf("unauthenticated counter = %d, want 1", got)
	}
	if got := reg.Value(metricMCPInvalidAdmitted); got != 1 {
		t.Errorf("invalid-admitted counter = %d, want 1", got)
	}
}

// --- wiring: the exact production Config, a real MCP server, real HTTP ---

func stubTool(server *mcp.Server, name string) {
	type in struct{}
	type out struct {
		Ran string `json:"ran"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: "stub " + name},
		func(context.Context, *mcp.CallToolRequest, in) (*mcp.CallToolResult, out, error) {
			return nil, out{Ran: name}, nil
		})
}

func newWiredServer(t *testing.T, mode string) *httptest.Server {
	t.Helper()
	oldJSON, oldMode, oldREST := restConsumersJSON, mcpAuthMode, restAuthMode
	restConsumersJSON = `{"scoped-client":{"token":"job-token-abc","tools":["raw_web_search"]},"full-client":{"token":"full-token-xyz"}}`
	mcpAuthMode, restAuthMode = mode, restAuthSoft
	t.Cleanup(func() { restConsumersJSON, mcpAuthMode, restAuthMode = oldJSON, oldMode, oldREST })

	server := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	stubTool(server, "raw_web_search")
	stubTool(server, "web_url_read")
	names, err := collectToolNames(context.Background(), server)
	if err != nil || len(names) != 2 {
		t.Fatalf("collectToolNames = %v, %v; want the 2 stub tools", names, err)
	}
	oldTools := registeredTools.Load()
	setRegisteredTools(names)
	t.Cleanup(func() { registeredTools.Store(oldTools) })
	cfg := buildServerConfig()
	cfg.Port = "0"
	return mcpserver.NewTestServer(t, server, cfg)
}

const (
	rpcList = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	rpcCall = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"%s","arguments":{}}}`
)

func callBody(tool string) string { return strings.Replace(rpcCall, "%s", tool, 1) }

func TestMCPAuth_Wiring_Enforce_Gate(t *testing.T) {
	ts := newWiredServer(t, "enforce")
	for _, p := range []string{"/mcp", "/mcp/"} {
		if code, _ := mcpDo(t, http.MethodPost, ts.URL+p, "", rpcList); code != http.StatusUnauthorized {
			t.Errorf("POST %s without token: %d, want 401", p, code)
		}
		if code, _ := mcpDo(t, http.MethodPost, ts.URL+p, "wrong", rpcList); code != http.StatusUnauthorized {
			t.Errorf("POST %s wrong token: %d, want 401", p, code)
		}
		if code, _ := mcpDo(t, http.MethodPost, ts.URL+p, "full-token-xyz", rpcList); code != http.StatusOK {
			t.Errorf("POST %s valid token: %d, want 200", p, code)
		}
	}
	if code, _ := mcpDo(t, http.MethodGet, ts.URL+"/health", "", ""); code != http.StatusOK {
		t.Errorf("/health must stay open; got %d", code)
	}
	// REST_AUTH_MODE is left at its soft default; enforce must still close the
	// REST bridge, which runs the same tools (strictest mode wins).
	if code, _ := mcpDo(t, http.MethodPost, ts.URL+"/api/tools/raw_web_search", "", `{}`); code != http.StatusUnauthorized {
		t.Errorf("tokenless REST call under MCP enforce: %d, want 401", code)
	}
	if code, _ := mcpDo(t, http.MethodGet, ts.URL+"/api/tools", "", ""); code != http.StatusUnauthorized {
		t.Errorf("tokenless REST list under MCP enforce: %d, want 401", code)
	}
	if code, body := mcpDo(t, http.MethodPost, ts.URL+"/api/tools/web_url_read", "full-token-xyz", `{}`); code != http.StatusOK {
		t.Errorf("authenticated REST bridge call broke under MCP enforce: %d %s", code, body)
	}
}

func TestMCPAuth_Wiring_RESTListFilteredByScope(t *testing.T) {
	ts := newWiredServer(t, "enforce")
	_, scoped := mcpDo(t, http.MethodGet, ts.URL+"/api/tools", "job-token-abc", "")
	if !strings.Contains(scoped, "raw_web_search") || strings.Contains(scoped, "web_url_read") {
		t.Errorf("scoped consumer must list only its tools over REST; got %s", scoped)
	}
	_, all := mcpDo(t, http.MethodGet, ts.URL+"/api/tools", "full-token-xyz", "")
	if !strings.Contains(all, "raw_web_search") || !strings.Contains(all, "web_url_read") {
		t.Errorf("unscoped consumer must list every tool over REST; got %s", all)
	}
}

func TestEffectiveAuthModes_StrictestWins(t *testing.T) {
	cases := []struct{ rest, mcp, wantRest string }{
		{restAuthSoft, mcpAuthEnforce, restAuthRequired},
		{restAuthOff, mcpAuthEnforce, restAuthRequired},
		{restAuthSoft, mcpAuthSoft, restAuthSoft},
		{restAuthSoft, mcpAuthOff, restAuthSoft},
	}
	for _, c := range cases {
		if got, _ := effectiveAuthModes(c.rest, c.mcp); got != c.wantRest {
			t.Errorf("effectiveAuthModes(%s,%s) rest = %s, want %s", c.rest, c.mcp, got, c.wantRest)
		}
	}
}

func TestMCPAuth_401CarriesChallenge(t *testing.T) {
	mw := mcpAuthMiddleware(nil, testConsumers(), mcpAuthEnforce)
	if got := callTool(mw, "/mcp", "").Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("mcp 401 WWW-Authenticate = %q, want Bearer", got)
	}
	rmw := restAuthMiddleware(nil, testConsumers(), restAuthRequired)
	if got := callTool(rmw, "/api/tools/x", "").Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("rest missing-token 401 WWW-Authenticate = %q, want Bearer", got)
	}
	if got := callTool(rmw, "/api/tools/x", "Bearer wrong").Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("rest wrong-token 401 WWW-Authenticate = %q, want Bearer", got)
	}
}

// Tool names in a request are client-controlled: only registered names become
// a label; anything else counts as tool="unknown", and a hostile value cannot
// add labels.
func TestMCPAuth_ToolMetricLabel_BoundedByRegistry(t *testing.T) {
	old := registeredTools.Load()
	setRegisteredTools(map[string]bool{"raw_web_search": true})
	t.Cleanup(func() { registeredTools.Store(old) })

	if got := toolLabel("raw_web_search"); got != "raw_web_search" {
		t.Errorf("registered tool label = %q", got)
	}
	for _, hostile := range []string{"nope", "x,consumer=admin", "a}\nb"} {
		if got := toolLabel(hostile); got != "unknown" {
			t.Errorf("toolLabel(%q) = %q, want unknown", hostile, got)
		}
	}

	reg := kitmetrics.NewRegistry()
	id := &mcpIdentity{name: "full-client", consumer: &restConsumer{Token: "t"}}
	ctx := context.WithValue(context.Background(), mcpIdentityKey{}, id)
	h := mcpConsumerScope(reg)(func(context.Context, string, mcp.Request) (mcp.Result, error) { return &mcp.CallToolResult{}, nil })
	for _, name := range []string{"raw_web_search", "made-up-1", "made-up-2"} {
		_, _ = h(ctx, "tools/call", &mcp.ServerRequest[*mcp.CallToolParamsRaw]{Params: &mcp.CallToolParamsRaw{Name: name}})
	}
	snap := reg.Snapshot()
	if snap[kitmetrics.Label(metricMCPToolCalls, "consumer", "full-client", "tool", "unknown")] != 2 ||
		snap[kitmetrics.Label(metricMCPToolCalls, "consumer", "full-client", "tool", "raw_web_search")] != 1 || len(snap) != 2 {
		t.Errorf("series = %v, want one raw_web_search and one unknown(2)", snap)
	}
}

func TestMCPAuth_Wiring_Off_OpenAsToday(t *testing.T) {
	ts := newWiredServer(t, "off")
	if code, _ := mcpDo(t, http.MethodPost, ts.URL+"/mcp", "", rpcList); code != http.StatusOK {
		t.Fatalf("mode off must leave /mcp open; got %d", code)
	}
}

func TestMCPAuth_Wiring_ToolScope(t *testing.T) {
	ts := newWiredServer(t, "enforce")

	_, list := mcpDo(t, http.MethodPost, ts.URL+"/mcp", "job-token-abc", rpcList)
	if !strings.Contains(list, "raw_web_search") || strings.Contains(list, "web_url_read") {
		t.Errorf("scoped consumer must see only its tools; got %s", list)
	}
	_, all := mcpDo(t, http.MethodPost, ts.URL+"/mcp", "full-token-xyz", rpcList)
	if !strings.Contains(all, "raw_web_search") || !strings.Contains(all, "web_url_read") {
		t.Errorf("unscoped consumer must see every tool; got %s", all)
	}

	_, denied := mcpDo(t, http.MethodPost, ts.URL+"/mcp", "job-token-abc", callBody("web_url_read"))
	if !strings.Contains(denied, "tool not permitted: web_url_read") || strings.Contains(denied, `"ran"`) {
		t.Errorf("out-of-scope tools/call must be denied and not run; got %s", denied)
	}
	_, ok := mcpDo(t, http.MethodPost, ts.URL+"/mcp", "job-token-abc", callBody("raw_web_search"))
	if !strings.Contains(ok, `"ran":"raw_web_search"`) {
		t.Errorf("in-scope tools/call must run; got %s", ok)
	}
	_, free := mcpDo(t, http.MethodPost, ts.URL+"/mcp", "full-token-xyz", callBody("web_url_read"))
	if !strings.Contains(free, `"ran":"web_url_read"`) {
		t.Errorf("unscoped consumer must call any tool; got %s", free)
	}
}
