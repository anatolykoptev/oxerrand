package engine

import (
	"context"
	"fmt"
	"github.com/anatolykoptev/go-engine/search"
	"log/slog"
	"strings"
	"time"
)

// Metric name constants.
//
// Naming follows Prometheus convention: lowercase, underscore-separated,
// counters end in `_total`. Dots are forbidden — they are emitted as
// `subsystem` separators by the prom bridge but otherwise reject metric
// names. Bucket/label values are appended via metrics.Label() at call
// sites and remain unchanged here (only base names are renamed).
const (
	MetricSearchRequests            = "search_requests_total"
	MetricLLMCalls                  = "llm_calls_total"
	MetricLLMErrors                 = "llm_errors_total"
	MetricFetchRequests             = "fetch_requests_total"
	MetricFetchErrors               = "fetch_errors_total"
	MetricDirectDDGRequests         = "ddg_requests_total"
	MetricDirectStartpageRequests   = "startpage_requests_total"
	MetricYandexRequests            = "yandex_requests_total"
	MetricYouTubeSearchRequests     = "youtube_search_requests_total"
	MetricYouTubeTranscriptRequests = "youtube_transcript_requests_total"
	MetricRateLimited               = "rate_limited_total"
	MetricFetchPermanent            = "fetch_permanent_total"
	MetricRouteSourceSelected       = "route_source_selected_total"
	MetricOxBrowserSearch           = "oxbrowser_search_requests_total"
	MetricOxBrowserSearchOk         = "oxbrowser_search_ok_total"
	MetricOxBrowserSearchFail       = "oxbrowser_search_fail_total"
	// MetricOxBrowserSearchEmpty counts searchViaOxBrowser calls where the
	// ox-fetch succeeded but ParseDDGHTML returned zero results (empty SERP).
	// Split from Fail (F4): a permanently dead leg is distinguishable from one
	// that found nothing — dead → Fail climbs (Ok+Empty stay flat), empty SERP
	// → Empty climbs (Ok+Fail stay flat).
	MetricOxBrowserSearchEmpty = "oxbrowser_search_empty_total"
	// MetricOxBrowserSearchParseErr counts searchViaOxBrowser calls where
	// ParseDDGHTML returned a parse error (dead-leg signal: DDG HTML structure
	// changed or ox-browser returned a block/error page). Split from Empty
	// (F4 re-review): a parse error is a dead-leg symptom, not "found nothing"
	// — folding it into Empty made it indistinguishable from a legitimate empty
	// SERP. parse error → ParseErr climbs (Ok+Empty+Fail stay flat).
	MetricOxBrowserSearchParseErr = "oxbrowser_search_parse_err_total"
	// MetricOxBrowserSearchBreakerOpen counts searchViaOxBrowser calls where
	// oxExecute returned ErrOpen (the breaker rejected us). Split from Fail
	// (F2): "the breaker rejected us" is distinguishable from "DDG timed out"
	// — both previously incremented Fail, making the two indistinguishable.
	MetricOxBrowserSearchBreakerOpen = "oxbrowser_search_breaker_open_total"
	// MetricOxBrowserSearchThrottled counts searchViaOxBrowser calls skipped
	// because the process-level ox-browser semaphore (oxSearchSem) was full.
	// The leg is a best-effort secondary RRF list — excess concurrent dispatches
	// are dropped rather than queued, mirroring runOxEscalation's TryAcquire.
	MetricOxBrowserSearchThrottled = "oxbrowser_search_throttled_total"
	// MetricOxCircuitTrips counts breaker trips, labelled by class (rl|trans)
	// and domain. Fired by OnTrip hooks in the breaker factories (F2 telemetry).
	MetricOxCircuitTrips = "ox_circuit_trips_total"
	// MetricOxCircuitRecovers counts breaker recoveries (open→closed), labelled
	// by class and domain. Fired by OnRecover hooks (F2 telemetry).
	MetricOxCircuitRecovers = "ox_circuit_recovers_total"
	// MetricOxCircuitRejected counts ErrOpen rejections, labelled by class.
	// Incremented at both ErrOpen return points in oxExecute (F2 telemetry).
	MetricOxCircuitRejected = "ox_circuit_rejected_total"
	// MetricWowaRenderTruncated counts fetchWithWowaRender calls where the
	// response body hit the wowaRenderBodyLimit ceiling (possible truncation).
	// A non-zero value means operator should raise GO_WOWA_RENDER_BODY_LIMIT
	// or inspect renderer for oversized envelopes.
	MetricWowaRenderTruncated = "wowa_render_truncated_total"

	MetricYouTubeMetadataRequests = "youtube_metadata_requests_total"
	MetricYouTubeMetadataOk       = "youtube_metadata_ok_total"
	MetricYouTubeMetadataFail     = "youtube_metadata_fail_total"

	MetricTranscriptPipelineRun      = "transcript_pipeline_runs_total"
	MetricTranscriptPipelineCacheHit = "transcript_pipeline_cache_hits_total"
	MetricTranscriptEmbedFail        = "transcript_embed_fails_total"
	MetricTranscriptLLMFail          = "transcript_llm_fails_total"
	MetricTranscriptYtDlpOk          = "transcript_fetch_ytdlp_ok_total"
	MetricTranscriptYtDlpFail        = "transcript_fetch_ytdlp_fails_total"
	MetricTranscriptScrapeOk         = "transcript_fetch_scrape_ok_total"
	MetricTranscriptScrapeFail       = "transcript_fetch_scrape_fails_total"
	MetricTranscriptEngagementOk     = "transcript_engagement_ok_total"
	MetricTranscriptEngagementFail   = "transcript_engagement_fails_total"
	MetricTranscriptPlayerOk         = "transcript_player_ok_total"
	MetricTranscriptPlayerFail       = "transcript_player_fails_total"

	MetricYTResearchRun                 = "yt_research_runs_total"
	MetricYTResearchEmpty               = "yt_research_empty_total"
	MetricYTResearchChunks              = "yt_research_chunks_total"
	MetricYTResearchVideoTranscriptFail = "yt_research_video_transcript_fails_total"
	MetricYTResearchVideoNoChunks       = "yt_research_video_no_chunks_total"
	// MetricYTResearchRecencyFiltered counts videos dropped by the TimeRange filter.
	MetricYTResearchRecencyFiltered = "yt_research_recency_filtered_total"
	// MetricYTResearchAuthorityApplied counts ranking runs where at least one video
	// had Views>0 and authority boost was active (i.e. the signal reached production).
	// Use increase([24h]) to confirm the scrape viewCountText path is live.
	MetricYTResearchAuthorityApplied = "yt_research_authority_applied_total"

	// CE rerank observability (Task 16).
	MetricResearchSkipDecision        = "research_skip_decisions_total"
	MetricResearchTier                = "research_tier_total"
	MetricResearchCEScoreDelta        = "research_ce_score_delta_total"
	MetricResearchNoRelevant          = "research_no_relevant_total"
	MetricResearchBlacklistDropped    = "research_blacklist_dropped_total"
	MetricResearchFetchURLs           = "research_fetch_urls_total"
	MetricResearchTopCE               = "research_top_ce_score_total"
	MetricResearchTopCosine           = "research_top_cosine_score_total"
	MetricResearchCEFulltextTriggered = "research_ce_fulltext_triggered_total"
	MetricCEMathFallback              = "ce_math_fallback_total"
	// MetricResearchIterate counts deep-mode second-collection-pass outcomes.
	// Labelled by outcome: ran, skip_budget, skip_fact_query, skip_saturated,
	// no_followups, empty_collect, error.
	MetricResearchIterate = "research_iterate_total"
	// MetricResearchIterateNewURLs buckets how many pass-2 URLs reached the
	// final top set — the pass's actual yield, not raw collection volume.
	MetricResearchIterateNewURLs = "research_iterate_new_urls_total"

	// LLM model chain + degrade observability.
	//
	// MetricLLMModelFail is a single chain observer wired on llmInst in Init().
	// MetricLLMModelOK records the winning model on each successful call so that
	// silent failovers are visible ("which model is actually serving prod").
	// One observer covers all 6 LLM paths (research, HN, HF, YouTube summarize,
	// transcript, query-expansion) — no per-call-site wiring required.
	MetricLLMModelFail        = "llm_model_fail_total"
	MetricLLMModelOK          = "llm_model_ok_total"
	MetricResearchLLMFallback = "research_llm_fallback_total"
	// MetricResearchDegradedBundle counts degraded-bundle responses (rerank-all-negative
	// or LLM-unavailable/empty). Labelled by reason: rerank_scored_zero, llm_unavailable, llm_empty.
	MetricResearchDegradedBundle = "research_degraded_bundle_total"
	// MetricRawSearchDegraded counts raw_web_search in-band degraded responses
	// (HTTP 200 + Degraded=true). Labelled by reason: ctx_deadline, sources_failed.
	// Sibling of MetricResearchDegradedBundle for the collection-only (no-LLM) path.
	MetricRawSearchDegraded = "raw_search_degraded_total"
	// MetricOutlierPostsAccount counts per-account outlier_posts outcomes.
	// Labelled by platform=tiktok|youtube and
	// status=ok|not_found|timeout|error|not_started. not_started is a metric-only
	// refinement of the MCP-visible error status for queue-starved accounts.
	MetricOutlierPostsAccount = "outlier_posts_account_total"
	// MetricOutlierPostsDegraded counts degraded outlier_posts account listings.
	// Labelled by reason=youtube_stats_unavailable|youtube_stats_partial.
	MetricOutlierPostsDegraded = "outlier_posts_degraded_total"
	// Brave API monthly spend gauge (exported on each successful cap check).
	MetricBraveAPIMonthlyCount = "brave_api_monthly_count"
	// MetricYTSearchDailyCount is a gauge tracking how many YouTube Data API
	// search.list calls have been made today. Exported on each successful cap check.
	// Use the value directly; resets to 0 at day boundary (24h TTL on Redis key).
	MetricYTSearchDailyCount = "youtube_search_daily_count"
	// MetricYTSearchCapReached counts how many times the daily cap was reached and
	// the request fell back to the scrape path. Use increase([24h]) to observe
	// how often the scrape fallback fires due to Data API quota exhaustion.
	MetricYTSearchCapReached = "youtube_search_cap_reached_total"
	// MetricYouTubeDataAPIUnits counts YouTube Data API v3 quota units consumed.
	// Each search.list call costs 100 units regardless of maxResults. Labelled by
	// key=primary|fallback so each key's 10k/day budget is tracked independently.
	// Counter — use increase([24h]) for rolling daily usage.
	MetricYouTubeDataAPIUnits = "youtube_data_api_units_total"
	// MetricLLMModelAbsent counts models dropped by the health-aware chain
	// builder (go-engine v1.28.0 BuildModelChainEndpointsFiltered) because
	// they were absent from the live /v1/models set at construction time.
	// Fired via WithModelFilterObserver once per Init() — not per request.
	MetricLLMModelAbsent = "llm_model_absent_total"

	// MetricCollectLateExtrasDropped counts Collect calls where the LateExtra
	// supplement arrived after its wait window and was dropped from the fusion.
	// Previously log-only (issue #269).
	MetricCollectLateExtrasDropped = "collect_late_extras_dropped_total"
	// MetricResultURLDropped counts engine results dropped at ingest (fuseRRF)
	// because their URL failed ValidateResultURL (issue #392).
	MetricResultURLDropped = "result_url_dropped_total"
	// MetricFetchURLBlocked counts URLs refused at the fetch entry
	// (FetchURLContent / FetchRawContent) by the resolve-time guard (issue #392).
	MetricFetchURLBlocked = "fetch_url_blocked_total"
	// MetricResearchAnswers counts completed pipeline calls — the denominator
	// for the low-sources share (issue #269).
	MetricResearchAnswers = "research_answers_total"
	// MetricResearchLibraryStored / MetricResearchLibraryHits count chunks
	// persisted into and results returned from the persistent research
	// library (issue #268).
	MetricResearchLibraryStored = "research_library_stored_total"
	MetricResearchLibraryHits   = "research_library_hits_total"
	// MetricResearchLowSources counts completed pipeline calls returning fewer
	// than 2 sources — the numerator for the low-sources share (issue #269).
	MetricResearchLowSources = "research_low_sources_total"

	// --- YouTube channel/playlist bulk harvest metrics ---

	// MetricYouTubeBulkRuns counts bulk harvest orchestrator invocations.
	MetricYouTubeBulkRuns = "youtube_bulk_runs_total"
	// MetricYouTubeBulkItem counts per-item harvest outcomes, labelled by result=ok|skipped|failed.
	MetricYouTubeBulkItem = "youtube_bulk_item_total"
	// MetricYouTubeBulkPartial counts harvest runs that completed with at least one non-ok item.
	MetricYouTubeBulkPartial = "youtube_bulk_partial_total"
	// MetricYouTubeBulkDuration records harvest end-to-end duration as a bucketed counter
	// (the embedded Registry has no native histogram; buckets mirror the CE-score pattern).
	MetricYouTubeBulkDuration = "youtube_bulk_duration_seconds"
	// MetricYouTubeBulkInflight is a gauge tracking concurrent transcript-worker slots in use.
	MetricYouTubeBulkInflight = "youtube_bulk_concurrency_inflight"
)

