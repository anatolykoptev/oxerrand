package engine

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-engine/sources"
	"github.com/anatolykoptev/go-kit/strutil"
)

// SearchSearXNG queries the SearXNG instance and returns raw results.
// Returns nil results when SearXNG is not configured.
func SearchSearXNG(ctx context.Context, query, language, timeRange, engines string) ([]SearxngResult, error) {
	if searxngInst == nil {
		return nil, nil
	}
	return searxngInst.Search(ctx, query, language, timeRange, engines)
}

// SearchSearXNGQuery queries SearXNG using sources.Query for category support.
// Returns nil results when SearXNG is not configured.
func SearchSearXNGQuery(ctx context.Context, q sources.Query) ([]SearxngResult, error) {
	if searxngInst == nil {
		return nil, nil
	}
	return searxngInst.SearchQuery(ctx, q)
}

// FilterByScore removes results below minScore, keeping at least minKeep.
func FilterByScore(results []SearxngResult, minScore float64, minKeep int) []SearxngResult {
	return search.FilterByScore(results, minScore, minKeep)
}

// SearchDirect queries enabled direct scrapers in parallel.
// Returns merged results and per-leg outcome stats.
// Language routing (mutually exclusive): Yandex runs only for Russian queries
// (paid API, no value for English); Brave runs only for non-Russian queries
// (weak on RU content, where Yandex already dominates, and it spares the
// capped Brave API).
//
// The caller uses DirectStats.Attempted>0 && DirectStats.OK==0 to detect a
// fully-blocked fan-out (DC-IP / censorship degraded mode).
func SearchDirect(ctx context.Context, query, language, timeRange string) ([]SearxngResult, search.DirectStats) {
	dcfg := directSearchConfig()
	dcfg.TimeRange = timeRange
	if isRussianQuery(query, language) {
		dcfg.Brave = false
	} else {
		dcfg.Yandex = search.YandexConfig{}
	}
	// Marginalia indexes English text only. Gating it here, at the config
	// level, means a non-English query never consults the (capped) daily
	// budget at all — the engine leg is not even started.
	marginaliaEnabled := dcfg.Marginalia
	if reason := marginaliaSkipReason(query, language); reason != "" {
		if marginaliaEnabled {
			recordSourceResult("marginalia", reason)
		}
		dcfg.Marginalia = false
	}
	return runDirectGuarded(ctx, dcfg, query, language)
}

// langAllCode is the pipeline's "no language filter" sentinel (see PipelineOpts.Language).
const langAllCode = "all"

// marginaliaSkipReason reports why the Marginalia language gate skips a query,
// or returns empty when the query should be treated as English. The cheap
// explicit-language check runs first: a caller-supplied non-English language
// code settles it without inspecting the query text. When the language is
// empty, "all" or "en*", the query then has to contain at least one ASCII
// letter: a query with no Latin letters (empty, digits-only, emoji, or a
// non-Latin script) must not spend Marginalia budget. Otherwise character-ratio
// detection decides, where anything not detected as Russian, Chinese or Spanish
// is English per strutil.DetectLang.
//
// Known limit: Latin-script non-English queries (German, French, Portuguese,
// Italian, Polish) without an explicit language are still counted as English
// because strutil.DetectLang cannot tell them apart.
func marginaliaSkipReason(query, language string) string {
	if language != "" && language != langAllCode {
		lang := strings.ToLower(language)
		if lang != "en" && !strings.HasPrefix(lang, "en-") {
			return outcomeNonEnglish
		}
	}
	hasASCIILetter := false
	for i := 0; i < len(query); i++ {
		c := query[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			hasASCIILetter = true
			break
		}
	}
	if !hasASCIILetter {
		return outcomeNoASCIILetter
	}
	if strutil.DetectLang(query) != strutil.LangEN {
		return outcomeNonEnglish
	}
	return ""
}

// isRussianQuery returns true if language is explicitly Russian or query contains Cyrillic.
func isRussianQuery(query, language string) bool {
	if language == "ru" || language == "ru-RU" {
		return true
	}
	return strutil.DetectLang(query) == strutil.LangRU
}

// DedupByDomain limits results to maxPerDomain per domain.
// High-score results (score >= highScoreThreshold) bypass the per-domain limit.
func DedupByDomain(results []SearxngResult, maxPerDomain int, highScoreThreshold ...float64) []SearxngResult {
	return search.DedupByDomain(results, maxPerDomain, highScoreThreshold...)
}

