package engine

// Pipeline source collection: parallel SearXNG queries + direct scrapers +
// ox-browser. Produces the raw SearxngResult stream that the pipeline then
// dedups, scores, and summarizes.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-engine/sources"
	"github.com/anatolykoptev/go-kit/rerank"
)

// ErrSourcesBlocked is returned by Collect when every direct scraper leg was
// attempted but none returned usable results (DirectStats.Attempted>0 && OK==0).
// Callers should degrade gracefully rather than propagate a hard error:
//   - raw_web_search sets Degraded=true + DegradeReasonSourcesFailed (in-band, HTTP 200)
//   - research pipeline (CallerResearch) builds a degraded bundle via buildDegradedBundle
//
// The error is wrapped, so callers use errors.Is(err, ErrSourcesBlocked) to detect it.
// It is NOT returned when Attempted==0 (all legs IsBlocked-skipped by BlockCache — that
// path is covered by the block-cache's own degraded memory).
var ErrSourcesBlocked = errors.New("all direct scraper legs blocked")

// rrfFuser is package-scoped so we don't allocate one per request. NewRRF
// only fails on negative k, so the constructor cannot panic for our k=60
// (Cormack-Clarke 2009 standard).
var rrfFuser = func() rerank.RankFuser {
	f, _ := rerank.NewRRF(60)
	return f
}()

// collectDirectFn is the seam for the direct-scraper fan-out inside Collect.
// Default: the real SearchDirect wrapper (language-routing + pacer + block-cache).
// Tests override it to inject controlled DirectStats without network I/O.
var collectDirectFn = SearchDirect

// runSearXNGQuery dispatches to SearchQuery (categories support) or legacy Search.
func runSearXNGQuery(ctx context.Context, sq SearchQuery, lang, timeRange string) ([]SearxngResult, error) {
	if sq.Categories != "" {
		extra := map[string]string{"categories": sq.Categories}
		if sq.Engines != "" {
			extra["engines"] = sq.Engines
		}
		return SearchSearXNGQuery(ctx, sources.Query{
			Text:      sq.Query,
			Language:  lang,
			TimeRange: timeRange,
			Extra:     extra,
		})
	}
	return SearchSearXNG(ctx, sq.Query, lang, timeRange, sq.Engines)
}

// CallerKind identifies which pipeline caller is invoking Collect.
// It is carried in CollectOpts for future per-caller observability or
// policy enforcement without changing the Collect signature.
type CallerKind uint8

const (
	// CallerRaw is the raw_web_search path: no LLM, results returned directly.
	CallerRaw CallerKind = iota
	// CallerResearch is the research pipeline: results are reranked, fetched, and LLM-summarized.
	CallerResearch
)

// String returns the log-friendly name for the caller kind.
func (c CallerKind) String() string {
	switch c {
	case CallerRaw:
		return "raw"
	case CallerResearch:
		return "research"
	default:
		return "unknown"
	}
}

// CollectOpts narrows the source-collection inputs from the wider PipelineOpts
// god-struct. Collect reads exactly these four fields and nothing else.
// Adding fields here is safe; removing them is a breaking change to callers.
type CollectOpts struct {
	// Queries are the parallel SearXNG sub-queries (may be empty; direct scrapers run regardless).
	// Queries marked DirectForm additionally run on the direct scrapers.
	Queries []SearchQuery
	// TimeRange is the time filter forwarded to SearXNG ("day", "month", "year", or "").
	TimeRange string
	// ExtraResults are pre-fetched results (domain APIs, arXiv, etc.) merged before dedup.
	ExtraResults []SearxngResult
	// LateExtra delivers best-effort results asynchronously; they merge into
	// the fusion only if delivered within LateExtraWait of collection start —
	// late arrivals are dropped. A slow supplement (e.g. YouTube transcript
	// downloads) must never gate the pipeline. Nil channel → no wait.
	LateExtra <-chan []SearxngResult
	// LateExtraWait bounds the wait for LateExtra measured from collection
	// start (0 → defaultLateExtraWait).
	LateExtraWait time.Duration
	// Caller identifies the invoking pipeline stage for observability.
	Caller CallerKind
}

// defaultLateExtraWait is the default window during which LateExtra results
// may still merge into the fusion. Sized so a typical yt-dlp transcript fetch
// (~5-15s) usually lands while a pathological one (observed ~2min) is dropped
// instead of stalling the whole research call.
const defaultLateExtraWait = 20 * time.Second

