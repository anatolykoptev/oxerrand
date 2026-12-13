package engine

// ox_guard_proxy.go — local in-process HTTP proxy that wraps go-engine's
// /fetch-smart fallback with the same per-domain breaker + pacer (oxExecute)
// guarding /fetch and /read.
//
// WHY THIS EXISTS (finding F1): init.go wires fetch.WithOxBrowser(c.OxBrowserURL),
// giving go-engine its own ox-browser client. fetch/oxbrowser.go then POSTs to
// /fetch-smart from tryFallbacks — with no breaker, no pacer, no 429
// classification. Every web_url_read whose primary fetch fails hits /fetch-smart
// unguarded, making the "single guard" claim in ox_circuit.go false.
//
// The resolution (decided, not re-opened): keep the go-engine fallback path and
// guard it. go-engine source is owned elsewhere right now and exposes no guard
// hook on WithOxBrowser, so the guard is a local reverse proxy: go-engine POSTs
// to this proxy instead of the real ox-browser; the proxy forwards through
// oxExecute so the /fetch-smart fallback gets breaker fast-fail, pacing, and
// 429/403 classification. The proxy is endpoint-agnostic — it forwards any path
// verbatim — so the upcoming /fetch-smart → new-endpoint migration in go-engine
// needs no change here.
//
// go-engine SHOULD eventually expose a guard hook (e.g. WithOxBrowserGuard or an
// injectable RoundTripper) so this proxy can be removed. Reported as a go-engine
// gap in the finding report.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/anatolykoptev/go-kit/breaker"
	"github.com/anatolykoptev/go-kit/svcauth"
)

// oxGuardProxyBudget is the total deadline for the guard proxy handler —
// covers pacing (pacer.Wait) AND forwarding to the real ox-browser. go-engine's
// fetchViaOxBrowser uses a 35s client timeout (oxBrowserTimeout+5s); this is
// shorter (33s) so the proxy finishes before go-engine's client aborts, even on
// a paced domain where pacer.Wait consumes up to 15s of the budget before
// forwarding begins (F5: the previous 32s client-only timeout started AFTER
// pacing, so total handler latency was pace+32s > 35s on a paced domain — the
// go-engine client aborted first and the handler wrote a 502 to a dead
// connection). A var so tests can override the budget.
var oxGuardProxyBudget = 33 * time.Second

// oxGuardProxyTimeout is the client-level forward timeout (redundant safety net
// — the handler-level budget from http.TimeoutHandler is the real ceiling).
const oxGuardProxyTimeout = 32 * time.Second

// oxGuardProxyReadLimit caps the request body read (the JSON envelope carrying
// the target URL). 1 MiB is far above any realistic ox-browser request.
const oxGuardProxyReadLimit = 1 << 20

// oxGuardProxyRespLimit caps the response body read from the real ox-browser.
// Mirrors oxFetchBodyLimit (5 MiB) — full SERPs exceed 2 MiB.
const oxGuardProxyRespLimit = 5 << 20

// oxGuardProxyShutdownGrace bounds the graceful shutdown in close().
const oxGuardProxyShutdownGrace = 5 * time.Second

// oxGuardProxyReadHeaderTimeout bounds header reads on the local listener.
const oxGuardProxyReadHeaderTimeout = 10 * time.Second

// oxGuardProxyInst is the package-level guard proxy, started in Init() when
// OxBrowserURL is set. nil when ox-browser is not configured.
var oxGuardProxyInst *oxGuardProxy

// oxGuardProxy is a local in-process HTTP server that forwards ox-browser
// calls through oxExecute (per-domain breaker + pacer).
type oxGuardProxy struct {
	server   *http.Server
	addr     string // "127.0.0.1:<random>", wired into fetch.WithOxBrowser
	upstream string // real ox-browser base URL (no trailing slash)
}