// GetMetrics returns a snapshot of all metrics including cache stats.
func GetMetrics() map[string]int64 {
	m := reg.Snapshot()
	hits, misses := CacheStats()
	m["cache_hits_total"] = hits
	m["cache_misses_total"] = misses
	return m
}

// FormatMetrics returns metrics as a simple text format for HTTP endpoint.
func FormatMetrics() string {
	m := GetMetrics()
	var sb strings.Builder
	keys := []string{
		MetricSearchRequests, MetricLLMCalls, MetricLLMErrors,
		MetricFetchRequests, MetricFetchErrors,
		MetricDirectDDGRequests, MetricDirectStartpageRequests, MetricYandexRequests,
		MetricYouTubeSearchRequests, MetricYouTubeTranscriptRequests,
		MetricRateLimited, MetricFetchPermanent, MetricOxBrowserSearch, MetricOxBrowserSearchOk, MetricOxBrowserSearchFail, MetricOxBrowserSearchEmpty, MetricOxBrowserSearchParseErr, MetricOxBrowserSearchBreakerOpen, MetricOxBrowserSearchThrottled, MetricWowaRenderTruncated,
		MetricTranscriptPipelineRun, MetricTranscriptPipelineCacheHit,
		MetricTranscriptEmbedFail, MetricTranscriptLLMFail,
		MetricTranscriptYtDlpOk, MetricTranscriptYtDlpFail,
		MetricTranscriptScrapeOk, MetricTranscriptScrapeFail,
		MetricTranscriptEngagementOk, MetricTranscriptEngagementFail,
		MetricTranscriptPlayerOk, MetricTranscriptPlayerFail,
		MetricYouTubeMetadataRequests, MetricYouTubeMetadataOk, MetricYouTubeMetadataFail,
		MetricYTResearchRun, MetricYTResearchEmpty, MetricYTResearchChunks,
		MetricYTResearchVideoTranscriptFail, MetricYTResearchVideoNoChunks,
		MetricYTResearchRecencyFiltered, MetricYTResearchAuthorityApplied,
		MetricCEMathFallback, MetricResearchLLMFallback, MetricBraveAPIMonthlyCount,
		MetricYTSearchDailyCount, search.MetricMarginaliaBudgetRemaining,
		"marginalia_cache_hits", "marginalia_cache_misses",
		MetricYouTubeBulkRuns, MetricYouTubeBulkPartial, MetricYouTubeBulkInflight,
		MetricCollectLateExtrasDropped, MetricResearchAnswers, MetricResearchLowSources,
		MetricResearchLibraryStored, MetricResearchLibraryHits,
		MetricResearchBlacklistDropped, MetricResultURLDropped, MetricFetchURLBlocked,
		"youtube_data_api_units_total{key=primary}",
		"youtube_data_api_units_total{key=fallback}",
		"cache_hits_total", "cache_misses_total",
	}
	printed := make(map[string]bool, len(keys))
	for _, k := range keys {
		fmt.Fprintf(&sb, "%s %d\n", k, m[k])
		printed[k] = true
	}
	// Dump all dynamically-keyed metrics whose base name starts with
	// MetricLLMModelFail, MetricLLMModelOK, or MetricLLMModelAbsent —
	// one line per {model=...} bucket the registry has seen. The chain
	// observer fires once per per-attempt endpoint across all 6 LLM paths;
	// the fixed-key list above cannot enumerate these model labels.
	//
	// The research_* and raw_search_* labelled counters get the same
	// treatment: their label sets (reason=, tier=, outcome=, bucket=) are
	// enumerable only at runtime, and several of them (no_relevant, iterate,
	// tier, skip_decision, ce_*) were registry-known but never surfaced
	// (issue #269). Keys already emitted via the fixed list are skipped.
	for k, v := range m {
		if printed[k] {
			continue
		}
		if formatMetricsDynamicKey(k) {
			fmt.Fprintf(&sb, "%s %d\n", k, v)
		}
	}
	// Per-domain breaker state (F2 telemetry — "which domain is open right now").
	for _, line := range OxCircuitStateLines() {
		sb.WriteString(line + "\n")
	}
	return sb.String()
}