// directSearchConfig builds a search.DirectConfig from engine state.
func directSearchConfig() search.DirectConfig {
	// direct=primary (free, our IP), proxy=fallback (paid Webshare, used only
	// on 402/407/5xx/net_err per go-engine search/dual_browser.go).
	//
	// Rationale: most search engines (Reddit JSON, Yep API, Yandex API) work
	// fine direct from our IP. Bing/Brave occasionally rate-limit but the
	// fallback handles that. Webshare bandwidth ~$/GB so saving it for the
	// strictly-blocked cases drops monthly cost ~70% per ops estimate.
	//
	// Pre-2026-05-16 wiring was inverted (proxy=primary, direct=typed-nil
	// fallback) which caused a 2026-05-16 nil-pointer panic when Webshare
	// returned 402. See go-engine PR #5 for the dualBrowser typed-nil guard.
	var primary search.BrowserDoer = fetcherDirect.DirectClient()
	var fb search.BrowserDoer
	if primary == nil {
		// No direct client built — fall back to old behaviour (proxy only,
		// no fallback). Should not happen post-WithDirectFirst(true) in init.go.
		slog.Warn("directSearchConfig: fetcherDirect.DirectClient() returned nil; falling back to proxy-only")
		primary = fetcherProxy.BrowserClient()
	} else if cfg.DirectFallbackBrowser {
		// Proxy serves as fallback only when DIRECT_FALLBACK_BROWSER=true (default).
		// Set DIRECT_FALLBACK_BROWSER=false to disable proxy fallback entirely
		// (direct-only mode, useful for testing or when proxy is fully down).
		fb = fetcherProxy.BrowserClient()
	}
	// mojeekBrowser is the proxy (residential-exit) BrowserClient used ONLY for
	// Mojeek when it is enabled. nil otherwise. cfg.DirectMojeek is true only
	// when a residential webshare pool is configured, so BrowserClient() is
	// non-nil in that case.
	var mojeekBrowser search.BrowserDoer
	if cfg.DirectMojeek {
		if pb := fetcherProxy.BrowserClient(); pb != nil {
			mojeekBrowser = pb
		} else {
			slog.Warn("directSearchConfig: DirectMojeek=true but proxy BrowserClient is nil; Mojeek will fall back to the (blocked) direct doer")
		}
	}

	dcfg := search.DirectConfig{
		Browser:         primary,
		FallbackBrowser: fb,
		DDG:             cfg.DirectDDG,
		Startpage:       cfg.DirectStartpage,
		Brave:           cfg.DirectBrave,
		Reddit:          cfg.DirectReddit,
		Bing:            cfg.DirectBing,
		Yep:             cfg.DirectYep,
		Wikipedia:       cfg.DirectWikipedia,
		Marginalia:      cfg.DirectMarginalia,
		MarginaliaKey:   cfg.MarginaliaAPIKey,
		// Redis-backed daily cap (restart-surviving, fail-closed); without it
		// go-engine falls back to an in-memory budget that resets on restart.
		MarginaliaBudget: marginaliaBudget{limit: cfg.MarginaliaDailyBudget},
		// Redis-backed 24h response cache, checked before the budget gate (a hit spends
		// no budget); fail-open, unlike the gate.
		MarginaliaCache: marginaliaCache{},
		Mojeek:          cfg.DirectMojeek,
		// Route Mojeek through the proxy (residential) BrowserClient, not the
		// direct doer. Mojeek is enabled only when a residential webshare proxy is
		// configured (see config.go resolveMojeekEnabled), so when DirectMojeek is
		// true the proxy BrowserClient is non-nil. The direct egress IP is
		// permanently blocked by Mojeek's per-network anti-bot gate. Nil when
		// Mojeek is disabled → go-engine runMojeek falls back to the shared doer
		// (and Mojeek does not run at all, since cfg.Mojeek is false).
		MojeekBrowser: mojeekBrowser,
		// Reddit OAuth (Phase 4). redditTokenManagerInst is nil unless
		// REDDIT_CLIENT_ID/SECRET/USER_AGENT env vars are set (dormant by default).
		// When non-nil, go-engine routes Reddit through OAuth Tier 1.
		RedditTokenManager: redditTokenManagerInst,
		RedditUserAgent:    cfg.RedditUserAgent,
		Yandex:             search.YandexConfig{APIKey: cfg.YandexAPIKey, FolderID: cfg.YandexFolderID, MonthlyLimit: cfg.YandexMonthlyLimit},
		Retry:              fetch.DefaultRetryConfig,
		Metrics:            reg,
		DDGLimiter:         ddgLimiter,
		StartpageLimiter:   startpageLimiter,
		BraveLimiter:       braveLimiter,
		RedditLimiter:      redditLimiter,
		BingLimiter:        bingLimiter,
		PerSourceTimeout:   cfg.SearchPerSourceTimeout,
		EarlyReturnAt:      cfg.SearchEarlyReturnAt,
		// Singleton pacer (initialized in Init). Spacing is per-engine-key so
		// distinct engines in the parallel fan-out run concurrently; only
		// repeated hits to the same engine within a burst are held back.
		Pacer: scraperPacer,
	}

	// Captcha-escalation tier (Phase 4, go-engine v1.43.0). DORMANT by default.
	// With OX_BROWSER_ESCALATE=false (default) or OX_BROWSER_URL unset, all
	// Ox* fields stay nil/zero → SearchDirect is byte-identical to pre-v1.43.0
	// behaviour.
	// When OX_BROWSER_ESCALATE=true and OX_BROWSER_URL is configured: captcha'd
	// engines are re-fetched via ox-browser stealth HTTP client (/fetch), which
	// uses a patched TLS client with anti-CF bypass — faster and more reliable
	// than renderer Chrome /render for SERP scraping.
	// Kill-switch: set OX_BROWSER_ESCALATE=false and restart go-search.
	//
	// All three GET-fetchable engines are escalated: ddg, brave, bing.
	// ox-browser /fetch defeats Cloudflare/Bing captcha and DDG anti-bot checks
	// via TLS fingerprint patching, without spawning a Chrome instance.
	if cfg.OxBrowserEscalate && cfg.OxBrowserURL != "" {
		dcfg.OxBrowserFetch = fetchWithOxBrowser
		dcfg.OxEscalate = []string{"ddg", "brave", "bing"}
		dcfg.OxConcurrency = cfg.OxBrowserConcurrency
		oxTimeout := cfg.OxFetchTimeoutSecs
		if oxTimeout <= 0 {
			oxTimeout = 8 // defensive default; ox-browser /fetch is faster than Chrome render
		}
		dcfg.OxRenderDeadline = time.Duration(oxTimeout) * time.Second
		dcfg.BlockCache = oxBlockCache
	}

	return dcfg
}