// startOxGuardProxy starts a local HTTP server on a random loopback port that
// forwards to upstream through oxExecute. Returns nil if upstream is empty or
// the listener cannot be created (caller falls back to the raw URL).
func startOxGuardProxy(upstream string) *oxGuardProxy {
	if upstream == "" {
		return nil
	}
	// ListenConfig rather than net.Listen: the bare call has no context, so a
	// blocked bind cannot be cancelled (noctx). Background() is correct here —
	// the listener outlives any single request and is torn down by close().
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		slog.Warn("ox-guard-proxy: failed to listen — /fetch-smart fallback will bypass the guard",
			slog.Any("error", err))
		return nil
	}
	p := &oxGuardProxy{
		addr:     ln.Addr().String(),
		upstream: strings.TrimRight(upstream, "/"),
	}
	mux := http.NewServeMux()
	// F5: wrap the handler with http.TimeoutHandler so the total deadline
	// (oxGuardProxyBudget) covers pacing AND forwarding. Without this, the
	// 32s client-level timeout starts only when the forward begins (after
	// pacer.Wait), so on a paced domain the total is pace+32s > go-engine's
	// 35s client timeout — the client aborts first.
	mux.Handle("/", http.TimeoutHandler(http.HandlerFunc(p.handle), oxGuardProxyBudget, "guard-proxy: timeout"))
	p.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: oxGuardProxyReadHeaderTimeout,
	}
	go func() { _ = p.server.Serve(ln) }()
	slog.Info("ox-guard-proxy: started — /fetch-smart fallback now guarded by oxExecute",
		slog.String("addr", p.addr),
		slog.String("upstream", upstream))
	return p
}

// close stops the proxy server.
func (p *oxGuardProxy) close() {
	if p == nil || p.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), oxGuardProxyShutdownGrace)
	defer cancel()
	_ = p.server.Shutdown(ctx)
}

// forwardURL resolves the incoming request path against the fixed upstream base.
//
// r.URL.Path is attacker-influenced in the taint sense (gosec G704): it is
// concatenated onto the upstream base to form the forward target. The proxy is
// deliberately endpoint-agnostic — it must keep forwarding whatever path
// go-engine uses, so an endpoint allowlist would have to be edited on every
// go-engine change and would silently break the /fetch-smart migration this
// file exists to survive. The invariant that actually matters is narrower:
// the resolved target must stay UNDER the upstream base.
//
// path.Clean on a leading-slash path collapses every "." and ".." segment and
// can never produce a result outside "/" — Clean("/../../etc") is "/etc". So
// the join cannot walk above the base, and no scheme/host can be injected
// because only the path component is ever taken from the request.
func (p *oxGuardProxy) forwardURL(reqPath string) string {
	return p.upstream + path.Clean("/"+strings.TrimPrefix(reqPath, "/"))
}

// oxGuardProxyClient is the HTTP client used to forward to the real ox-browser.
// Shared across requests; timeout is oxGuardProxyTimeout.
var oxGuardProxyClient = &http.Client{Timeout: oxGuardProxyTimeout}