// formatMetricsDynamicKey reports whether a dynamically-labelled counter is
// included in FormatMetrics's runtime dump.
func formatMetricsDynamicKey(k string) bool {
	return strings.HasPrefix(k, "research_") || strings.HasPrefix(k, "raw_search_") ||
		strings.HasPrefix(k, "outlier_posts_") ||
		strings.HasPrefix(k, MetricLLMModelFail+"{") ||
		strings.HasPrefix(k, MetricLLMModelOK+"{") ||
		strings.HasPrefix(k, MetricLLMModelAbsent+"{") ||
		strings.HasPrefix(k, MetricYouTubeBulkItem+"{") ||
		strings.HasPrefix(k, MetricYouTubeBulkDuration+"{") ||
		strings.HasPrefix(k, MetricYTSearchCapReached+"{") ||
		strings.HasPrefix(k, MetricOxCircuitTrips+"{") ||
		strings.HasPrefix(k, MetricOxCircuitRecovers+"{") ||
		strings.HasPrefix(k, MetricOxCircuitRejected+"{") ||
		strings.HasPrefix(k, MetricRouteSourceSelected+"{")
}

// IncrRouteSourceSelected increments once when a routing-table row is selected
// for a request. source and tag are closed routing-table label sets.
func IncrRouteSourceSelected(source, tag string) {
	if reg != nil {
		reg.Incr(fmt.Sprintf("%s{source=%s,tag=%s}", MetricRouteSourceSelected, source, tag))
	}
}

