package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// ox-browser /fetch + /read calls are guarded by the per-domain oxCircuit
// (breaker pair + pacer) defined in ox_circuit.go. See that file for the
// keying rationale and the 429-vs-transport cooldown distinction.

// wowaRenderBodyLimit caps the response body read for a rendered SERP page.
// Full SERPs regularly exceed 2 MiB; 5 MiB leaves headroom.
const wowaRenderBodyLimit = 5 << 20

// wowaProbeTimeout is the deadline for the one-shot startup reachability probe.
const wowaProbeTimeout = 3 * time.Second

// renderHTTPTimeout returns the HTTP client deadline for a browser render call.
// The deadline is always timeoutSecs+4s so that renderer finishes its own internal
// deadline and flushes a structured 200+error response before the outer client
// times out — preserving the invariant: HTTP client deadline > render timeout_secs.
// This means a hung render (e.g., DDG anti-bot ~20s navigation stall) aborts at
// ~timeoutSecs on the renderer side and the client gets a parseable JSON error
// rather than a connection-level abort.
func renderHTTPTimeout(timeoutSecs int) time.Duration {
	return time.Duration(timeoutSecs)*time.Second + 4*time.Second
}

// wowaRenderRequest is the POST body for renderer /api/v1/render.
type wowaRenderRequest struct {
	URL         string `json:"url"`
	TimeoutSecs int    `json:"timeout_secs,omitempty"`
	Wait        string `json:"wait,omitempty"` // "load" (default), "domcontentloaded", "networkidle"
}