// forwardOnce performs a single forward to the real ox-browser and classifies
// the result. Split out of handle so the classification ladder does not stack
// onto the handler's own request-parsing and error-rendering branches
// (gocognit): handle stays a thin envelope around this.
//
// Returns the upstream status and body alongside the error, because the caller
// surfaces a non-200 status verbatim to go-engine rather than masking it.
func (p *oxGuardProxy) forwardOnce(
	ctx context.Context, reqPath string, raw []byte, targetURL string,
) (int, []byte, error) {
	// #nosec G704 -- forwardURL is the sanitizer gosec's taint analysis cannot
	// follow: only the PATH component is taken from the request, and it is
	// path.Clean'ed onto a fixed base, so no scheme, host or port can be
	// injected and the join cannot escape upstream. The remaining reachability
	// is also bounded by construction — the listener is bound to 127.0.0.1 on a
	// random port and its address is handed only to our own in-process
	// go-engine client, so there is no external caller to supply a path at all.
	// An endpoint allowlist was considered and rejected: it would have to be
	// edited on every go-engine change and would break the /fetch-smart → new
	// endpoint migration this file exists to survive.
	fwd, err := http.NewRequestWithContext(ctx, http.MethodPost,
		p.forwardURL(reqPath), bytes.NewReader(raw))
	if err != nil {
		return 0, nil, fmt.Errorf("guard-proxy: build forward: %w", err)
	}
	fwd.Header.Set("Content-Type", "application/json")

	// ox-browser#173: the incoming request carries no auth of its own (the
	// proxy rebuilds it), so the forward adds X-Internal-Secret itself,
	// scoped to the real upstream via svcauth. Empty INTERNAL_SERVICE_SECRET
	// skips the route — Init() warns at startup in that case.
	client, err := svcauth.WrapClient(oxGuardProxyClient, svcauth.Route{
		BaseURL: p.upstream,
		Secret:  os.Getenv(svcauth.EnvInternalSecret),
	})
	if err != nil {
		return 0, nil, fmt.Errorf("guard-proxy: svcauth: %w", err)
	}
	// #nosec G704 -- same sanitizer as above; fwd.URL is already resolved.
	resp, err := client.Do(fwd)
	if err != nil {
		return 0, nil, fmt.Errorf("guard-proxy: forward: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, oxGuardProxyRespLimit))
	if err != nil {
		return 0, nil, fmt.Errorf("guard-proxy: read upstream: %w", err)
	}
	status := resp.StatusCode

	// Classify 429/403 from the ox-browser service as rate-limit (long
	// cooldown) — ox-browser is refusing us, same as a SERP engine 429.
	if status == http.StatusTooManyRequests || status == http.StatusForbidden {
		return status, body, &oxUpstreamStatusError{Status: status, URL: targetURL}
	}
	// Any other non-200 is a transport-class failure (short cooldown).
	if status != http.StatusOK {
		return status, body, fmt.Errorf("guard-proxy: upstream status %d", status)
	}
	// /fetch-smart returns HTTP 200 for the service itself; the target page's
	// status is in the JSON body's "status" field. A target 429/403 means the
	// target engine is rate-limiting, not ox-browser — classify it as
	// rate-limit so the breaker gets the long cooldown. Without this, a target
	// 429 via /fetch-smart records success on the breaker (NEW LOW from
	// re-review).
	var bodyStatus struct {
		Status int `json:"status"`
	}
	if json.Unmarshal(body, &bodyStatus) == nil &&
		(bodyStatus.Status == http.StatusTooManyRequests || bodyStatus.Status == http.StatusForbidden) {
		return status, body, &oxUpstreamStatusError{Status: bodyStatus.Status, URL: targetURL}
	}
	return status, body, nil
}

// handle forwards the incoming POST to the real ox-browser through oxExecute.
// The target URL is extracted from the JSON request body (the "url" field) to
// key the breaker/pacer by the target domain — the same key /fetch and /read
// use. If the breaker is open, the proxy returns 503 so go-engine treats the
// fallback as failed and surfaces the primary error.
func (p *oxGuardProxy) handle(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, oxGuardProxyReadLimit))
	if err != nil {
		http.Error(w, "guard-proxy: read body: "+err.Error(), http.StatusBadRequest)
		return
	}

	var req struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		http.Error(w, "guard-proxy: parse body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.URL == "" {
		http.Error(w, "guard-proxy: empty target url", http.StatusBadRequest)
		return
	}

	// Closure variables: set inside the oxExecute callback, read after.
	var respStatus int
	var respBody []byte

	_, execErr := oxExecute(r.Context(), req.URL, func() (string, error) {
		status, body, err := p.forwardOnce(r.Context(), r.URL.Path, raw, req.URL)
		// Captured even on error: the handler below surfaces a non-200 upstream
		// status verbatim, and the 429/403 classification returns both.
		respStatus, respBody = status, body
		return "", err
	})

	if execErr != nil {
		if errors.Is(execErr, breaker.ErrOpen) {
			// F2: emit a distinguishable signal — previously a bare 503 with
			// no slog, no counter. The counter is incremented in oxExecute.
			var oe *oxErrOpen
			domain, class := "", ""
			if errors.As(execErr, &oe) {
				domain = oe.Domain
				class = oe.Class
			}
			slog.Warn("guard-proxy: circuit open",
				slog.String("url", req.URL),
				slog.String("domain", domain),
				slog.String("class", class))
			http.Error(w, "guard-proxy: circuit open", http.StatusServiceUnavailable)
			return
		}
		// If the callback already captured a non-200 status, surface it so
		// go-engine's fetchViaOxBrowser sees the real upstream status.
		if respStatus != 0 && respStatus != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(respStatus)
			_, _ = w.Write(respBody)
			return
		}
		http.Error(w, "guard-proxy: "+execErr.Error(), http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(respStatus)
	_, _ = w.Write(respBody)
}