// Incrementors for sources/ sub-package.
func IncrYouTubeSearch()       { reg.Incr(MetricYouTubeSearchRequests) }
func IncrYouTubeTranscript()   { reg.Incr(MetricYouTubeTranscriptRequests) }
func IncrYouTubeMetadata()     { reg.Incr(MetricYouTubeMetadataRequests) }
func IncrYouTubeMetadataOk()   { reg.Incr(MetricYouTubeMetadataOk) }
func IncrYouTubeMetadataFail() { reg.Incr(MetricYouTubeMetadataFail) }

// IncrOxBrowserSearchOk / IncrOxBrowserSearchFail / IncrOxBrowserSearchEmpty /
// IncrOxBrowserSearchParseErr track the always-on parallel DDG-via-ox-browser
// leg (searchViaOxBrowser). A permanently dead leg is distinguishable from one
// that found nothing: transport failure → Fail climbs, parse error (dead-leg
// signal: HTML structure changed / block page) → ParseErr climbs, empty SERP
// → Empty climbs, healthy → Ok climbs. (F4 split: Empty was previously folded
// into Fail; the first fix re-folded parse errors into Empty — this third
// counter gives the parse error its own outcome so it is indistinguishable
// from neither a dead leg nor a legitimate empty SERP.)
func IncrOxBrowserSearchOk()          { reg.Incr(MetricOxBrowserSearchOk) }
func IncrOxBrowserSearchFail()        { reg.Incr(MetricOxBrowserSearchFail) }
func IncrOxBrowserSearchEmpty()       { reg.Incr(MetricOxBrowserSearchEmpty) }
func IncrOxBrowserSearchParseErr()    { reg.Incr(MetricOxBrowserSearchParseErr) }
func IncrOxBrowserSearchBreakerOpen() { reg.Incr(MetricOxBrowserSearchBreakerOpen) }
func IncrOxBrowserSearchThrottled()   { reg.Incr(MetricOxBrowserSearchThrottled) }

