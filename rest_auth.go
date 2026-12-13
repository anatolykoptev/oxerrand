package main

// rest_auth.go — per-consumer bearer auth + attribution for the REST bridge
// (/api/tools*). Issue #238.
//
// go-mcpserver's BearerAuth wraps /api hard (missing token → 401), which is
// the wrong rollout order for consumers that have never sent a token. This
// middleware supports a gradual rollout:
//   - no REST_CONSUMERS configured          → middleware not installed (no-op)
//   - REST_AUTH_MODE=soft (default)         → missing token: allow + warn once
//     per caller IP + count; present-but-wrong token: 401
//   - REST_AUTH_MODE=required               → missing token: 401
//   - a token matching a consumer's `tools` allowlist entry restriction → 403
//     on out-of-scope tool calls (denied even in soft mode: the caller is
//     identified, scope is enforceable)
//   - REST_AUTH_MODE=off                    → everything allowed (kill-switch)
//
// Identity lands in rest_tool_calls_total{consumer,tool} — spend becomes
// attributable per consumer, which is the prerequisite for per-consumer
// quotas on paid/quota-limited sources (Brave API, Marginalia, LLM).
//
// Scope is the REST bridge only. The /mcp endpoint is gated by the same
// consumer data under its own switch (MCP_AUTH_MODE, default off) — see
// mcp_auth.go (#423).

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	"github.com/anatolykoptev/go-mcpserver"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// Metric names — constants hold the bare name; the registry namespace
// supplies the prefix at exposition time (#237).
const (
	// rest_tool_calls_total{consumer,tool} — an authenticated call to a tool.
	metricRestToolCalls = "rest_tool_calls_total"
	// rest_unauthenticated_calls_total — a /api/tools call with no token
	// while soft mode admitted it. The whole point of the rollout: this series
	// going quiet means the last unauthenticated caller is migrated.
	metricRestUnauthenticated = "rest_unauthenticated_calls_total"
	// rest_auth_rejected_total — present-but-wrong token (401).
	metricRestAuthRejected = "rest_auth_rejected_total"
	// rest_auth_forbidden_total — valid token, out-of-scope tool (403).
	metricRestAuthForbidden = "rest_auth_forbidden_total"
)

// restConsumer is one configured REST caller.
type restConsumer struct {
	Token   string   `json:"token"`
	Tools   []string `json:"tools"` // nil/empty = all tools allowed
	toolSet map[string]bool
}

// parseRestConsumers parses REST_CONSUMERS JSON:
//
//	{"scoped-client": {"token": "...", "tools": ["raw_web_search"]},
//	 "full-client": {"token": "..."}}
//
// A consumer without `tools` may call every tool. Malformed JSON or a
// consumer with an empty token is dropped with a warning (fail-open at
// config level — a typo must not silently disable auth for everyone; the
// dropped consumer's calls then fail auth loudly instead).
func parseRestConsumers(raw string) map[string]*restConsumer {
	if raw == "" {
		return nil
	}
	var parsed map[string]*restConsumer
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		slog.Error("rest auth: REST_CONSUMERS is not valid JSON — auth disabled", slog.Any("error", err))
		return nil
	}
	for name, c := range parsed {
		if c == nil || c.Token == "" {
			slog.Warn("rest auth: consumer has empty token — dropped", slog.String("consumer", name))
			delete(parsed, name)
			continue
		}
		if len(c.Tools) > 0 {
			c.toolSet = make(map[string]bool, len(c.Tools))
			for _, t := range c.Tools {
				c.toolSet[t] = true
			}
		}
	}
	dropSharedTokens(parsed)
	for name, c := range parsed {
		if c.toolSet == nil {
			slog.Warn("auth: consumer has no `tools` allowlist — it may call ALL tools",
				slog.String("consumer", name))
		}
	}
	if len(parsed) == 0 {
		return nil
	}
	return parsed
}

// dropSharedTokens removes every consumer whose token another consumer also
// uses. With a shared token the caller's identity (attribution, tool scope) is
// ambiguous — a scoped consumer could borrow an unscoped one's access — so
// all holders are dropped and their calls fail auth loudly. Names only are
// logged, never a token.
func dropSharedTokens(parsed map[string]*restConsumer) {
	byToken := make(map[string][]string, len(parsed))
	for name, c := range parsed {
		byToken[c.Token] = append(byToken[c.Token], name)
	}
	for _, names := range byToken {
		if len(names) < 2 {
			continue
		}
		sort.Strings(names)
		slog.Error("auth: consumers share one token — all of them dropped",
			slog.String("consumers", strings.Join(names, ",")))
		for _, n := range names {
			delete(parsed, n)
		}
	}
}

