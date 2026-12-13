package main

// mcp_auth.go — per-consumer bearer auth + tool scope for the /mcp endpoint
// (#423). Owner decision 2026-12-02: go-search enforces its own consumer keys,
// not only a gateway in front of it.
//
// One source of truth: the consumers are the REST_CONSUMERS data rest_auth.go
// already parses (name, token, optional `tools` allowlist) — a consumer has one
// token and one scope on both /mcp and /api/tools.
//
// Why not go-mcpserver's BearerAuth / keyfile.Store: Config.BearerAuth wraps the
// REST bridge too (it would 401 every REST_CONSUMERS caller with a token the
// keyfile verifier has never heard of), it is a hard 401 with no soft rollout,
// and keyfile.Install refuses a Config with RESTBridge on, which go-search
// needs. The same constraint produced rest_auth.go (#238).
//
// MCP_AUTH_MODE:
//   - off (default)  middleware not installed; today's behaviour
//   - soft           missing or invalid token: warn once per caller IP + count,
//     admit. A valid token is attributed and its tool scope enforced.
//   - enforce        missing or invalid token: 401 on /mcp and /mcp/
//     ("required" is accepted as an alias, matching REST_AUTH_MODE)
//
// /health, /metrics and /api/* are never gated here.
//
// The identity travels from the HTTP middleware to the MCP receiving
// middleware through the request context; the scope check (mcpConsumerScope)
// reads the consumer's own allowlist, so the tool list is filtered and an
// out-of-scope tools/call is denied exactly as REST denies it with a 403.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	"github.com/anatolykoptev/go-mcpserver"
	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpAuthOff     = "off"
	mcpAuthSoft    = "soft"
	mcpAuthEnforce = "enforce"
)

// Metric names (bare; the registry namespace adds the prefix).
const (
	// mcp_tool_calls_total{consumer,tool} — an attributed tools/call.
	metricMCPToolCalls = "mcp_tool_calls_total"
	// mcp_unauthenticated_calls_total — /mcp request with no token admitted by soft mode.
	metricMCPUnauthenticated = "mcp_unauthenticated_calls_total"
	// mcp_invalid_token_calls_total — /mcp request with a wrong token admitted by soft mode.
	metricMCPInvalidAdmitted = "mcp_invalid_token_calls_total"
	// mcp_auth_rejected_total — 401 in enforce mode.
	metricMCPAuthRejected = "mcp_auth_rejected_total"
	// mcp_auth_forbidden_total — valid token, tool outside the consumer's allowlist.
	metricMCPAuthForbidden = "mcp_auth_forbidden_total"
)

// parseMCPAuthMode normalises MCP_AUTH_MODE. An unknown value fails CLOSED
// (enforce): a typo must not silently leave the endpoint open.
func parseMCPAuthMode(raw string) string {
	switch m := strings.ToLower(strings.TrimSpace(raw)); m {
	case "", mcpAuthOff:
		return mcpAuthOff
	case mcpAuthSoft:
		return mcpAuthSoft
	case mcpAuthEnforce, restAuthRequired:
		return mcpAuthEnforce
	default:
		slog.Error("mcp auth: unknown MCP_AUTH_MODE — failing closed to enforce", slog.String("mode", m))
		return mcpAuthEnforce
	}
}

// authMiddlewares returns the mcpserver.Config.Middleware slice: REST bridge
// auth (#238) and /mcp auth (#423), both fed by one parse of REST_CONSUMERS.
func authMiddlewares() []mcpserver.Middleware {
	consumers := parseRestConsumers(restConsumersJSON)
	mode := parseMCPAuthMode(mcpAuthMode)
	restMode, mcpMode := effectiveAuthModes(restAuthMode, mode)
	slog.Info("auth: effective modes",
		slog.String("rest", restMode), slog.String("mcp", mcpMode), slog.Int("consumers", len(consumers)))
	mws := restMiddlewares(consumers, restMode, mode == mcpAuthEnforce)
	if mw := mcpAuthMiddleware(engine.Reg(), consumers, mode); mw != nil {
		slog.Info("mcp auth: enabled", slog.String("mode", mode), slog.Int("consumers", len(consumers)))
		if mode == mcpAuthEnforce && len(consumers) == 0 {
			slog.Error("mcp auth: enforce mode with no REST_CONSUMERS — every /mcp request will be rejected")
		}
		mws = append(mws, mw)
	}
	return mws
}

// effectiveAuthModes returns the REST and MCP modes actually applied. The
// strictest wins: with /mcp in enforce the REST bridge is required too, because
// POST /api/tools/{name} runs the same tools and would otherwise be a tokenless
// way around the gate (REST_AUTH_MODE defaults to soft).
func effectiveAuthModes(rest, mcp string) (string, string) {
	if mcp == mcpAuthEnforce && rest != restAuthRequired {
		slog.Warn("auth: MCP_AUTH_MODE=enforce raises REST_AUTH_MODE to required",
			slog.String("rest_configured", rest))
		rest = restAuthRequired
	}
	return rest, mcp
}

// mcpIdentity is the verified caller of one /mcp request.
type mcpIdentity struct {
	name     string
	consumer *restConsumer
}

type mcpIdentityKey struct{}

func mcpIdentityFrom(ctx context.Context) *mcpIdentity {
	id, _ := ctx.Value(mcpIdentityKey{}).(*mcpIdentity)
	return id
}

func isMCPPath(p string) bool {
	return p == "/mcp" || strings.HasPrefix(p, "/mcp/")
}