func IncrTranscriptPipelineRun()      { reg.Incr(MetricTranscriptPipelineRun) }
func IncrTranscriptPipelineCacheHit() { reg.Incr(MetricTranscriptPipelineCacheHit) }
func IncrTranscriptEmbedFail()        { reg.Incr(MetricTranscriptEmbedFail) }
func IncrTranscriptLLMFail()          { reg.Incr(MetricTranscriptLLMFail) }
func IncrTranscriptYtDlpOk()          { reg.Incr(MetricTranscriptYtDlpOk) }
func IncrTranscriptYtDlpFail()        { reg.Incr(MetricTranscriptYtDlpFail) }

// IncrYTResearchAuthorityApplied bumps when a youtube_research ranking run had at least
// one video with Views>0 (authority signal was live, not dormant). Confirms the scrape
// viewCountText path is reaching CompositeScore in production.
func IncrYTResearchAuthorityApplied() { reg.Incr(MetricYTResearchAuthorityApplied) }

// IncrCEMathFallback bumps when CE rerank fell back to MathReranker (cosine on
// already-computed embed vectors) due to CE timeout, circuit-open, or 5xx.
func IncrCEMathFallback() { reg.Incr(MetricCEMathFallback) }

// IncrLLMModelFail increments per-model fail counter when a per-attempt
// failure fires via the chain observer wired on llmInst. Covers all 6 LLM
// paths (research, HN, HF, YouTube summarize, transcript, query-expansion)
// through the single shared client — no per-call-site wiring required.
// errorType must be a value returned by kitllm.ClassifyErrorType (low-cardinality
// enum: auth_expiry|dependency_block|context_overflow|transient|client|unknown).
func IncrLLMModelFail(model, errorType string) {
	reg.Incr(fmt.Sprintf("%s{model=%s,error_type=%s}", MetricLLMModelFail, model, errorType))
}

// IncrLLMModelOK increments per-model success counter when the chain observer
// fires on a successful endpoint call. Mirrors the exact dynamic-bucket pattern
// of IncrLLMModelFail — one bucket per model label, same sync.Map/atomic
// mechanism, same FormatMetrics prefix-scan emission.
// Closes the "which model is actually serving prod" observability gap: without
// this counter a silent failover produces primary-fail bumps but no positive
// signal on the winner.
func IncrLLMModelOK(model string) {
	reg.Incr(fmt.Sprintf("%s{model=%s}", MetricLLMModelOK, model))
}

// IncrLLMModelAbsent increments when the health-aware chain builder
// (go-engine v1.28.0) drops a model absent from the live /v1/models list.
// Fired at Init() time (once per restart) via WithModelFilterObserver.
func IncrLLMModelAbsent(model string) {
	reg.Incr(fmt.Sprintf("%s{model=%s}", MetricLLMModelAbsent, model))
}

// IncrResearchLLMFallback increments when the LLM chain is exhausted and
// the pipeline degrades to the embedding-answer path.
func IncrResearchLLMFallback() { reg.Incr(MetricResearchLLMFallback) }

// IncrYTSearchCapReached increments when the YouTube daily search cap gate returns false
// and the request falls back to the scrape path. reason distinguishes the two failure modes:
//   - "cap_reached" — dailyLimit exceeded (newVal>limit in INCR-first gate).
//   - "redis_down"  — Redis unavailable (fail-closed, quota preserved).
//
// Use increase([24h]) on each bucket to separate quota exhaustion from infrastructure failures.
// Emitted as a dynamic-label counter; dumped by FormatMetrics prefix-scan on MetricYTSearchCapReached.
func IncrYTSearchCapReached(reason string) {
	reg.Incr(fmt.Sprintf("%s{reason=%s}", MetricYTSearchCapReached, reason))
}

// IncrResearchDegradedBundle increments when the pipeline returns a raw-bundle
// degraded result instead of a synthesized answer. reason is one of:
// "rerank_scored_zero", "llm_unavailable", or "llm_empty".
func IncrResearchDegradedBundle(reason string) {
	reg.Incr(fmt.Sprintf("%s{reason=%s}", MetricResearchDegradedBundle, reason))
}

// IncrRawSearchDegraded increments when raw_web_search returns an in-band degraded
// result (HTTP 200 + Degraded=true) instead of a trusted result set. reason is one
// of: "ctx_deadline" (request deadline expired before any source returned) or
// "sources_failed" (a configured source leg errored with no results). Mirrors
// IncrResearchDegradedBundle. Emitted as a dynamic-label counter; surfaced via the
// Prometheus bridge and dumped by FormatMetrics's prefix-scan on MetricRawSearchDegraded.
func IncrRawSearchDegraded(reason string) {
	reg.Incr(fmt.Sprintf("%s{reason=%s}", MetricRawSearchDegraded, reason))
}