// registeredTools is the set of tool names the server actually serves, filled
// once at startup (setRegisteredTools). Metric labels take a tool name only
// from this set: the name in a request is client-controlled and would
// otherwise mint an unbounded number of series.
var registeredTools atomic.Pointer[map[string]bool]

func setRegisteredTools(names map[string]bool) { registeredTools.Store(&names) }

// toolLabel returns name when it is a registered tool, else "unknown".
func toolLabel(name string) string {
	if m := registeredTools.Load(); m != nil && (*m)[name] {
		return name
	}
	return "unknown"
}

const wwwAuthenticate = "Bearer"

// unauthorized writes a 401 with the challenge header.
func unauthorized(w http.ResponseWriter, body string) {
	w.Header().Set("WWW-Authenticate", wwwAuthenticate)
	http.Error(w, body, http.StatusUnauthorized)
}

// restAuthMode values.
const (
	restAuthOff      = "off"
	restAuthSoft     = "soft"
	restAuthRequired = "required"
)

// restMiddlewares returns the mcpserver.Config.Middleware slice — empty when
// REST auth is not configured (the whole check is a no-op without secrets,
// per the rollout contract).
func restMiddlewares(consumers map[string]*restConsumer, mode string, failClosedEmpty bool) []mcpserver.Middleware {
	mw := restAuthMiddlewareOpts(engine.Reg(), consumers, mode, failClosedEmpty)
	if mw == nil {
		return nil
	}
	slog.Info("rest auth: enabled",
		slog.String("mode", mode),
		slog.Int("consumers", len(consumers)))
	return []mcpserver.Middleware{mw}
}

// restAuthMiddleware builds the middleware, or nil when auth is disabled
// (no consumers configured, or mode=off).
func restAuthMiddleware(reg *kitmetrics.Registry, consumers map[string]*restConsumer, mode string) func(http.Handler) http.Handler {
	return restAuthMiddlewareOpts(reg, consumers, mode, false)
}

// restGateDisabled reports whether no REST gate is built: mode off, or no
// consumers unless failClosedEmpty asks for a required-mode deny-all gate.
func restGateDisabled(consumers int, mode string, failClosedEmpty bool) bool {
	return mode == restAuthOff ||
		(consumers == 0 && (!failClosedEmpty || mode != restAuthRequired))
}

// serveRestMissingToken handles a /api/tools* call with no token: soft admits
// (counted, warned once per caller IP), required rejects.
func serveRestMissingToken(w http.ResponseWriter, r *http.Request, next http.Handler,
	mode string, incr func(string), warned *sync.Map) {
	if mode == restAuthRequired {
		incr(metricRestAuthRejected)
		unauthorized(w, `{"error":"missing bearer token"}`)
		return
	}
	incr(metricRestUnauthenticated)
	ip := remoteIP(r)
	if _, seen := warned.LoadOrStore(ip, true); !seen {
		slog.Warn("rest auth: unauthenticated /api/tools call admitted (soft mode)",
			slog.String("remote_ip", ip),
			slog.String("path", r.URL.Path))
	}
	next.ServeHTTP(w, r)
}

// restAuthMiddlewareOpts is restAuthMiddleware with failClosedEmpty: when set,
// a required-mode gate is built even with no consumers (it then rejects every
// /api/tools* call). authMiddlewares sets it when MCP is in enforce, so an
// empty REST_CONSUMERS cannot leave the REST bridge open behind a closed /mcp.
func restAuthMiddlewareOpts(reg *kitmetrics.Registry, consumers map[string]*restConsumer, mode string, failClosedEmpty bool) func(http.Handler) http.Handler {
	if restGateDisabled(len(consumers), mode, failClosedEmpty) {
		return nil
	}

	// warnOnce: one missing-token warning per caller IP — enough signal to
	// find unmigrated callers without flooding the log.
	var warned sync.Map

	incr := func(name string) {
		if reg != nil {
			reg.Incr(name)
		}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Scope: REST bridge tool paths only (/api/tools, /api/tools/{name}).
			// /api/openapi.json, /health, /metrics stay open.
			if !strings.HasPrefix(r.URL.Path, "/api/tools") {
				next.ServeHTTP(w, r)
				return
			}

			token := bearerToken(r.Header.Get("Authorization"))
			if token == "" {
				serveRestMissingToken(w, r, next, mode, incr, &warned)
				return
			}

			serveAuthenticated(w, r, next, consumers, token, incr)
		})
	}
}