// Collect runs parallel SearXNG queries (if configured) and direct scrapers,
// then fuses all result sets with RRF. SearXNG is optional — the pipeline works without it.
// Collect is a pure retrieval function: it never calls the embedder or LLM.
func Collect(ctx context.Context, query, lang string, opts CollectOpts) ([]SearxngResult, error) {
	// Late extras get a window measured from collection START so a slow
	// supplement overlaps the web sources instead of being stacked on top.
	var lateTimer *time.Timer
	if opts.LateExtra != nil {
		wait := opts.LateExtraWait
		if wait <= 0 {
			wait = defaultLateExtraWait
		}
		lateTimer = time.NewTimer(wait)
		defer lateTimer.Stop()
	}

	// SearXNG queries (if configured).
	var resultSets [][]SearxngResult
	var lastErr error
	if cfg.SearxngURL != "" {
		resultSets, lastErr = collectSearXNGSets(ctx, opts, lang)
	}

	// Extra results (domain APIs, arXiv, StackOverflow, etc.).
	if len(opts.ExtraResults) > 0 {
		resultSets = append(resultSets, opts.ExtraResults)
	}

	// Direct scrapers + ox-browser in parallel.
	directQuery := query
	if len(opts.Queries) > 0 {
		directQuery = opts.Queries[0].Query
	}
	forms := directSearchForms(directQuery, opts.Caller)
	// Preserve site restrictions verbatim, including on comparison searches.
	for i, q := range opts.Queries {
		if i > 0 && q.DirectForm && q.Query != "" {
			forms = append(forms, q.Query)
		}
	}
	legs := collectDirectLegs(ctx, forms, lang, opts.TimeRange)
	legSets, dstats := mergeDirectLegs(legs)
	resultSets = append(resultSets, legSets...)

	resultSets = appendLateExtras(resultSets, lateTimer, opts.LateExtra)

	totalRaw := 0
	for _, rs := range resultSets {
		totalRaw += len(rs)
	}
	merged := fuseRRF(resultSets)

	merged = escalateBraveAPI(ctx, merged, directQuery)

	afterFuse := len(merged)
	if opts.TimeRange != "" {
		merged = filterByRecency(merged, opts.TimeRange, lang)
	}

	slog.Info("pipeline: collect",
		slog.String("caller", opts.Caller.String()),
		slog.Int("sources", len(resultSets)),
		slog.Int("total_raw", totalRaw),
		slog.Int("after_fuse", afterFuse),
		slog.Int("after_recency", len(merged)),
		slog.String("fusion", "rrf"),
		slog.Int("direct_queries", len(forms)),
		slog.Int("direct_attempted", dstats.Attempted),
		slog.Int("direct_ok", dstats.OK),
		slog.Int("direct_failed", dstats.Failed),
		slog.Int("direct_empty", dstats.Empty),
	)
	if len(merged) == 0 {
		if err := collectEmptyError(dstats, lastErr); err != nil {
			return nil, err
		}
	}
	return merged, nil
}

// collectSearXNGSets runs the SearXNG queries and returns the non-empty
// result sets plus the last error seen.
func collectSearXNGSets(ctx context.Context, opts CollectOpts, lang string) ([][]SearxngResult, error) {
	var resultSets [][]SearxngResult
	var lastErr error
	for _, r := range runSearXNGQueries(ctx, opts.Queries, lang, opts.TimeRange) {
		if r.err != nil {
			lastErr = r.err
		} else if len(r.results) > 0 {
			resultSets = append(resultSets, r.results)
		}
	}
	return resultSets, lastErr
}

// directSearchForms returns the query forms searched on the direct legs.
//
// A "difference between X and Y" query is searched as the entity-only
// "X vs Y" (see ComparisonSearchForms), because engines read the template
// as a dictionary lookup. At most one extra form (Russian keeps the
// original), so the per-engine call count grows by at most one. Research
// only: raw_web_search returns what the caller typed.
func directSearchForms(directQuery string, caller CallerKind) []string {
	forms := []string{directQuery}
	if caller == CallerResearch {
		if cf := ComparisonSearchForms(directQuery); len(cf) > 0 {
			forms = cf
		}
	}
	return forms
}