// mcpGate holds the state of the /mcp HTTP gate.
type mcpGate struct {
	mode      string
	consumers map[string]*restConsumer
	reg       *kitmetrics.Registry
	warned    sync.Map // kind|ip -> struct{}: one warning per caller IP and kind
}

func (g *mcpGate) incr(name string) {
	if g.reg != nil {
		g.reg.Incr(name)
	}
}

func (g *mcpGate) warnOnce(r *http.Request, kind, msg string) {
	ip := remoteIP(r)
	if _, seen := g.warned.LoadOrStore(kind+"|"+ip, true); !seen {
		slog.Warn(msg, slog.String("remote_ip", ip), slog.String("path", r.URL.Path))
	}
}

// reject answers a missing or invalid token in enforce mode.
func (g *mcpGate) reject(w http.ResponseWriter, r *http.Request, token string) {
	g.incr(metricMCPAuthRejected)
	if token == "" {
		unauthorized(w, `{"error":"missing bearer token"}`)
		return
	}
	g.warnOnce(r, "invalid-rejected", "mcp auth: rejected token")
	unauthorized(w, `{"error":"invalid bearer token"}`)
}

// admitUnverified lets a missing or invalid token through in soft mode, but
// makes the unmigrated caller visible.
func (g *mcpGate) admitUnverified(r *http.Request, token string) {
	if token == "" {
		g.incr(metricMCPUnauthenticated)
		g.warnOnce(r, "missing", "mcp auth: unauthenticated /mcp call admitted (soft mode)")
		return
	}
	g.incr(metricMCPInvalidAdmitted)
	g.warnOnce(r, "invalid", "mcp auth: invalid token admitted (soft mode)")
}

func (g *mcpGate) serve(w http.ResponseWriter, r *http.Request, next http.Handler) {
	if !isMCPPath(r.URL.Path) {
		next.ServeHTTP(w, r)
		return
	}
	token := bearerToken(r.Header.Get("Authorization"))
	if token != "" {
		if name, c := matchConsumer(g.consumers, token); c != nil {
			ctx := context.WithValue(r.Context(), mcpIdentityKey{}, &mcpIdentity{name: name, consumer: c})
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
	}
	if g.mode == mcpAuthEnforce {
		g.reject(w, r, token)
		return
	}
	g.admitUnverified(r, token)
	next.ServeHTTP(w, r)
}

// mcpAuthMiddleware builds the HTTP gate for /mcp, or nil when mode is off.
func mcpAuthMiddleware(reg *kitmetrics.Registry, consumers map[string]*restConsumer, mode string) func(http.Handler) http.Handler {
	if mode == mcpAuthOff {
		return nil
	}
	g := &mcpGate{mode: mode, consumers: consumers, reg: reg}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { g.serve(w, r, next) })
	}
}

// mcpConsumerScope is the MCP receiving middleware that applies the verified
// consumer's tool allowlist: tools/list is filtered, an out-of-scope tools/call
// is denied with an error result, and every attributed tools/call is logged and
// counted per {consumer,tool}. A request without an identity (auth off, soft
// mode, or a REST-bridge call, which rest_auth.go already scoped) passes.
func mcpConsumerScope(reg *kitmetrics.Registry) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			id := mcpIdentityFrom(ctx)
			if id == nil {
				return next(ctx, method, req)
			}
			switch method {
			case "tools/list":
				return scopeToolList(ctx, method, req, next, id)
			case "tools/call":
				return scopeToolCall(ctx, method, req, next, id, reg)
			}
			return next(ctx, method, req)
		}
	}
}

func allowedTool(id *mcpIdentity, tool string) bool {
	return id.consumer.toolSet == nil || id.consumer.toolSet[tool]
}

func scopeToolList(ctx context.Context, method string, req mcp.Request, next mcp.MethodHandler, id *mcpIdentity) (mcp.Result, error) {
	res, err := next(ctx, method, req)
	if err != nil || res == nil || id.consumer.toolSet == nil {
		return res, err
	}
	lr, ok := res.(*mcp.ListToolsResult)
	if !ok {
		return nil, fmt.Errorf("mcp auth: unexpected tools/list result %T", res)
	}
	kept := make([]*mcp.Tool, 0, len(lr.Tools))
	for _, t := range lr.Tools {
		if allowedTool(id, t.Name) {
			kept = append(kept, t)
		}
	}
	lr.Tools = kept
	return lr, nil
}

func scopeToolCall(ctx context.Context, method string, req mcp.Request, next mcp.MethodHandler, id *mcpIdentity, reg *kitmetrics.Registry) (mcp.Result, error) {
	params, ok := req.GetParams().(*mcp.CallToolParamsRaw)
	if !ok {
		// Cannot read the tool name: a scoped consumer fails closed.
		if id.consumer.toolSet != nil {
			return nil, fmt.Errorf("mcp auth: unreadable tools/call params %T", req.GetParams())
		}
		return next(ctx, method, req)
	}
	if !allowedTool(id, params.Name) {
		reg.Incr(metricMCPAuthForbidden)
		slog.Warn("mcp auth: tool out of scope for consumer",
			slog.String("consumer", id.name), slog.String("tool", params.Name))
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{&mcp.TextContent{Text: "tool not permitted: " + params.Name}},
		}, nil
	}
	reg.Incr(kitmetrics.Label(metricMCPToolCalls, "consumer", id.name, "tool", toolLabel(params.Name)))
	slog.Info("mcp call", slog.String("consumer", id.name), slog.String("tool", params.Name))
	return next(ctx, method, req)
}