// serveAuthenticated handles the request after a bearer token was presented:
// verify it, enforce the consumer's tool allowlist, count the call.
func serveAuthenticated(w http.ResponseWriter, r *http.Request, next http.Handler,
	consumers map[string]*restConsumer, token string, incr func(string)) {

	name, consumer := matchConsumer(consumers, token)
	if consumer == nil {
		incr(metricRestAuthRejected)
		slog.Warn("rest auth: rejected token",
			slog.String("remote_ip", remoteIP(r)),
			slog.String("path", r.URL.Path))
		unauthorized(w, `{"error":"invalid bearer token"}`)
		return
	}

	// Tool-scope enforcement: POST /api/tools/{name} against the consumer's
	// allowlist. GET /api/tools (list) is left open — filtering the listing
	// needs bridge-level support; the list alone leaks nothing callable
	// without passing this check anyway.
	toolName := ""
	if rest := strings.TrimPrefix(r.URL.Path, "/api/tools/"); rest != r.URL.Path && rest != "" && !strings.Contains(rest, "/") {
		toolName = rest
	}
	if toolName != "" && consumer.toolSet != nil && !consumer.toolSet[toolName] {
		incr(metricRestAuthForbidden)
		slog.Warn("rest auth: tool out of scope for consumer",
			slog.String("consumer", name),
			slog.String("tool", toolName),
			slog.String("remote_ip", remoteIP(r)))
		http.Error(w, `{"error":"tool not allowed for this consumer"}`, http.StatusForbidden)
		return
	}

	label := "list"
	if toolName != "" {
		label = toolName
	}
	incr(kitmetrics.Label(metricRestToolCalls, "consumer", name, "tool", toolLabel(label)))

	// GET /api/tools: a scoped consumer sees only its own tools, as on /mcp.
	if toolName == "" && r.Method == http.MethodGet && r.URL.Path == "/api/tools" && consumer.toolSet != nil {
		serveFilteredToolList(w, r, next, consumer)
		return
	}

	next.ServeHTTP(w, r)
}

// toolListBuffer captures the bridge's tool-list response so it can be filtered.
type toolListBuffer struct {
	h      http.Header
	status int
	buf    bytes.Buffer
}

func (b *toolListBuffer) Header() http.Header         { return b.h }
func (b *toolListBuffer) WriteHeader(code int)        { b.status = code }
func (b *toolListBuffer) Write(p []byte) (int, error) { return b.buf.Write(p) }

// serveFilteredToolList runs the bridge handler, then keeps only the entries
// whose "name" is in the consumer's allowlist. A body that is not the expected
// JSON array fails closed (502), never an unfiltered list.
func serveFilteredToolList(w http.ResponseWriter, r *http.Request, next http.Handler, c *restConsumer) {
	rec := &toolListBuffer{h: http.Header{}, status: http.StatusOK}
	next.ServeHTTP(rec, r)
	if rec.status != http.StatusOK {
		for k, v := range rec.h {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.status)
		_, _ = w.Write(rec.buf.Bytes())
		return
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(rec.buf.Bytes(), &tools); err != nil {
		http.Error(w, `{"error":"tool list unavailable"}`, http.StatusBadGateway)
		return
	}
	kept := make([]json.RawMessage, 0, len(tools))
	for _, t := range tools {
		var n struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(t, &n) == nil && c.toolSet[n.Name] {
			kept = append(kept, t)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(kept)
}

// bearerToken extracts the token from an "Authorization: Bearer <t>" header.
func bearerToken(h string) string {
	const p = "Bearer "
	if len(h) > len(p) && strings.EqualFold(h[:len(p)], p) {
		return h[len(p):]
	}
	return ""
}

// matchConsumer returns the name + config of the consumer whose token
// matches, using constant-time comparison per candidate (the map is tiny —
// a handful of fleet consumers).
func matchConsumer(consumers map[string]*restConsumer, token string) (string, *restConsumer) {
	for name, c := range consumers {
		if subtle.ConstantTimeCompare([]byte(token), []byte(c.Token)) == 1 {
			return name, c
		}
	}
	return "", nil
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