// mergeDirectLegs flattens the direct legs into rank-lists (direct, then the
// per-engine extras, then ox for every leg) and sums their stats.
func mergeDirectLegs(legs []directLeg) ([][]SearxngResult, search.DirectStats) {
	var resultSets [][]SearxngResult
	var dstats search.DirectStats
	for _, l := range legs {
		if len(l.direct) > 0 {
			resultSets = append(resultSets, l.direct)
		}
		// Yahoo and Keenable: one rank-list per engine, so RRF sees them as
		// separate voters rather than as part of the vendored fan-out's list.
		resultSets = append(resultSets, l.extra...)
		dstats.Attempted += l.extraStats.Attempted
		dstats.OK += l.extraStats.OK
		dstats.Empty += l.extraStats.Empty
		dstats.Failed += l.extraStats.Failed
		dstats.Shed += l.extraStats.Shed
		dstats.Attempted += l.stats.Attempted
		dstats.OK += l.stats.OK
		dstats.Empty += l.stats.Empty
		dstats.Failed += l.stats.Failed
		dstats.Shed += l.stats.Shed
	}
	for _, l := range legs {
		if len(l.ox) > 0 {
			resultSets = append(resultSets, l.ox)
		}
	}
	return resultSets, dstats
}

// appendLateExtras merges the late supplement only if it delivers within the
// window started at collection entry; otherwise proceeds without it. The
// goroutine sending on the channel is expected to carry its own bounded ctx so
// a dropped fetch also dies promptly.
func appendLateExtras(resultSets [][]SearxngResult, lateTimer *time.Timer, lateExtra <-chan []SearxngResult) [][]SearxngResult {
	if lateTimer == nil {
		return resultSets
	}
	select {
	case extra := <-lateExtra:
		if len(extra) > 0 {
			resultSets = append(resultSets, extra)
		}
	case <-lateTimer.C:
		IncrCollectLateExtrasDropped()
		slog.Info("collect: late extras dropped — supplement exceeded wait")
	}
	return resultSets
}

// escalateBraveAPI is the Brave API escalation gate (ADR-001):
// Fires post-fan-out, sequentially, when:
//
//	(1) DirectBraveAPI=true and BraveAPIKey set (DIRECT_BRAVE_API + BRAVE_API_KEY)
//	(2) merged result count < BraveEscalateThreshold (default 3)
//	(3) Redis cap check passes (fail-closed: Redis down → skip Brave entirely)
//
// ADR-001 invariant 2: Redis unavailable → braveAPICheckAndIncrement returns false
// → Brave is NEVER called when Redis is down. The cap check is the gate.
func escalateBraveAPI(ctx context.Context, merged []SearxngResult, directQuery string) []SearxngResult {
	if cfg.DirectBraveAPI && cfg.BraveAPIKey != "" && len(merged) < cfg.BraveEscalateThreshold {
		if allowed := braveAPICheckAndIncrement(ctx, cfg.BraveMonthlyLimit); allowed {
			braveResults := SearchBraveAPIDirect(ctx, directQuery, cfg.BraveAPIKey)
			if len(braveResults) > 0 {
				merged = fuseRRF([][]SearxngResult{merged, braveResults})
				slog.Info("pipeline: brave_api escalation",
					slog.Int("brave_count", len(braveResults)),
					slog.Int("merged_after", len(merged)),
				)
			}
		}
	}
	return merged
}

// collectEmptyError returns the error for a collection that produced no merged
// results, or nil for a healthy zero-hit.
func collectEmptyError(dstats search.DirectStats, lastErr error) error {
	// All-blocked detection (closes the dormant-Degraded gap):
	// when every launched direct leg returned nothing usable, signal ErrSourcesBlocked
	// so the caller can degrade gracefully. Covers two sub-cases:
	//   - Failed>0, Empty==0: hard error / connection failure (DC-IP block, network error)
	//   - Empty>0, Failed==0: SERP returned empty pages — on broad-web SERP scrapers this
	//     is empirically a soft-block (censorship / anti-bot redirect), not a genuine
	//     zero-result query. A real zero-match query would have OK>0 (engine answered with
	//     a result set that happened to be empty for the query terms).
	// Both sub-cases are intentionally treated as degraded — do NOT change to require
	// Failed>0, or the soft-block path silently regresses to a healthy-zero response.
	//
	// Attempted==0 means all enabled legs were IsBlocked-skipped (BlockCache). That
	// path is covered by the block-cache's own degraded memory; do not force
	// sources_failed there.
	if dstats.Attempted > 0 && dstats.OK == 0 {
		return fmt.Errorf("search failed: all direct scraper legs blocked (attempted=%d, failed=%d, empty=%d): %w",
			dstats.Attempted, dstats.Failed, dstats.Empty, ErrSourcesBlocked)
	}
	if lastErr != nil {
		return fmt.Errorf("search failed: %w", lastErr)
	}
	return nil
}

// directLeg is the outcome of searching one query form on the direct legs.
type directLeg struct {
	direct []SearxngResult
	stats  search.DirectStats
	ox     []SearxngResult
	// extra holds the Yahoo/Keenable rank-lists (direct_extra.go), one per
	// engine, with their own stats so the vendored fan-out's accounting is
	// untouched.
	extra      [][]SearxngResult
	extraStats search.DirectStats
}

