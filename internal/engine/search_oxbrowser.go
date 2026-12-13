package engine

// search_oxbrowser.go — parallel DDG source via ox-browser /fetch.
//
// This leg runs ALONGSIDE SearchDirect (not inside it) to give RRF a second
// rank-list for DDG results. Without it, Collect has only 1 resultSet (SearchDirect
// merged) and RRF degrades to preserving insertion order — Bing/Wikipedia/Yep
// results dominate regardless of relevance.
//
// Relationship with ox-escalation (fetchWithOxBrowser inside SearchDirect):
// - searchViaOxBrowser: always-on parallel DDG source (Score=0.7, separate RRF list)
// - ox-escalation: on-demand fallback for BLOCKED engines (DDG, Brave, Bing)
//
// Yes, DDG is fetched twice when DDG direct is blocked: once here (always-on),
// once via ox-escalation (if blocked). The trade is conditional, not
// unconditional: the leg fires only when the domain breaker admits it and the
// process-level oxSearchSem has a free slot — a dead or saturated leg is
// dropped (and counted) rather than re-priced at a dead host's latency.
// When DDG direct succeeds, ox-escalation skips DDG (not in BlockCache).
//
// BlockCache is deliberately NOT consulted here: a mark means "the engine
// captcha-blocks DIRECT requests" — exactly the state where this ox-browser
// leg is most valuable. Marking on THIS leg's failure would instead suppress
// the direct legs for a different egress's failure — cross-contamination.
//
// This leg now goes through oxExecute (per-domain breaker + pacer) and bumps an
// outcome counter, so a permanently dead leg is distinguishable from one that
// found nothing (previously both returned nil silently). The breaker key is the
// DDG host; the pacer spacing for DDG defaults to 0 (DDG is SYN-dropped on our
// egress, not rate-limited — spacing a dead host only delays failure; the breaker
// handles it via the short transport cooldown).
//
// Pacer scope (finding F2): the pacer spaces our dispatches to ox-browser, not
// the engine's inbound view of us. The real outbound request leaves from
// ox-browser, which has its own per-domain limiter and other fleet consumers.
// The pacer reduces our contribution; it cannot deliver human-like pacing from
// the engine's perspective.

import (
	"context"
	"errors"
	"log/slog"

	"github.com/anatolykoptev/go-engine/websearch"
)

// searchViaOxBrowser fetches DuckDuckGo HTML through ox-browser /fetch
// and parses it as a parallel source for RRF fusion. Score=0.7 (below direct
// scrapers at 1.0) so direct results win ties, but DDG consensus URLs get
// an RRF boost from appearing in two lists.
func searchViaOxBrowser(ctx context.Context, query, timeRange string) []SearxngResult {
	if cfg.OxBrowserURL == "" {
		return nil
	}

	// Collect waits for this leg, so it needs a deadline of its own: without one
	// a dead DDG held every research call for the ox /fetch transport timeout
	// (OX_FETCH_TIMEOUT_SECS + 4 s). The leg runs inside the per-source deadline.
	ctx, cancel := context.WithTimeout(ctx, directLegBudget())
	defer cancel()

	// Admission control: one slot from the process-level semaphore. Full →
	// skip the leg (best-effort secondary RRF list) rather than stack a
	// dispatch on the shared ox-browser host — mirrors runOxEscalation's
	// TryAcquire-skip convention (#235). Nil sem (uninitialized engine in
	// tests) → no admission check.
	if oxSearchSem != nil {
		select {
		case oxSearchSem <- struct{}{}:
			defer func() { <-oxSearchSem }()
		default:
			IncrOxBrowserSearchThrottled()
			slog.Debug("searchViaOxBrowser: semaphore full — leg dropped")
			return nil
		}
	}

	ddgURL := websearch.DDGHTMLURL(query, websearch.SearchOpts{TimeRange: timeRange})
	html, err := oxExecute(ctx, ddgURL, func() (string, error) {
		return fetchViaOxBrowserFetch(ctx, ddgURL)
	})
	if err != nil {
		// F2: distinguish breaker rejection from transport failure. Folding
		// ErrOpen into the generic Fail counter made "the breaker rejected us"
		// indistinguishable from "DDG timed out" — the same conflation the F4
		// fix split two lines below. Give ErrOpen its own outcome.
		var oe *oxErrOpen
		if errors.As(err, &oe) {
			IncrOxBrowserSearchBreakerOpen()
			slog.Warn("searchViaOxBrowser: breaker open",
				slog.String("url", ddgURL),
				slog.String("domain", oe.Domain),
				slog.String("class", oe.Class))
			return nil
		}
		IncrOxBrowserSearchFail()
		slog.Debug("searchViaOxBrowser: ox-fetch failed",
			slog.String("url", ddgURL),
			slog.Any("error", err))
		return nil
	}

	results, err := websearch.ParseDDGHTML([]byte(html))
	if err != nil {
		// F4: a parse error is a dead-leg signal (DDG HTML structure changed or
		// ox-browser returned a block/error page) — NOT "found nothing." It gets
		// its own counter so it is indistinguishable from neither a transport
		// failure (Fail) nor a legitimate empty SERP (Empty). The first fix
		// folded parse errors into Empty — the mirror image of the original
		// conflation; this split gives the parse error its own outcome.
		IncrOxBrowserSearchParseErr()
		slog.Debug("searchViaOxBrowser: DDG HTML parse error",
			slog.String("url", ddgURL),
			slog.Any("error", err))
		return nil
	}
	if len(results) == 0 {
		// F4: an empty SERP is NOT a dead leg — the query found nothing.
		IncrOxBrowserSearchEmpty()
		return nil
	}

	IncrOxBrowserSearchOk()
	out := make([]SearxngResult, 0, len(results))
	for _, r := range results {
		out = append(out, SearxngResult{
			Title:   r.Title,
			URL:     r.URL,
			Content: r.Content,
			Score:   0.7, // below direct (1.0) — RRF boost from separate list, not score
		})
	}
	return out
}
