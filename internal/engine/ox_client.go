package engine

// ox_client.go — the single transport for ox-browser service calls (#234).
//
// Both ox-browser endpoints (/fetch SERP scraping, /read readability
// extraction) share ONE http.Client (the package-level httpClient — also the
// test seam), ONE body limit, and ONE truncation/status policy. Before this
// file existed, /fetch allocated a fresh http.Client per call while /read
// used httpClient with a different body limit — timeouts and limits drifted.
//
// Policy:
//   - Transport bound: shared httpClient ceiling (15s) AND the per-call
//     deadline callers put on ctx. /fetch additionally wraps ctx with
//     renderHTTPTimeout(OxFetchTimeoutSecs).
//   - Server-side bound: both endpoints send the ctx-derived "timeout"
//     field so ox-browser aborts its internal work when our ctx dies.
//   - Body limit: oxBodyLimit for every endpoint — the response is a JSON
//     envelope, so a truncated body can never unmarshal; the explicit check
//     exists to emit a clear error instead of "unexpected end of JSON".
//   - Resilience: breaker + pacer live in oxExecute (ox_circuit.go);
//     fallback policy lives in fetchWithOxBrowser.
//   - Auth: X-Internal-Secret scoped to the OX_BROWSER_URL origin via
//     go-kit/svcauth (ox-browser#173). Applied per call inside oxPost so the
//     shared httpClient keeps serving non-ox callers header-free, the wrap
//     survives tests that swap the httpClient seam, and the route tracks the
//     current cfg.OxBrowserURL.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/anatolykoptev/go-kit/svcauth"
)

// oxBodyLimit caps every ox-browser JSON response. /fetch SERPs regularly
// exceed 2 MiB; /read articles can too. 5 MiB leaves headroom against
// ox-browser's own ceiling.
const oxBodyLimit = 5 << 20

// oxTimeoutParam converts the ctx deadline into the integer "timeout" field
// both ox-browser endpoints accept — it bounds ox-browser's INTERNAL work
// (retry loop + solver escalation + rate-limit wait), not just transport.
// Zero when ctx carries no deadline → field omitted, ox-browser default applies.
func oxTimeoutParam(ctx context.Context) int {
	if dl, ok := ctx.Deadline(); ok {
		if s := int(time.Until(dl).Seconds()); s > 0 {
			return s
		}
		return 1
	}
	return 0
}

// oxPost POSTs reqBody to cfg.OxBrowserURL+path and unmarshals the JSON
// envelope into out. Returns oxUpstreamStatusError for non-200 responses so
// oxExecute can classify rate-limit vs transport failures.
func oxPost(ctx context.Context, path, pageURL string, reqBody any, out any) error {
	body, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("ox %s: marshal: %w", path, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(cfg.OxBrowserURL, "/")+path,
		bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("ox %s: request: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")

	// ox-browser#173: carry X-Internal-Secret on every ox call. Empty
	// INTERNAL_SERVICE_SECRET skips the route (no header, no error) —
	// Init() warns loudly at startup in that case.
	client, err := svcauth.WrapClient(httpClient, svcauth.Route{
		BaseURL: cfg.OxBrowserURL,
		Secret:  os.Getenv(svcauth.EnvInternalSecret),
	})
	if err != nil {
		return fmt.Errorf("ox %s: svcauth: %w", path, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ox %s: do: %w", path, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	raw, err := io.ReadAll(io.LimitReader(resp.Body, oxBodyLimit))
	if err != nil {
		return fmt.Errorf("ox %s: read: %w", path, err)
	}
	if len(raw) == oxBodyLimit {
		slog.Warn("ox-browser: response body hit size limit — possible truncation",
			slog.String("endpoint", path),
			slog.Int("limit_bytes", oxBodyLimit),
			slog.String("request_url", pageURL))
		return fmt.Errorf("ox %s: response body truncated at %d bytes", path, oxBodyLimit)
	}

	if resp.StatusCode != http.StatusOK {
		return &oxUpstreamStatusError{Status: resp.StatusCode, URL: pageURL}
	}

	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("ox %s: decode: %w", path, err)
	}
	return nil
}