// collectDirectLegs runs the direct scrapers for every form concurrently and
// returns one directLeg per form, in forms order. The ox-browser DDG source
// runs for forms[0] only: it exists to give RRF a second DDG rank-list, and the
// extra forms target the scrapers that answer in-process.
//
// Parallel DDG source via ox-browser /fetch — gives RRF a second rank-list for
// DDG results. Without this, Collect has only 1 resultSet (SearchDirect merged)
// and RRF degrades to preserving insertion order (Bing/Wikipedia/Yep dominate
// regardless of relevance). Score=0.7 so direct results win ties, but DDG
// consensus URLs get an RRF boost from appearing in two lists. DDG is fetched
// twice when blocked (here + ox-escalation), but the ~0.5s cost is worth the
// RRF quality boost.
func collectDirectLegs(ctx context.Context, forms []string, lang, timeRange string) []directLeg {
	legs := make([]directLeg, len(forms))
	var wg sync.WaitGroup
	for i, form := range forms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			legs[i].direct, legs[i].stats = collectDirectFn(ctx, form, lang, timeRange)
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			legs[i].extra, legs[i].extraStats = collectExtraFn(ctx, form, lang, timeRange)
		}()
		if i == 0 && cfg.OxBrowserURL != "" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				legs[i].ox = searchViaOxBrowser(ctx, form, timeRange)
			}()
		}
	}
	wg.Wait()
	return legs
}

// fuseRRF fuses N source rank-lists via Reciprocal Rank Fusion (Cormack-
// Clarke 2009, k=60). Replaces FuseWRR. Why RRF here:
//
//   - Sources (DDG/Bing/Brave/Reddit/Yandex/SearXNG) frequently agree on the
//     top URLs. WRR's round-robin gives no consensus boost — a URL ranked #1
//     on three engines and #5 on a fourth interleaves with a URL ranked #1
//     on one engine only. RRF's score 1/(60+rank) sums across all lists, so
//     consensus URLs surface to the top automatically.
//   - Source-specific scores are on different scales (Yandex relevance 0-1,
//     SearXNG TF-IDF, direct scrapers no score). RRF only uses ranks, which
//     normalises across heterogeneous backends.
//   - k=60 is the Cormack-Clarke published default; weights are uniform per
//     source today (no env yet). If we want to dampen e.g. Reddit later,
//     swap to NewWeightedRRF — same call shape.
//
// Implementation: build url-keyed lists (one per source preserving rank
// order), Fuse to []rerank.Fused, then map fused IDs back to the
// SearxngResult struct using the first occurrence we saw across sources.
func fuseRRF(resultSets [][]SearxngResult) []SearxngResult {
	if len(resultSets) == 0 {
		return nil
	}
	// First-seen result per URL: fusion gives us back URLs only, we need to
	// recover the SearxngResult payload.
	firstSeen := make(map[string]SearxngResult, 64)
	lists := make([][]string, 0, len(resultSets))
	for _, rs := range resultSets {
		urls := make([]string, 0, len(rs))
		for _, r := range rs {
			if r.URL == "" || dropUnsafeResultURL(r.URL) {
				continue
			}
			if _, ok := firstSeen[r.URL]; !ok {
				firstSeen[r.URL] = r
			}
			urls = append(urls, r.URL)
		}
		if len(urls) > 0 {
			lists = append(lists, urls)
		}
	}
	fused := rrfFuser.Fuse(lists...)
	out := make([]SearxngResult, 0, len(fused))
	for _, f := range fused {
		if r, ok := firstSeen[f.ID]; ok {
			r.Score = f.Score
			out = append(out, r)
		}
	}
	return out
}

type searxngQueryResult struct {
	results []SearxngResult
	err     error
}

// runSearXNGQueries dispatches parallel SearXNG queries and collects results.
func runSearXNGQueries(ctx context.Context, queries []SearchQuery, lang, timeRange string) []searxngQueryResult {
	channels := make([]chan searxngQueryResult, len(queries))
	for i, sq := range queries {
		ch := make(chan searxngQueryResult, 1)
		channels[i] = ch
		go func(sq SearchQuery, ch chan searxngQueryResult) {
			r, err := runSearXNGQuery(ctx, sq, lang, timeRange)
			ch <- searxngQueryResult{r, err}
		}(sq, ch)
	}
	out := make([]searxngQueryResult, 0, len(channels))
	for _, ch := range channels {
		select {
		case res := <-ch:
			out = append(out, res)
		case <-ctx.Done():
			return out
		}
	}
	return out
}