// IncrOutlierPostsAccount increments the per-account outcome counter for one
// outlier_posts account result. status must be one of: ok, not_found, timeout,
// error, not_started.
func IncrOutlierPostsAccount(platform, status string) {
	reg.Incr(fmt.Sprintf("%s{platform=%s,status=%s}", MetricOutlierPostsAccount, platform, status))
}

// IncrOutlierPostsDegraded increments when one outlier_posts account listing is
// degraded. reason is one of: youtube_stats_unavailable, youtube_stats_partial.
func IncrOutlierPostsDegraded(reason string) {
	reg.Incr(fmt.Sprintf("%s{reason=%s}", MetricOutlierPostsDegraded, reason))
}

// IncrYouTubeDataAPIUnitsN adds units quota units for the given key (primary|fallback).
// Use this when the caller knows the exact cost:
//   - search.list: 100 units per call
//   - videos.list: 1 unit per call (regardless of batch size)
func IncrYouTubeDataAPIUnitsN(keyLabel string, units int) {
	reg.Add(fmt.Sprintf("%s{key=%s}", MetricYouTubeDataAPIUnits, keyLabel), int64(units))
}

// IncrYouTubeDataAPIUnits adds 100 quota units for the given key (primary|fallback).
// Called after a confirmed HTTP 200 from the YouTube Data API search.list endpoint.
// Each search.list call costs 100 units regardless of maxResults.
func IncrYouTubeDataAPIUnits(keyLabel string) {
	IncrYouTubeDataAPIUnitsN(keyLabel, 100)
}

func IncrTranscriptScrapeOk()       { reg.Incr(MetricTranscriptScrapeOk) }
func IncrTranscriptScrapeFail()     { reg.Incr(MetricTranscriptScrapeFail) }
func IncrTranscriptEngagementOk()   { reg.Incr(MetricTranscriptEngagementOk) }
func IncrTranscriptEngagementFail() { reg.Incr(MetricTranscriptEngagementFail) }
func IncrTranscriptPlayerOk()       { reg.Incr(MetricTranscriptPlayerOk) }
func IncrTranscriptPlayerFail()     { reg.Incr(MetricTranscriptPlayerFail) }

func IncrYTResearchRun()                  { reg.Incr(MetricYTResearchRun) }
func IncrYTResearchEmpty()                { reg.Incr(MetricYTResearchEmpty) }
func IncrYTResearchChunks(n int)          { reg.Add(MetricYTResearchChunks, int64(n)) }
func IncrYTResearchVideoTranscriptFail()  { reg.Incr(MetricYTResearchVideoTranscriptFail) }
func IncrYTResearchVideoNoChunks()        { reg.Incr(MetricYTResearchVideoNoChunks) }
func IncrYTResearchRecencyFiltered(n int) { reg.Add(MetricYTResearchRecencyFiltered, int64(n)) }

// IncrYouTubeBulkRun bumps the harvest orchestrator invocation counter.
func IncrYouTubeBulkRun() { reg.Incr(MetricYouTubeBulkRuns) }

// IncrYouTubeBulkItem bumps the per-item outcome counter.
// result must be one of "ok", "skipped", or "failed".
func IncrYouTubeBulkItem(result string) {
	reg.Incr(fmt.Sprintf("%s{result=%s}", MetricYouTubeBulkItem, result))
}

// IncrYouTubeBulkPartial bumps the partial-harvest counter (≥1 non-ok item).
func IncrYouTubeBulkPartial() { reg.Incr(MetricYouTubeBulkPartial) }

// ObserveYouTubeBulkDuration records the harvest end-to-end wall time as a
// bucketed counter (no native histogram in the embedded registry).
func ObserveYouTubeBulkDuration(sec float64) {
	reg.Incr(fmt.Sprintf("%s{bucket=%s}", MetricYouTubeBulkDuration, bucketizeBulkDuration(sec)))
}

// SetYouTubeBulkInflight updates the inflight-worker gauge to n.
// Called with the result of an atomic inc/dec in sources/youtube_harvest.go.
func SetYouTubeBulkInflight(n int64) {
	reg.Gauge(MetricYouTubeBulkInflight).Set(float64(n))
}

// GetYouTubeBulkInflightGauge returns the current value of the inflight gauge.
// Exposed for testing: tests verify the gauge reaches 0 after harvestTranscripts
// completes, confirming the {Add; Set} mutex ordering fix holds under concurrency.
func GetYouTubeBulkInflightGauge() float64 {
	return reg.Gauge(MetricYouTubeBulkInflight).Value()
}

// youtubeBulkItemResults enumerates every result label IncrYouTubeBulkItem is
// ever called with. Verified against the call sites in
// sources/youtube_harvest.go (2026-07-01 metrics audit), not guessed:
//   - "ok"              — cache-hit and pipeline-success paths (harvestTranscripts)
//   - "skipped"/"failed" — returned by classifyTranscriptError on a fetch error
//     (skipped = permanent: no_subs/private/unavailable; failed = transient:
//     bot_blocked/timeout/pipeline_fail)
//   - "failed"          — ProcessTranscript pipeline failure (harvestTranscripts)
//   - "enumerate_fail"  — harvestEnumerateFn error (FetchChannelHarvest)
//   - "discovered_zero" — enumerate succeeded but returned 0 entries (FetchChannelHarvest)
//
// Keep in sync with youtube_harvest.go if a new result label is ever added there.
var youtubeBulkItemResults = []string{"ok", "skipped", "failed", "enumerate_fail", "discovered_zero"}

