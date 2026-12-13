// Go Search — self-hosted Perplexity alternative.
//
// Direct web scrapers + API integrations + URL content extraction + LLM summarization.
// Runs as HTTP MCP server or stdio transport.
//
// Tools: research, raw_web_search, web_url_read, wp_dev_search, hn_search, hf_model_search, hf_dataset_search, youtube, outlier_posts, flight_search, twitter, twitter_search, threads
package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	"github.com/anatolykoptev/go-kit/metrics/mcpmw"
	"github.com/anatolykoptev/go-mcpserver"
	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
)

var version = "dev"

const promReadHeaderTimeout = 10 * time.Second

// toolTimeouts overrides the default 90s MCP tool timeout for tools whose
// p95 latency legitimately exceeds it.  Extracted to package level so it can
// be verified by a unit test without spinning up the full server.
var toolTimeouts = map[string]time.Duration{
	// research does web fetch + YouTube transcripts + LLM summary;
	// deep RU queries with multiple YouTube chunks exceed the 90s default.
	"research": 150 * time.Second,
	// wp_dev_search combines WP REST API + web fallback + LLM.
	"wp_dev_search": 120 * time.Second,
	// youtube's harvest action walks a whole channel/playlist: enumerate +
	// bounded per-video transcript fetch (limit<=200).
	// Plan QA scenario p95 < 600s for limit 200. The tool is keyed by name
	// ("youtube", covering all 4 actions after consolidation), so
	// search/transcript/metadata get an inner 90s fail-fast timeout in
	// tool_youtube.go to avoid regressing from the pre-consolidation 90s
	// default up to this 600s ceiling.
	"youtube": 600 * time.Second,
	// threads chains sequential renderer chrome/interact calls through a
	// residential-proxy browser context: cold LSD ensure + fetch + possible
	// redirect-retry can reach ~3×60s; 90s default would abort mid-flight.
	// 180s matches MaxToolTimeout's per-request override ceiling.
	"threads": 180 * time.Second,
	// twitter fans a call across the social account pool with up to 6
	// account retries on auth failures; a cold pool + retries can exceed
	// the 90s default mid-flight.
	twitterToolName: 180 * time.Second,
	// The legacy alias delegates to the same pooled call — same exposure.
	"twitter_search": 180 * time.Second,
}

func main() {
	if err := checkBind(requireLoopback, map[string]string{"MCP_HOST": mcpHost, "PROM_HOST": promHost}); err != nil {
		slog.Error("refusing to start", slog.Any("error", err))
		os.Exit(1)
	}

	// Signal context needed for engine init (cache cleanup goroutine).
	sigCtx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	cfg := initEngine(sigCtx)
	defer engine.Close()
	initRoutingEmbedder()
	defer closeRoutingEmbedder()
	// Runs before engine.Close (LIFO): deliver queued account service usage reports.
	defer flushSocialReports(socialFlushTimeout)

	// Before any Twitter call: go-twitter's *WithSocial metrics ride the same
	// default Prometheus registry the PROM_PORT /metrics handler serves.
	initOTelMetrics(prometheus.DefaultRegisterer)

	initRegionalVerticals()

	slog.Info("starting oxerrand",
		slog.String("searxng", cfg.SearxngURL),
		slog.String("llm_model", cfg.LLMModel),
	)

	// Warm up embed model (ONNX lazy-loads on first call).
	go func() {
		if engine.EmbedderAvailable() {
			ctx, cancel := context.WithTimeout(sigCtx, 30*time.Second)
			defer cancel()
			start := time.Now()
			_, err := engine.EmbedBatch(ctx, []string{"warmup"})
			if err != nil {
				slog.Warn("embed warmup failed", slog.Any("error", err))
			} else {
				slog.Info("embed warmup done", slog.Duration("elapsed", time.Since(start)))
			}
		}
	}()

	// Prometheus metrics server on MCP_PORT+1000 (convention: 8890+1000=9890).
	go func() {
		promPort := os.Getenv("PROM_PORT")
		if promPort == "" {
			promPort = "9890"
		}
		mux := http.NewServeMux()
		mux.Handle("/metrics", kitmetrics.MetricsHandler())
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok"))
		})
		promAddr := net.JoinHostPort(promHost, promPort)
		slog.Info("prometheus metrics listening", "addr", promAddr)
		if err := (&http.Server{Addr: promAddr, Handler: mux, ReadHeaderTimeout: promReadHeaderTimeout}).ListenAndServe(); err != nil {
			slog.Error("prometheus server failed", "err", err)
		}
	}()

	if err := mcpserver.Serve(&mcp.Implementation{
		Name:    "go-search",
		Version: version,
	}, buildServerConfig(), func(s *mcp.Server) {
		registerTools(s)
		names, err := collectToolNames(context.Background(), s)
		if err != nil {
			slog.Error("tool name registry unavailable — per-tool metrics label every tool unknown", slog.Any("error", err))
		}
		setRegisteredTools(names)
		slog.Info("tools registered", slog.Int("count", len(names)))
	}); err != nil {
		slog.Error("server failed", slog.Any("error", err))
	}
}