// wowaRenderResponse is the response from renderer /api/v1/render.
// renderer ALWAYS returns HTTP 200; render failures surface as Error != ""
// with an empty HTML field.
type wowaRenderResponse struct {
	URL       string `json:"url"`
	HTML      string `json:"html"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	ElapsedMS int    `json:"elapsed_ms"`
	Error     string `json:"error"`
}

// BrowserAvailable reports whether the ox-browser captcha-escalation path is
// ARMED: both OX_BROWSER_ESCALATE=true and OX_BROWSER_URL non-empty.
// A non-empty URL alone does not arm escalation — the feature gate must also be on.
func BrowserAvailable() bool {
	return cfg.OxBrowserEscalate && cfg.OxBrowserURL != ""
}

// FetchWithWowaRenderTimeoutWait is like FetchWithWowaRenderTimeout but also
// allows specifying a wait strategy ("load", "domcontentloaded", "networkidle").
// Configured render sites use "networkidle" to wait for client-side search
// widgets to finish rendering results.
func FetchWithWowaRenderTimeoutWait(ctx context.Context, url string, timeoutSecs int, wait string) (string, error) {
	return fetchWithWowaRenderTimeout(ctx, url, timeoutSecs, wait)
}

// fetchWithWowaRender fetches a page via renderer stealth-Chrome /api/v1/render
// and returns the full rendered HTML. This is the captcha-escalation transport:
// renderer's Chromium defeats DDG anomaly checks and egresses from the renderer
// container network path, which is not subject to our datacenter IP blackhole.
//
// Treats empty HTML or a non-empty Error field as a failure so runOxEscalation
// can fall through to the next strategy cleanly.
func fetchWithWowaRender(ctx context.Context, url string) (string, error) {
	timeoutSecs := cfg.GoWowaRenderTimeoutSecs
	if timeoutSecs <= 0 {
		timeoutSecs = 8 // defensive default; caller should set via GO_WOWA_RENDER_TIMEOUT_SECS
	}
	return fetchWithWowaRenderTimeout(ctx, url, timeoutSecs, "domcontentloaded")
}

// fetchWithWowaRenderTimeout is the core implementation that accepts a custom
// render timeout and wait strategy. All public wrappers delegate here.
func fetchWithWowaRenderTimeout(ctx context.Context, url string, timeoutSecs int, wait string) (string, error) {
	body, err := json.Marshal(wowaRenderRequest{URL: url, TimeoutSecs: timeoutSecs, Wait: wait})
	if err != nil {
		return "", fmt.Errorf("wowa render: marshal: %w", err)
	}

	client := &http.Client{Timeout: renderHTTPTimeout(timeoutSecs)}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		cfg.GoWowaRenderURL, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("wowa render: request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	setWowaAuth(req)

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("wowa render: do: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	raw, err := io.ReadAll(io.LimitReader(resp.Body, wowaRenderBodyLimit))
	if err != nil {
		return "", fmt.Errorf("wowa render: read: %w", err)
	}

	// Detect truncation: exactly wowaRenderBodyLimit bytes read means the body
	// was cut. json.Unmarshal would return a cryptic "unexpected end of JSON";
	// this returns a distinct error and bumps a metric so ops can see the ceiling.
	if len(raw) == wowaRenderBodyLimit {
		reg.Incr(MetricWowaRenderTruncated)
		slog.Warn("wowa render: response body hit size limit — possible truncation",
			slog.Int("limit_bytes", wowaRenderBodyLimit),
			slog.String("request_url", url))
		return "", fmt.Errorf("wowa render: response body truncated at %d bytes", wowaRenderBodyLimit)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("wowa render: status %d", resp.StatusCode)
	}

	var result wowaRenderResponse
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("wowa render: decode: %w", err)
	}

	// renderer returns HTTP 200 even on render failure; check the payload.
	if result.Error != "" {
		return "", fmt.Errorf("wowa render: remote error: %s", result.Error)
	}
	if result.HTML == "" {
		return "", fmt.Errorf("wowa render: empty html (url=%s)", url)
	}

	return result.HTML, nil
}

// oxFetchResponse is the response from ox-browser /fetch.
type oxFetchResponse struct {
	Body   string `json:"body"`
	Status int    `json:"status"`
	Error  string `json:"error,omitempty"`
}

// fetchViaWowaFallback tries the renderer /render fallback when the ox-fetch
// circuit is open or the primary fetch failed. origErr is the error that caused
// the fallback — it is preserved in the returned error chain so the caller sees
// the real original cause, not just "circuit open" (finding F5: the pre-existing
// code wrapped both; this branch had dropped the original).
func fetchViaWowaFallback(ctx context.Context, url string, origErr error) (string, error) {
	if cfg.GoWowaRenderURL == "" {
		return "", origErr
	}
	wowaTimeout := time.Duration(cfg.GoWowaRenderTimeoutSecs) * time.Second
	if wowaTimeout <= 0 {
		wowaTimeout = 8 * time.Second
	}
	// The fallback runs INSIDE the caller's deadline (the leg budget set by
	// fetchWithOxBrowser): it gets what the primary left over, never a detached
	// fresh timeout. A detached 8 s fallback after the 8 s ox render deadline is
	// what let a dead DDG leg run ~16 s past its per-source deadline.
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < oxFallbackMinWindow {
		return "", fmt.Errorf("ox fetch failed (%w); wowa render fallback skipped: leg budget spent", origErr)
	}
	fallbackCtx, cancel := context.WithTimeout(ctx, wowaTimeout)
	defer cancel()
	html, renderErr := FetchWithWowaRenderTimeoutWait(fallbackCtx, url, cfg.GoWowaRenderTimeoutSecs, "networkidle")
	if renderErr == nil {
		return html, nil
	}
	// Both verbs are %w: origErr must stay in the CHAIN, not just the text, so
	// errors.Is/As can still see the breaker's ErrOpen through the fallback
	// failure (F5). The rendered message is unchanged.
	return "", fmt.Errorf("ox fetch failed (%w); wowa render fallback failed: %w", origErr, renderErr)
}

// oxFallbackMinWindow is the least time left on the leg deadline for which a
// browser render is still worth starting.
const oxFallbackMinWindow = 250 * time.Millisecond

// oxFallbackFloor is the part of a leg budget reserved for the renderer
// fallback: the primary ox /fetch may use budget-floor, so a hung primary cannot
// starve the fallback to zero. At most 2 s (about what a Chrome render needs),
// at most half the budget.
func oxFallbackFloor(budget time.Duration) time.Duration {
	floor := 2 * time.Second
	if half := budget / 2; half < floor {
		floor = half
	}
	return floor
}

// fetchWithOxBrowser fetches a page via ox-browser stealth HTTP client (/fetch).
// Unlike renderer /render (Chrome), ox-browser /fetch uses a patched TLS client
// with anti-CF bypass that defeats Cloudflare/Bing captcha without spawning a
// full Chrome instance — faster and more reliable for SERP scraping.
//
// The call goes through oxExecute (per-domain breaker pair + pacer). When the
// breaker is open (*oxErrOpen wrapping breaker.ErrOpen), or the fetch fails, and GO_WOWA_RENDER_URL
// is configured, it retries via renderer /render (Chrome). This covers engines
// that block the patched TLS fingerprint (e.g. Brave) but yield to a real Chrome
// instance. The fallback is transparent to callers — same (string, error) contract.
//
// Treats non-200 status, empty body, or non-empty Error field as a failure.
func fetchWithOxBrowser(ctx context.Context, url string) (string, error) {
	// One budget for the whole leg, fallback included: the per-source deadline.
	// The primary gets the EFFECTIVE budget minus the fallback floor: a parent
	// deadline shorter than the per-source one (runOxEngine applies
	// OX_FETCH_TIMEOUT_SECS) cannot be extended by a child timeout, so reserving
	// the fallback's share out of the nominal budget would reserve nothing.
	budget := directLegBudget()
	if dl, ok := ctx.Deadline(); ok {
		if left := time.Until(dl); left < budget {
			budget = left
		}
	}
	if budget <= 0 {
		return "", fmt.Errorf("ox fetch: leg budget spent: %w", context.DeadlineExceeded)
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	primaryCtx, cancelPrimary := context.WithTimeout(ctx, budget-oxFallbackFloor(budget))
	defer cancelPrimary()
	html, err := oxExecute(primaryCtx, url, func() (string, error) {
		return fetchViaOxBrowserFetch(primaryCtx, url)
	})
	if err == nil {
		return html, nil
	}

	// Breaker open — apply the class-aware fallback rule (F3).
	var oe *oxErrOpen
	if errors.As(err, &oe) {
		if oe.Class == oxBreakerClassRL {
			// Rate-limit breaker open → NO wowa fallback. renderer's Chrome
			// egresses from the same IP, and the engine rate-limits by IP.
			// Re-firing at Brave through Chrome is the same offence from the
			// same address; the breaker exists precisely to stop it.
			slog.Warn("ox-fetch: rate-limit breaker open — no fallback (same-IP rule)",
				slog.String("url", url),
				slog.String("domain", oe.Domain),
				slog.String("class", oe.Class))
			return "", err
		}
		// Transport breaker open → fallback is legitimate (ox-browser's HTTP
		// stack is failing where Chrome may not), but it must still pace.
		// Same domain, same spacing obligation.
		if cfg.GoWowaRenderURL != "" {
			slog.Info("ox-fetch: transport breaker open — falling back to browser render (paced)",
				slog.String("url", url),
				slog.String("domain", oe.Domain))
			if perr := oxCirc.pacer.Wait(ctx, oxDomain(url)); perr != nil {
				return "", perr
			}
			return fetchViaWowaFallback(ctx, url, err)
		}
		return "", err
	}

	// Non-breaker error — try renderer /render (Chrome) as fallback.
	// This covers Brave (blocks patched TLS) and any future engine that requires
	// a real browser fingerprint.
	//
	// The fallback shares the leg budget (see fetchViaWowaFallback).
	if cfg.GoWowaRenderURL != "" {
		slog.Info("ox fetch: falling back to browser render",
			slog.String("url", url),
			slog.Any("ox_error", err))
		return fetchViaWowaFallback(ctx, url, err)
	}

	return "", err
}

// fetchViaOxBrowserFetch is the primary ox-browser /fetch transport (patched TLS).
// Extracted from fetchWithOxBrowser so the fallback wrapper can call it directly.
// Transport, body limit and truncation policy are shared via oxPost (#234);
// the per-call deadline is applied as a ctx wrap so it bounds the shared
// client's transport exactly like the old per-call client did.
func fetchViaOxBrowserFetch(ctx context.Context, url string) (string, error) {
	if cfg.OxBrowserURL == "" {
		return "", fmt.Errorf("ox fetch: OX_BROWSER_URL not configured")
	}

	// Server-side timeout field comes from the CALLER's deadline (before our
	// transport wrap) — a caller ctx without a deadline must not generate a
	// server-side "timeout" that wasn't there before.
	reqBody := map[string]any{"url": url}
	if t := oxTimeoutParam(ctx); t > 0 {
		reqBody["timeout"] = t
	}

	oxTimeout := cfg.OxFetchTimeoutSecs
	if oxTimeout <= 0 {
		oxTimeout = 8 // defensive default; ox-browser /fetch is faster than Chrome render
	}
	callCtx, cancel := context.WithTimeout(ctx, renderHTTPTimeout(oxTimeout))
	defer cancel()

	var result oxFetchResponse
	if err := oxPost(callCtx, "/fetch", url, reqBody, &result); err != nil {
		return "", err
	}

	if result.Error != "" {
		return "", fmt.Errorf("ox fetch: remote error: %s", result.Error)
	}
	if result.Body == "" {
		return "", fmt.Errorf("ox fetch: empty body (url=%s)", url)
	}
	if result.Status != http.StatusOK {
		return "", &oxUpstreamStatusError{Status: result.Status, URL: url}
	}

	return result.Body, nil
}

func initBrowser() {
	if cfg.GoWowaRenderURL != "" {
		slog.Info("browser: escalation via browser render", "url", cfg.GoWowaRenderURL)
	} else {
		slog.Info("browser: disabled (no GO_WOWA_RENDER_URL)")
	}

	// One-shot reachability probe — only when escalation is armed.
	// With OxBrowserEscalate=false (dormant default), no probe runs and
	// behaviour is identical to pre-PR. With OxBrowserEscalate=true, a
	// misconfigured or unreachable endpoint surfaces immediately in the log
	// rather than failing silently on the first live escalation attempt.
	// Does NOT hard-fail startup: escalation is best-effort.
	// An empty render URL (the default) has nothing to probe; the "disabled"
	// line above already says so.
	if cfg.OxBrowserEscalate && cfg.GoWowaRenderURL != "" {
		if err := probeWowaRender(cfg.GoWowaRenderURL); err != nil {
			slog.Warn("render probe: renderer endpoint unreachable at startup — escalation will fail at runtime",
				slog.String("url", cfg.GoWowaRenderURL),
				slog.Any("error", err),
				slog.String("hint", "override GO_WOWA_RENDER_URL to the correct mesh address"))
		} else {
			slog.Info("render probe: renderer endpoint reachable", slog.String("url", cfg.GoWowaRenderURL))
		}
	}
}

// wowaSecretHeader carries INTERNAL_SERVICE_SECRET to renderer.
const wowaSecretHeader = "X-Internal-Secret" //nolint:gosec // G101: header name, not a credential

// setWowaAuth adds the renderer internal secret when configured. renderer
// rejects requests without a credential on every route except /health.
func setWowaAuth(req *http.Request) {
	if cfg.GoWowaInternalSecret != "" {
		req.Header.Set(wowaSecretHeader, cfg.GoWowaInternalSecret)
	}
}

// probeWowaRender sends a HEAD request to the render URL with a short timeout
// to confirm the endpoint is reachable. Any HTTP response (including 4xx/405)
// counts as reachable; only a connection failure or timeout is an error.
func probeWowaRender(renderURL string) error {
	ctx, cancel := context.WithTimeout(context.Background(), wowaProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, renderURL, nil)
	if err != nil {
		return fmt.Errorf("build probe request: %w", err)
	}
	setWowaAuth(req)
	client := &http.Client{Timeout: wowaProbeTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	_ = resp.Body.Close()
	return nil // any HTTP response = endpoint reachable
}

func closeBrowser() {
	// No-op: renderer is a remote service, nothing to close.
}