// warmYouTubeBulkAlertMetrics pre-registers every alert-facing YouTube-bulk
// series at boot, at value 0.
//
// Why: go-kit's promBridge (go-kit/metrics/prom_bridge.go) creates each
// Counter/CounterVec/Gauge lazily on first observeCounter/observeGauge call —
// a label combination that has never fired has NO series on /metrics at all.
// Prometheus increase() over a series that only appears partway through the
// query window undercounts (or, right after a restart, the whole window has
// no series yet). All four YouTube-bulk alerts
// (alerts-go-search-youtube-bulk.yml: YouTubeBulkHighFailureRate,
// YouTubeBulkConcurrencyBreach, YouTubeBulkEnumerateEmpty,
// YouTubeBulkTranscriptStorm) read exactly the metrics warmed here, so a
// go-search restart silently blinds all four until the labels they reference
// happen to fire for the first time — which for the failure/empty-harvest
// alerts may be hours or days away.
//
// Call once from Init(), immediately after reg is constructed. Zero-delta
// Add() calls register the series without perturbing any count (confirmed:
// Registry.Add(name, 0) still calls promBridge.observeCounter(name, 0), which
// creates+registers the Counter/CounterVec on first call regardless of delta).
// Idempotent and safe to call more than once (e.g. across repeated Init()
// calls in tests) — go-kit's registerOrCollide reuses the already-registered
// collector.
func warmYouTubeBulkAlertMetrics() {
	// gosearch_youtube_bulk_item_total{result=...} — full bounded enum.
	for _, result := range youtubeBulkItemResults {
		reg.Add(fmt.Sprintf("%s{result=%s}", MetricYouTubeBulkItem, result), 0)
	}
	// gosearch_youtube_bulk_concurrency_inflight — gauge, no labels. Safe to
	// Set(0) here: warmYouTubeBulkAlertMetrics runs synchronously in Init(),
	// before any harvest worker (and its {Add;Set} mutex-guarded accounting in
	// sources/youtube_harvest.go) can start, so there is no clobber race.
	SetYouTubeBulkInflight(0)
	// gosearch_transcript_fetch_ytdlp_fails_total — no-label counter.
	reg.Add(MetricTranscriptYtDlpFail, 0)
}

// bucketizeBulkDuration maps harvest wall-clock seconds to a coarse label.
func bucketizeBulkDuration(sec float64) string {
	switch {
	case sec < 5:
		return "lt_5s"
	case sec < 15:
		return "5_15s"
	case sec < 30:
		return "15_30s"
	case sec < 60:
		return "30_60s"
	case sec < 120:
		return "60_120s"
	default:
		return "ge_120s"
	}
}

// IncrResearchSkipDecision records a skip-gate decision with the reason
// and whether CE was active.
func IncrResearchSkipDecision(reason string, ceEnabled bool) {
	reg.Incr(fmt.Sprintf("%s{reason=%s,ce_enabled=%t}", MetricResearchSkipDecision, reason, ceEnabled))
}

// IncrResearchTier records the LLM tier chosen for this search and whether
// CE was active at the time.
func IncrResearchTier(tier string, ceEnabled bool) {
	reg.Incr(fmt.Sprintf("%s{tier=%s,ce_enabled=%t}", MetricResearchTier, tier, ceEnabled))
}

// ObserveCEScoreDelta records the position shift of the top-1 URL after CE
// rerank. Value is the URL's rank in the pre-CE ordering.
func ObserveCEScoreDelta(before, after []ScoredResult) {
	if len(before) == 0 || len(after) == 0 {
		return
	}
	topAfter := after[0].URL
	for i, r := range before {
		if r.URL == topAfter {
			bucket := bucketizeCEDelta(i)
			reg.Incr(fmt.Sprintf("%s{bucket=%s}", MetricResearchCEScoreDelta, bucket))
			return
		}
	}
	// Top-after URL not in before — treat as large shift.
	reg.Incr(fmt.Sprintf("%s{bucket=unknown}", MetricResearchCEScoreDelta))
}

// IncrResearchNoRelevant records when the relevance floor rejected a query.
// reason labels: "negative_ce" (require_positive_ce fired), "below_min_score"
// (MIN_TOP_SCORE fired), or "both" when both checks rejected.
func IncrResearchNoRelevant(reason string) {
	reg.Incr(fmt.Sprintf("%s{reason=%s}", MetricResearchNoRelevant, reason))
}

// IncrResearchIterate records the deep second-collect outcome.
// outcome: ran | skip_budget | skip_fact_query | skip_saturated |
// no_followups | empty_collect | error.
func IncrResearchIterate(outcome string) {
	reg.Incr(fmt.Sprintf("%s{outcome=%s}", MetricResearchIterate, outcome))
}