// buildServerConfig assembles the mcpserver.Config main serves. It is a
// function (not an inline literal) so a test can build the exact production
// config and prove the auth middlewares are wired into it.
func buildServerConfig() mcpserver.Config {
	hooks := mcpserver.MCPHooks{
		OnToolResult: func(_ context.Context, name string, dur time.Duration, isErr bool) {
			slog.Info("tool_result", slog.String("tool", name), slog.Duration("duration", dur), slog.Bool("error", isErr))
		},
	}

	return mcpserver.Config{
		Name:                       "go-search",
		Version:                    version,
		Host:                       mcpHost,
		Port:                       mcpPort,
		SchemaCache:                mcp.NewSchemaCache(),
		DisableLocalhostProtection: true,
		Metrics:                    engine.FormatMetrics,
		// Consumer identity (mcp_auth.go) is carried from the HTTP request to the
		// tool call through the request context, which holds only because the
		// server is stateless (Stateless nil = true): every request is verified
		// on its own. Stateful mode would pin the identity of the request that
		// opened the session; do not flip it without reworking mcp_auth.go.
		// Stateless on purpose: GET /mcp answers 405 + Allow: POST, which rmcp
		// reads as "no standalone stream". The 2026-10-08 stateful flip assumed
		// that would stop the rmcp SSE error loop; it did not (rate unchanged)
		// and cost session expiry plus MCP 2026-07-28.
		// SSE (text/event-stream) mode. Long tool calls (research, youtube,
		// etc.) emit no bytes until they finish; in stateless mode the server
		// can't send ping requests, so a client/proxy idle-timeout would
		// abandon the call while the server keeps working. Instead,
		// ToolKeepaliveInterval emits a progress notification on the request
		// stream every 10s to keep it warm. (The old KeepAlive:30s ping was
		// inert in stateless mode — rejected, then closed the session at 30s and
		// truncated the response; removed.) Caddy forces HTTP/1.1 to the
		// upstream, fixing the h2 stream-reset that originally motivated JSON.
		JSONResponse:          false,
		ToolKeepaliveInterval: 10 * time.Second,
		ToolTimeouts:          toolTimeouts,
		MCPLogger:             slog.Default(),
		MCPReceivingMiddleware: []mcp.Middleware{
			mcpConsumerScope(engine.Reg()),
			hooks.Middleware(),
			mcpmw.Middleware(engine.Reg(), "tool"),
		},
		RESTBridge: true,
		Middleware: authMiddlewares(),
	}
}

// collectToolNames lists the tools the server serves, through an in-memory
// client (the same path the REST bridge uses), so the registry is derived from
// the registrations and not kept as a second list.
func collectToolNames(ctx context.Context, server *mcp.Server) (map[string]bool, error) {
	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "tool-registry", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cs.Close() }()
	names := map[string]bool{}
	for t, err := range cs.Tools(ctx, nil) {
		if err != nil {
			return names, err
		}
		names[t.Name] = true
	}
	return names, nil
}