// ObserveResearchIterateNewURLs buckets how many URLs from the iterative
// pass landed in the final top set (0 = the pass added nothing that ranked).
func ObserveResearchIterateNewURLs(n int) {
	reg.Incr(fmt.Sprintf("%s{bucket=%s}", MetricResearchIterateNewURLs, bucketizeFetchCount(n)))
}

// AddResearchBlacklistDropped records how many URLs the domain blacklist
// filtered out from a single pipeline run.
func AddResearchBlacklistDropped(n int) {
	if n <= 0 {
		return
	}
	reg.Add(MetricResearchBlacklistDropped, int64(n))
}

// IncrCollectLateExtrasDropped records a LateExtra supplement arriving after
// its wait window — dropped from the fusion. Previously log-only (issue #269).
func IncrCollectLateExtrasDropped() {
	reg.Incr(MetricCollectLateExtrasDropped)
}

// IncrResearchLibraryStored records n chunks persisted into the research
// library after a successful fetch (issue #268).
func IncrResearchLibraryStored(n int) {
	reg.Add(MetricResearchLibraryStored, int64(n))
}

// IncrResearchLibraryHits records n library chunks merged into a collect
// fusion (issue #268).
func IncrResearchLibraryHits(n int) {
	reg.Add(MetricResearchLibraryHits, int64(n))
}

// IncrResearchAnswers counts a completed pipeline call — the denominator for
// the low-sources share (issue #269).
func IncrResearchAnswers() {
	reg.Incr(MetricResearchAnswers)
}

// IncrResearchLowSources counts a completed pipeline call returning fewer
// than 2 sources — the numerator for the low-sources share (issue #269).
func IncrResearchLowSources() {
	reg.Incr(MetricResearchLowSources)
}

// ObserveResearchFetchURLs records the number of URLs that passed the
// fetch-worthiness gate (went to fetchPageContents). A count of 0 means
// the gate rejected everything — useful to detect threshold over-tuning.
func ObserveResearchFetchURLs(count int) {
	bucket := bucketizeFetchCount(count)
	reg.Incr(fmt.Sprintf("%s{bucket=%s}", MetricResearchFetchURLs, bucket))
}

func bucketizeFetchCount(n int) string {
	switch {
	case n == 0:
		return "0"
	case n <= 2:
		return "1-2"
	case n <= 5:
		return "3-5"
	case n <= 10:
		return "6-10"
	default:
		return "10+"
	}
}

// ObserveResearchTopScores records the top-1 CE and cosine scores from a
// pipeline run. Emitted as bucketed counters because the embedded Registry
// doesn't expose a native histogram primitive.
func ObserveResearchTopScores(topCE, topCosine float32) {
	reg.Incr(fmt.Sprintf("%s{bucket=%s}", MetricResearchTopCE, bucketizeCEScore(topCE)))
	reg.Incr(fmt.Sprintf("%s{bucket=%s}", MetricResearchTopCosine, bucketizeCosineScore(topCosine)))
}

// bucketizeCEScore bins CE scores (typical range -0.7 .. +0.7).
func bucketizeCEScore(s float32) string {
	switch {
	case s < -0.4:
		return "lt_-0.4"
	case s < -0.1:
		return "-0.4_-0.1"
	case s < 0:
		return "-0.1_0"
	case s < 0.1:
		return "0_0.1"
	case s < 0.3:
		return "0.1_0.3"
	case s < 0.5:
		return "0.3_0.5"
	default:
		return "ge_0.5"
	}
}

// bucketizeCosineScore bins cosine scores. On normalized e5-large most values
// sit in 0.85-0.95; wider buckets below to catch outliers.
func bucketizeCosineScore(s float32) string {
	switch {
	case s < 0.5:
		return "lt_0.5"
	case s < 0.8:
		return "0.5_0.8"
	case s < 0.85:
		return "0.8_0.85"
	case s < 0.90:
		return "0.85_0.9"
	case s < 0.95:
		return "0.9_0.95"
	default:
		return "ge_0.95"
	}
}

// IncrResearchCEFulltextTriggered records whether CE-fulltext ran (and why).
// reason: "deep" (depth=deep path), "uncertain_tier" (tier=uncertain path),
// "skipped" (neither condition, CE-fulltext did not run).
func IncrResearchCEFulltextTriggered(reason string) {
	reg.Incr(fmt.Sprintf("%s{reason=%s}", MetricResearchCEFulltextTriggered, reason))
}

// bucketizeCEDelta maps a raw top-1 shift to a coarse histogram label.
func bucketizeCEDelta(shift int) string {
	switch {
	case shift == 0:
		return "0"
	case shift <= 2:
		return "1-2"
	case shift <= 5:
		return "3-5"
	case shift <= 10:
		return "6-10"
	default:
		return "10+"
	}
}

// TrackOperation logs a warning if an operation takes longer than threshold.
func TrackOperation(ctx context.Context, name string, fn func(context.Context) error) error {
	start := time.Now()
	err := fn(ctx)
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		slog.Warn("slow operation", slog.String("op", name), slog.Duration("elapsed", elapsed))
	}
	return err
}
