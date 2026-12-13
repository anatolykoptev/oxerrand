package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	stealth "github.com/anatolykoptev/go-stealth"
	"github.com/anatolykoptev/go-stealth/proxypool"
	threads "github.com/anatolykoptev/go-threads"
	"github.com/anatolykoptev/go-twitter/social"

	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-kit/env"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// --- Config: env vars, defaults, engine init ---

const (
	// Per-domain ox-fetch breaker defaults. The rate-limit cooldown is
	// deliberately 6x the transport one: an engine refusing us must be left
	// alone, a merely slow service must not be.
	defaultOxFetchCircuitThreshold     = 5
	defaultOxFetchCircuitOpenSecs      = 30
	defaultOxFetchCircuitTransOpenSecs = 5
	// Direct-engine breaker: 3 consecutive failed calls trip it (flaky-but-alive
	// engines in prod never fail more than twice in a row; dead ones fail 7+),
	// then a fixed 60 s cooldown before one probe call.
	defaultDirectBreakerThreshold = 3
	defaultDirectBreakerOpenSecs  = 60
	// defaultCrossEncoderQualityFloor drops rerank hits scoring below it.
	defaultCrossEncoderQualityFloor = 0.1
	// defaultCrossEncoderTimeoutMs bounds one CE call; 24 snippet docs at p95
	// need ~5.6 s, so 4000 would clip them.
	defaultCrossEncoderTimeoutMs = 8000
	// defaultCrossEncoderSnippetPool is the snippet-stage CE pool (see
	// engine.defaultCESnippetPool); clamped to the server cap at use.
	defaultCrossEncoderSnippetPool = 24
	// defaultEmbedMaxInflightTexts mirrors engine.defaultEmbedMaxInflightTexts.
	defaultEmbedMaxInflightTexts = 64
	// defaultYandexMonthlyLimit is the free-tier request ceiling.
	defaultYandexMonthlyLimit = 20000

	// Engine config defaults.
	defaultLLMTemperature = 0.1
	defaultLLMMaxTokens   = 16384
	defaultLLMTimeout     = 15 * time.Second
	// jeffDefaultTimeout bounds the aspect-score call inside the iterate
	// budget window — long enough for ARM ONNX inference, short enough that
	// a slow jeff never pushes the second collect past the deadline guard.
	jeffDefaultTimeout     = 3 * time.Second
	defaultMaxFetchURLs    = 8
	defaultMaxContentChars = 6000
	defaultCacheCleanupSec = 300 // seconds
	defaultCacheTTLMin     = 15  // minutes
)

var (
	mcpPort = env.Str("MCP_PORT", "8899")
	// mcpHost / promHost: listener bind hosts; empty = all interfaces (the
	// container default). A local run sets 127.0.0.1 and REQUIRE_LOOPBACK=true,
	// which refuses to start on any non-loopback bind.
	mcpHost         = env.Str("MCP_HOST", "")
	promHost        = env.Str("PROM_HOST", "")
	requireLoopback = env.Bool("REQUIRE_LOOPBACK", false)
	// Regional verticals stay a JSON data file until the DB migration in #422 lands.
	regionalVerticalsPath = configuredVerticalsPath()
	githubSearchRepos     = env.List("GITHUB_SEARCH_REPOS", "anthropics/knowledge-work-plugins,anthropics/claude-code")
	directDDG             = env.Bool("DIRECT_DDG", false)
	directStartpage       = env.Bool("DIRECT_STARTPAGE", false)
	directBrave           = env.Bool("DIRECT_BRAVE", false)
	directReddit          = env.Bool("DIRECT_REDDIT", false)
	directBing            = env.Bool("DIRECT_BING", true)
	directYep             = env.Bool("DIRECT_YEP", true)
	directYahoo           = env.Bool("DIRECT_YAHOO", true)
	directKeenable        = env.Bool("DIRECT_KEENABLE", true)
	directBraveAPI        = env.Bool("DIRECT_BRAVE_API", false)
	directWikipedia       = env.Bool("DIRECT_WIKIPEDIA", false)
	directMarginalia      = env.Bool("DIRECT_MARGINALIA", false)
	// directMojeek is an optional manual override; Mojeek normally auto-enables
	// from the residential-proxy marker below (resolveMojeekEnabled). Left here
	// so an operator can force-disable Mojeek even with residential active, but
	// it is NOT required to turn Mojeek on — that coupling is the proxy tier.
	directMojeek = env.Bool("DIRECT_MOJEEK", true)

	// oxBrowserEscalate activates the post-fan-out captcha-escalation tier.
	// Default false (dormant). Set OX_BROWSER_ESCALATE=true to enable.
	// Kill-switch: flip back to false and restart go-search.
	oxBrowserEscalate = env.Bool("OX_BROWSER_ESCALATE", false)
	// oxBrowserConcurrency caps concurrent ox-browser /fetch calls per SearchDirect
	// invocation. Default 2. Trades scraper-revival against renderer crawl headroom.
	oxBrowserConcurrency = env.Int("OX_BROWSER_CONCURRENCY", 2)
	// oxFetchTimeoutSecs is the per-engine timeout for ox-browser /fetch during
	// ox-escalation. ox-browser /fetch is a patched TLS HTTP client — faster than
	// Chrome render. Default 8s. Set OX_FETCH_TIMEOUT_SECS to override.
	oxFetchTimeoutSecs = env.Int("OX_FETCH_TIMEOUT_SECS", 8)
	// oxFetchCircuitThreshold / OpenSecs were documented but previously unwired;
	// they are now honoured by the per-domain go-kit/breaker. TransOpenSecs is the
	// short cooldown for transport (timeout) failures, distinct from the long
	// rate-limit cooldown.
	oxFetchCircuitThreshold     = env.Int("OX_FETCH_CIRCUIT_THRESHOLD", defaultOxFetchCircuitThreshold)
	oxFetchCircuitOpenSecs      = env.Int("OX_FETCH_CIRCUIT_OPEN_SECS", defaultOxFetchCircuitOpenSecs)
	oxFetchCircuitTransOpenSecs = env.Int("OX_FETCH_CIRCUIT_TRANS_OPEN_SECS", defaultOxFetchCircuitTransOpenSecs)
	// Per-domain human-like pacing for ox-browser outbound calls. Default paces
	// Brave at 8-15s (field-measured: Brave 429s in ~130ms on our egress; HTML
	// scraping needs 8-15s with jitter). CSV "domain=minMs:jitterMs,...".
	oxFetchPaceDomains         = parseOxFetchPaceDomains(env.Str("OX_FETCH_PACE_DOMAINS", "search.brave.com=8000:7000"))
	oxFetchPaceDefaultMinMs    = env.Int("OX_FETCH_PACE_DEFAULT_MIN_MS", 0)
	oxFetchPaceDefaultJitterMs = env.Int("OX_FETCH_PACE_DEFAULT_JITTER_MS", 0)
	// webshareResidential declares that the configured Webshare proxy is a
	// RESIDENTIAL plan (not datacenter). Mojeek blocks our datacenter egress IP
	// at the network level, and a datacenter proxy shares the same DC reputation
	// class, so only a residential exit IP unblocks Mojeek. This marker is the
	// single coupling key: residential webshare configured + active ⇒ Mojeek on,
	// routed through the proxy. Set WEBSHARE_PROXY_RESIDENTIAL=true when the
	// residential plan is live.
	webshareResidential = env.Bool("WEBSHARE_PROXY_RESIDENTIAL", false)
	// fetchDirectFirst controls the tiered direct-first fallback strategy (go-engine v1.12+).
	// "auto"  = direct-first with proxy fallback on anti-bot signals (default, saves Webshare bandwidth).
	// "proxy" = legacy proxy-first behavior (regression rollback).
	// "direct" = direct-only, no proxy pool initialized (Webshare disabled entirely).
	// "off"   = disable Webshare pool without affecting fetch strategy (equivalent to not setting WEBSHARE_* vars).
	fetchDirectFirst = env.Str("FETCH_DIRECT_FIRST", "auto")

	// REST bridge auth (#238): per-consumer bearer tokens with optional
	// per-tool allowlists. Soft-rollout: missing token admits + counts;
	// wrong token rejects. See rest_auth.go for the behavior matrix.
	// REST_CONSUMERS JSON: {"scoped-client":{"token":"t","tools":["raw_web_search"]}}
	// REST_AUTH_MODE: soft (default) | required | off
	restConsumersJSON = env.Str("REST_CONSUMERS", "")
	restAuthMode      = env.Str("REST_AUTH_MODE", restAuthSoft)

	// MCP endpoint auth (#423): the SAME REST_CONSUMERS tokens and tool
	// allowlists gate /mcp. Separate mode switch so the rollout is its own
	// step: off (default, today's behaviour) | soft (log + count a missing or
	// invalid token, admit) | enforce (401). See mcp_auth.go.
	mcpAuthMode = env.Str("MCP_AUTH_MODE", mcpAuthOff)
)

func configuredVerticalsPath() string {
	return env.Str("REGIONAL_VERTICALS_PATH", "")
}

// initEngine reads env vars and initializes the engine package.
// ctx controls the lifetime of background goroutines (e.g., cache cleanup).
func initEngine(ctx context.Context) engine.Config {
	rotatingCreds := engine.ReadWebshareRotatingCredentials()
	if rotatingCreds.Password != "" && !rotatingCreds.Complete() {
		slog.Warn("webshare rotating proxy credentials incomplete", slog.Any("error", errors.New("WEBSHARE_PROXY_USERNAME is required when WEBSHARE_PROXY_PASSWORD is set")))
	}

	// Initialize proxy pool from Webshare rotating gateway (zero network calls).
	// Prefer WEBSHARE_PROXY_PASSWORD (rotating mode) over WEBSHARE_API_KEY (API fetch).
	// Skipped entirely when FETCH_DIRECT_FIRST=direct (direct-only, no proxy budget)
	// or FETCH_DIRECT_FIRST=off (operator explicitly disables Webshare).
	directFirst, initPool := resolveFetchMode(fetchDirectFirst)

	pp := initProxyPool(initPool)

	// Initialize Cloudflare challenge solver (optional).
	// Prefer OxBrowserSolver when OX_BROWSER_URL is set; fall back to Byparr.
	cfSolver := newCFSolver(env.Str("OX_BROWSER_URL", ""), env.Str("BYPARR_URL", ""))

	socialClient := initSocialClient()

	threadsClient := initThreadsClient()

	c := engine.Config{
		SearxngURL:                env.Str("SEARXNG_URL", ""),
		LLMAPIKey:                 env.Str("LLM_API_KEY", ""),
		LLMAPIKeyFallbacks:        env.List("LLM_API_KEY_FALLBACKS", ""),
		LLMAPIBase:                env.Str("LLM_API_BASE", "https://generativelanguage.googleapis.com/v1beta/openai"),
		LLMProxyURLs:              env.List("LLM_PROXY_URLS", ""),
		LLMProxyKeys:              env.List("LLM_PROXY_KEYS", ""),
		LLMModel:                  env.Str("LLM_MODEL", "gemini-3.1-flash-lite-preview"),
		LLMModelFallbacks:         sanitizeModelNames(env.List("LLM_MODEL_FALLBACK", "")),
		LLMTimeout:                env.Duration("LLM_TIMEOUT", defaultLLMTimeout),
		LLMTemperature:            env.Float("LLM_TEMPERATURE", defaultLLMTemperature),
		LLMMaxTokens:              env.Int("LLM_MAX_TOKENS", defaultLLMMaxTokens),
		ResearchDisableLLM:        env.Bool("RESEARCH_DISABLE_LLM", false),
		MaxFetchURLs:              env.Int("MAX_FETCH_URLS", defaultMaxFetchURLs),
		MaxContentChars:           env.Int("MAX_CONTENT_CHARS", defaultMaxContentChars),
		FetchTimeout:              env.Duration("FETCH_TIMEOUT", 10*time.Second),
		GithubToken:               env.Str("GITHUB_TOKEN", ""),
		GitLabToken:               env.Str("GITLAB_TOKEN", ""),
		GithubSearchRepos:         githubSearchRepos,
		Context7APIKey:            env.Str("CONTEXT7_API_KEY", ""),
		HuggingFaceToken:          env.Str("HF_TOKEN", ""),
		AmadeusAPIKey:             env.Str("AMADEUS_API_KEY", ""),
		AmadeusAPISecret:          env.Str("AMADEUS_API_SECRET", ""),
		YouTubeAPIKey:             env.Str("YOUTUBE_API_KEY", ""),
		YouTubeAPIKeyFallback:     env.Str("YOUTUBE_API_KEY_FALLBACK", ""),
		YouTubeTranscriptsEnabled: env.Bool("YOUTUBE_TRANSCRIPTS_ENABLED", false),
		YouTubeSearchDailyLimit:   env.Int("YT_SEARCH_DAILY_CAP", 90),
		CacheMaxEntries:           env.Int("CACHE_MAX_ENTRIES", 1000),
		CacheCleanupInterval:      env.Duration("CACHE_CLEANUP_INTERVAL", defaultCacheCleanupSec*time.Second),
		ProxyPool:                 pp,
		CookieProvider:            cfSolver,
		ByparrURL:                 env.Str("BYPARR_URL", ""),
		OxBrowserURL:              env.Str("OX_BROWSER_URL", ""),
		DirectDDG:                 directDDG,
		DirectStartpage:           directStartpage,
		DirectBrave:               directBrave,
		DirectReddit:              directReddit,
		DirectBing:                directBing, // Bing direct rate-limits on our DC-IP → fails → escalates to browser rendering (like brave, no proxy needed). runOxBing renders bing.com/search (proven: 200, 617ms, 10 b_algo).
		DirectYep:                 directYep,
		DirectYahoo:               directYahoo,
		DirectKeenable:            directKeenable,
		DirectWikipedia:           directWikipedia,
		DirectMarginalia:          directMarginalia,
		MarginaliaAPIKey:          env.Str("MARGINALIA_API_KEY", ""),
		MarginaliaDailyBudget:     engine.ClampMarginaliaDailyBudget(env.Int("MARGINALIA_DAILY_BUDGET", search.DefaultMarginaliaDailyBudget)),
		// Mojeek auto-gate: enabled only when a residential webshare proxy is
		// configured (pp != nil) AND declared residential. A datacenter-only
		// proxy keeps Mojeek OFF (same DC reputation class → still blocked).
		// directMojeek lets an operator force-disable even with residential up.
		DirectMojeek:                directMojeek && resolveMojeekEnabled(pp != nil, webshareResidential),
		DirectFallbackBrowser:       env.Bool("DIRECT_FALLBACK_BROWSER", true),
		FetchDirectFirst:            directFirst,
		EmbedCircuitEnabled:         env.Bool("EMBED_CIRCUIT_ENABLED", true),
		CrossEncoderCircuitEnabled:  env.Bool("CROSS_ENCODER_CIRCUIT_ENABLED", true),
		OxFetchCircuitEnabled:       env.Bool("OX_FETCH_CIRCUIT_ENABLED", true),
		OxFetchCircuitThreshold:     oxFetchCircuitThreshold,
		OxFetchCircuitOpenSecs:      oxFetchCircuitOpenSecs,
		OxFetchCircuitTransOpenSecs: oxFetchCircuitTransOpenSecs,
		OxFetchPaceDomains:          oxFetchPaceDomains,
		OxFetchPaceDefaultMinMs:     oxFetchPaceDefaultMinMs,
		OxFetchPaceDefaultJitterMs:  oxFetchPaceDefaultJitterMs,
		CrossEncoderQualityFloor:    float32(env.Float("CROSS_ENCODER_QUALITY_FLOOR", defaultCrossEncoderQualityFloor)),
		YandexAPIKey:                env.Str("YANDEX_SEARCH_API_KEY", ""),
		YandexFolderID:              env.Str("YANDEX_SEARCH_FOLDER_ID", ""),
		YandexMonthlyLimit:          env.Int("YANDEX_MONTHLY_LIMIT", defaultYandexMonthlyLimit),
		SocialClient:                socialClient,
		Threads:                     threadsClient,
		// Reddit thread archive for web_url_read. Dormant when empty.
		RedditArchiveURL: env.Str("REDDIT_ARCHIVE_URL", ""),
		// Reddit OAuth credentials (Phase 4). Dormant when empty.
		// Operator must set all three to activate: REDDIT_CLIENT_ID,
		// REDDIT_CLIENT_SECRET, REDDIT_USER_AGENT (format: "platform:app:vX.Y (by /u/<acct>)").
		// REDDIT_OAUTH_ACCOUNT is optional (used for log context only).
		RedditClientID:         env.Str("REDDIT_CLIENT_ID", ""),
		RedditClientSecret:     env.Str("REDDIT_CLIENT_SECRET", ""),
		RedditUserAgent:        env.Str("REDDIT_USER_AGENT", ""),
		RedditOAuthAccount:     env.Str("REDDIT_OAUTH_ACCOUNT", ""),
		EmbedURL:               env.Str("EMBED_URL", ""),
		EmbedModel:             env.Str("EMBED_MODEL", "multilingual-e5-large"),
		BudgetMode:             env.Str("LLM_BUDGET_MODE", ""),
		BraveAPIKey:            env.Str("BRAVE_API_KEY", ""),
		BraveMonthlyLimit:      env.Int("BRAVE_MONTHLY_LIMIT", 1500),
		BraveEscalateThreshold: env.Int("BRAVE_ESCALATE_THRESHOLD", 3),
		DirectBraveAPI:         directBraveAPI && env.Str("BRAVE_API_KEY", "") != "",
		SearchPerSourceTimeout: env.Duration("SEARCH_PER_SOURCE_TIMEOUT", 0),
		SearchEarlyReturnAt:    env.Int("SEARCH_EARLY_RETURN_AT", 0),
		// Per-engine circuit breaker for the direct scrapers (0 threshold = off).
		DirectBreakerThreshold: env.Int("DIRECT_BREAKER_THRESHOLD", defaultDirectBreakerThreshold),
		DirectBreakerOpenSecs:  env.Int("DIRECT_BREAKER_OPEN_SECS", defaultDirectBreakerOpenSecs),
		OxBrowserEscalate:      oxBrowserEscalate,
		OxBrowserConcurrency:   oxBrowserConcurrency,
		OxFetchTimeoutSecs:     oxFetchTimeoutSecs,
		// Empty (default) disables render escalation. Point it at an external renderer
		// /api/v1/render endpoint reachable from this host to enable it.
		GoWowaRenderURL: env.Str("GO_WOWA_RENDER_URL", ""),
		// renderer requires X-Internal-Secret on every route but /health.
		GoWowaInternalSecret: env.Str("INTERNAL_SERVICE_SECRET", ""),
		// Lower default 8s (was 20s) for fail-fast escalation: a hung DDG render
		// (DDG anti-bot ~20s stall) now aborts at ~8s on the renderer side.
		// HTTP client deadline = GoWowaRenderTimeoutSecs+4s (see renderHTTPTimeout).
		GoWowaRenderTimeoutSecs: env.Int("GO_WOWA_RENDER_TIMEOUT_SECS", 8),

		// Jeff (gliformer) aspect scoring for the deep iterate pass. Disabled
		// when JEFF_URL is empty — iterate falls back to deterministic df order.
		JeffURL:       env.Str("JEFF_URL", ""),
		JeffAPIKey:    env.Str("JEFF_API_KEY", ""),
		JeffModel:     env.Str("JEFF_MODEL", "gliformer-large-v1"),
		JeffTimeout:   env.Duration("JEFF_TIMEOUT", jeffDefaultTimeout),
		StopwordsPath: env.Str("ITERATE_STOPWORDS_PATH", "/app/configs/iterate-stopwords.json"),
		// Retrieval furniture-detector word lists (engagement counters,
		// wiki banners, attr names, template/reference headings).
		FurnitureVocabPath: env.Str("FURNITURE_VOCAB_PATH", "/app/configs/furniture-vocab.json"),
		// Passage-level CE is the default; RESEARCH_PASSAGE_CE=false reverts
		// to whole-document fulltext scoring if regressions appear.
		ResearchPassageCE: env.Bool("RESEARCH_PASSAGE_CE", true),

		CrossEncoderURL:                    env.Str("CROSS_ENCODER_URL", ""),
		CrossEncoderModel:                  env.Str("CROSS_ENCODER_MODEL", "gte-multi-rerank"),
		CrossEncoderTimeoutMs:              env.Int("CROSS_ENCODER_TIMEOUT_MS", defaultCrossEncoderTimeoutMs),
		CrossEncoderMaxDocs:                env.Int("CROSS_ENCODER_MAX_DOCS", 20),
		CrossEncoderSnippetPool:            env.Int("CROSS_ENCODER_SNIPPET_POOL", defaultCrossEncoderSnippetPool),
		EmbedMaxInflightTexts:              env.Int("EMBED_MAX_INFLIGHT_TEXTS", defaultEmbedMaxInflightTexts),
		CrossEncoderServerMaxDocs:          env.Int("CROSS_ENCODER_SERVER_MAX_DOCS", engine.DefaultCEServerMaxDocs),
		CrossEncoderMaxCharsPerDocSnippet:  env.Int("CROSS_ENCODER_MAX_CHARS_PER_DOC_SNIPPET", 400),
		CrossEncoderMaxCharsPerDocFulltext: env.Int("CROSS_ENCODER_MAX_CHARS_PER_DOC_FULLTEXT", 2000),
		CrossEncoderEnabled:                env.Bool("CROSS_ENCODER_ENABLED", true),

		CETierConfidentMin: float32(env.Float("CE_TIER_CONFIDENT_MIN", 0.50)),
		CETierStandardMin:  float32(env.Float("CE_TIER_STANDARD_MIN", 0.30)),
		CESkipThreshold:    float32(env.Float("CE_SKIP_THRESHOLD", 0.50)),
		CEDeepFetchMin:     float32(env.Float("CE_DEEP_FETCH_MIN", 0.20)),
		CEDropCosineGate:   env.Bool("CE_DROP_COSINE_GATE", false),
		CEOffTopicMin:      resolveCEOffTopicMin(),

		CEDeepTopN: env.Int("CE_DEEP_TOP_N", 0),

		// Default blacklist: non-informational media/social domains. Env
		// RESEARCH_DOMAIN_BLACKLIST overrides as comma-separated list; set
		// to "" (empty) to disable filtering entirely.
		ResearchDomainBlacklist: splitCSV(env.Str("RESEARCH_DOMAIN_BLACKLIST",
			"imdb.com,instagram.com,tiktok.com,pinterest.com,facebook.com,x.com,twitter.com,youtube.com")),

		// Default raw-search blacklist: adult/NSFW and other unsafe domains.
		// Env RAW_SEARCH_DOMAIN_BLACKLIST overrides as comma-separated list; set
		// to "" (empty) to disable filtering entirely. Operators can also append
		// a large list from RAW_SEARCH_DOMAIN_BLACKLIST_FILE or RAW_SEARCH_DOMAIN_BLACKLIST_URL.
		// This is a starter list; operators should tune it for their corpus.
		RawSearchDomainBlacklist: splitCSV(env.Str("RAW_SEARCH_DOMAIN_BLACKLIST",
			"onlyfans.com,pornhub.com,pornhub.xxx,pornhubpremium.com,phncdn.com,xvideos.com,xhamster.com,redtube.com,youporn.com,tube8.com,spankbang.com,chaturbate.com,livejasmin.com,stripchat.com,camsoda.com,bongacams.com,myfreecams.com,manyvids.com,clips4sale.com,fetlife.com,kink.com,brazzers.com,naughtyamerica.com,realitykings.com,bangbros.com,mofos.com,teamskeet.com,fakehub.com,publicagent.com,castingcouch-x.com,fapforher.com,viralxxxporn.com,leakgallery.com,notfans.com,erothots.co,fans-here.com,fansly.com,justfor.fans,fetish.tube,tube.video,porn.com,pornhat.com,ixxx.com,theporndude.com,theporndude.vip,mrporngeek.com")),

		// Keyword blacklist for raw-search domains. Catches brand variants on
		// alternate TLDs/subdomains (e.g. "pornhub" matches pornhub.run,
		// en-pornhub.com, pornhubpremium.com). Set via env
		// RAW_SEARCH_DOMAIN_KEYWORD_BLACKLIST; empty to disable.
		RawSearchDomainKeywordBlacklist: splitCSV(env.Str("RAW_SEARCH_DOMAIN_KEYWORD_BLACKLIST",
			"pornhub,phncdn")),

		// Cosine gate thresholds. Defaults calibrated for multilingual-e5-large
		// distribution where real top scores sit in 0.3-0.6 (not 0.7-0.9 as the
		// MemDB port assumed). Override if you change the embedder.
		CosineSkipThreshold:    float32(env.Float("COSINE_SKIP_THRESHOLD", 0.60)),
		CosineTierConfidentMin: float32(env.Float("COSINE_TIER_CONFIDENT_MIN", 0.50)),
		CosineTierStandardMin:  float32(env.Float("COSINE_TIER_STANDARD_MIN", 0.25)),
		CosineDeepFetchMin:     float32(env.Float("COSINE_DEEP_FETCH_MIN", 0.15)),
		// Relevance floor on CE-reranked Score (real signal on e5+gte stack).
		// Defaults: require positive CE — catches garbage queries whose best
		// CE score is negative. Lower MinTopScore = more lenient.
		MinTopScore:       float32(env.Float("MIN_TOP_SCORE", 0)),
		RequirePositiveCE: env.Bool("REQUIRE_POSITIVE_CE", true),
	}

	// Optionally append a large external blocklist from a file or URL. This is
	// kept after the Config struct so the starter CSV list and the env override
	// still work out of the box.
	c.RawSearchDomainBlacklist = loadRawSearchDomainBlacklist(ctx,
		c.RawSearchDomainBlacklist,
		env.Str("RAW_SEARCH_DOMAIN_BLACKLIST_FILE", ""),
		env.Str("RAW_SEARCH_DOMAIN_BLACKLIST_URL", ""),
	)

	engine.Init(c)

	// Initialize 2-tier cache (L1 memory + L2 Redis)
	cacheTTL := env.Duration("CACHE_TTL", defaultCacheTTLMin*time.Minute)
	engine.InitCache(ctx, env.Str("REDIS_URL", ""), cacheTTL, c.CacheMaxEntries, c.CacheCleanupInterval)
	// Initialize Redis spend-cap for Brave API, YouTube Data API search-cap and the
	// Marginalia daily budget. All caps share braveAPIRedisClient (same Redis db8).
	// InitBraveAPIRedis is safe to call with empty REDIS_URL (logs and leaves client nil → fail-closed).
	if needsSpendCapRedis(c) {
		engine.InitBraveAPIRedis(env.Str("REDIS_URL", ""))
	}

	// Persistent research library (issue #268): encrypted chunk store in the
	// shared Redis. Requires LIBRARY_ENC_KEY (base64, 32 bytes) — fail-closed:
	// no valid key → feature silently off, research unaffected.
	engine.InitLibrary(env.Str("REDIS_URL", ""), env.Str("LIBRARY_ENC_KEY", ""))

	return c
}

// initProxyPool builds the Webshare proxy pool (rotating gateway preferred over
// the API pool); nil when disabled or not configured.
func initProxyPool(initPool bool) proxypool.ProxyPool {
	if !initPool {
		return nil
	}
	if rotatingCreds := engine.ReadWebshareRotatingCredentials(); rotatingCreds.Complete() {
		ws, err := proxypool.NewWebshareRotating(rotatingCreds.Username, rotatingCreds.Password, "US")
		if err != nil {
			slog.Warn("proxy pool init failed", slog.Any("error", err))
			return nil
		}
		return ws
	}
	if apiKey := env.Str("WEBSHARE_API_KEY", ""); apiKey != "" {
		return newWebshareAPIPoolFn(apiKey)
	}
	return nil
}

var newWebshareAPIPoolFn = newWebshareAPIPool

// newWebshareAPIPool is the fallback API-based pool (may timeout with
// residential proxies); nil on error or after 30s.
func newWebshareAPIPool(apiKey string) proxypool.ProxyPool {
	type wsResult struct {
		pool *proxypool.Webshare
		err  error
	}
	ch := make(chan wsResult, 1)
	go func() {
		ws, err := proxypool.NewWebshare(apiKey)
		ch <- wsResult{ws, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			slog.Warn("proxy pool init failed, running without proxy", slog.Any("error", r.err))
			return nil
		}
		return r.pool
	case <-time.After(30 * time.Second):
		slog.Warn("proxy pool init timed out after 30s, running without proxy")
		return nil
	}
}

// initSocialClient builds the account service client for Twitter search (optional).
func initSocialClient() *social.Client {
	var socialClient *social.Client
	if socialURL := env.Str("GO_SOCIAL_URL", ""); socialURL != "" {
		socialToken := env.Str("GO_SOCIAL_TOKEN", "")
		socialClient = social.NewClient(socialURL, socialToken, "go-search")
		slog.Info("account service client initialized", slog.String("url", socialURL))
	}
	return socialClient
}

// initThreadsClient builds the go-threads client for the threads tool (optional).
func initThreadsClient() *threads.Client {
	// go-threads client for the threads tool (optional). Own renderer session name:
	// Use a separate tab for each client.
	var threadsClient *threads.Client
	if wowaURL := env.Str("THREADS_WOWA_URL", ""); wowaURL != "" {
		if u, err := url.Parse(wowaURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			err := errors.New("THREADS_WOWA_URL: must be an absolute http(s) URL")
			slog.Error("threads client disabled", slog.Any("error", err))
			threadsInitErr = err
		} else {
			tc, err := threads.NewClient(threads.Config{
				WowaURL:        wowaURL,
				Session:        env.Str("THREADS_CDP_SESSION", "go-search-threads"),
				SessionPool:    env.Int("THREADS_CDP_SESSION_POOL", 2),
				InternalSecret: env.Str("INTERNAL_SERVICE_SECRET", ""),
				// Used only for anonymous Threads fetches, which go-threads sends through
				// this proxy in a disposable renderer "proxy" context. No proxy context holds
				// the Meta login: logged-in calls stay on the default browser profile.
				Proxy: env.Str("THREADS_CDP_PROXY", ""),
				// Bounds only the stealth fallback path (inert under WowaURL, which
				// this config always sets): the wowa transport has a fixed 60s
				// per-interact timeout. Keep for when go-threads honors it there.
				Timeout: 30,
			})
			if err != nil {
				slog.Error("threads client disabled", slog.Any("error", err))
				threadsInitErr = err
			} else {
				threadsClient = tc
				slog.Info("threads client initialized", slog.String("wowa", wowaURL))
			}
		}
	}
	return threadsClient
}

// newCFSolver picks the Cloudflare challenge solver: ox-browser when oxURL is
// set, else Byparr, else nil. The ox-browser solver authenticates itself with
// INTERNAL_SERVICE_SECRET (go-stealth >= v1.23.0, go-kit svcauth, scoped to
// oxURL); it is built without ProxyFn, so the secret is never sent through an
// external proxy. INTERNAL_SERVICE_SECRET is read at construction time.
func newCFSolver(oxURL, byparrURL string) stealth.CookieProvider {
	if oxURL != "" {
		slog.Info("CF solver enabled (ox-browser)", slog.String("url", oxURL))
		return stealth.NewOxBrowserSolver(stealth.OxBrowserSolverConfig{BaseURL: oxURL})
	}
	if byparrURL != "" {
		slog.Info("CF solver enabled (byparr)", slog.String("url", byparrURL))
		return stealth.NewByparrSolver(stealth.ByparrConfig{BaseURL: byparrURL})
	}
	return nil
}

// resolveMojeekEnabled reports whether Mojeek should be enabled. Mojeek is
// enabled iff a residential Webshare proxy is configured AND active.
//
// Mojeek blocks our datacenter egress IP at the network level (lighttpd 403
// "automated queries", served before TLS/headers). A datacenter Webshare proxy
// shares the same DC reputation class, so it does NOT unblock Mojeek — only a
// residential exit IP works. proxyConfigured is pp != nil (a live pool);
// residential is the WEBSHARE_PROXY_RESIDENTIAL marker. Both must hold.
// defaultCEOffTopicMin is the CE_OFFTOPIC_MIN default. It equals the hard floor
// CE_DEEP_FETCH_MIN (0.20), so the soft off-topic floor is off unless an
// operator sets CE_OFFTOPIC_MIN explicitly.
//
// Calibration (PR #383): 296 live passage-CE page scorings (three cmd/eval
// runs, 20 cases): min 0.035, p10 0.25, p25 0.38, p50 0.63. Pages kept between
// the old 0.20 floor and 0.33 were almost all dictionary / ESL / unrelated-
// commerce junk for technical queries (thefreedictionary, dictionary.com,
// wiktionary, merriam-webster, webmd, calculatorsoup, parts.cat.com,
// s3.amazonaws.com), so 0.35 (just under p25) was shipped as the default.
//
// Post-#383 measurement reversed that: three cache-free eval runs scored point
// coverage 0.517 / 0.483 / 0.583 (mean 0.528) against 0.583 / 0.55 (mean 0.567)
// for the two cache-free runs before it, and in prod logs the largest group of
// pages dropped at CE 0.20-0.35 was en.wikipedia.org / en.m.wikipedia.org (~26
// drops in 3 h). Passage-CE runs low on Wikipedia, so the floor removed good
// sources instead of the junk it was calibrated on.
const defaultCEOffTopicMin = 0.20

// resolveCEOffTopicMin reads CE_OFFTOPIC_MIN (extractive off-topic floor).
// CE scores lie in [0,1], so a value outside the range is clamped to it as a
// sanity guard only — a floor above 1 would empty the answer pool; below 0 the
// clamp never matters in practice because the engine raises a soft floor below
// the hard floor to CE_DEEP_FETCH_MIN (0.20). An unparseable value or NaN
// falls back to the default.
func resolveCEOffTopicMin() float32 {
	v, err := env.FloatE("CE_OFFTOPIC_MIN", defaultCEOffTopicMin)
	if err != nil {
		slog.Warn("CE_OFFTOPIC_MIN unparseable, falling back to default",
			slog.String("value", os.Getenv("CE_OFFTOPIC_MIN")), slog.Float64("default", defaultCEOffTopicMin))
	}
	if math.IsNaN(v) {
		slog.Warn("CE_OFFTOPIC_MIN is NaN, falling back to default", slog.Float64("default", defaultCEOffTopicMin))
		return float32(defaultCEOffTopicMin)
	}
	if v < 0 {
		slog.Warn("CE_OFFTOPIC_MIN below 0, clamping to 0", slog.Float64("value", v))
		v = 0
	}
	if v > 1 {
		slog.Warn("CE_OFFTOPIC_MIN above 1, clamping to 1", slog.Float64("value", v))
		v = 1
	}
	return float32(v)
}

func resolveMojeekEnabled(proxyConfigured, residential bool) bool {
	return proxyConfigured && residential
}

// resolveFetchMode maps FETCH_DIRECT_FIRST env value to (directFirst, initPool) flags.
// Unknown values fall back to legacy proxy-first + pool init with a warning.
func resolveFetchMode(s string) (directFirst, initPool bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "auto":
		return true, true
	case "direct":
		return true, false
	case "proxy":
		return false, true
	case "off":
		return false, false
	default:
		slog.Warn("unknown FETCH_DIRECT_FIRST value, falling back to 'proxy'", slog.String("value", s))
		return false, true
	}
}

// splitCSV splits a comma-separated string into trimmed non-empty tokens.
// Returns nil for empty input so downstream "len == 0" checks disable features.
func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseOxFetchPaceDomains parses the OX_FETCH_PACE_DOMAINS CSV
// "domain=minMs:jitterMs,domain2=minMs:jitterMs,..." into a per-domain pacing
// spec map. Malformed entries (missing '=', unparseable value, negative, or
// overflowing) are skipped with a warning — the WHOLE entry is dropped, never
// a half-applied spec. Empty input → nil (no per-domain pacing; the default
// fallback applies). Effective per-domain specs are logged at startup so a
// count cannot contradict the actual state (F4: a bad value like "8s" or
// "8000ms" previously parsed to PaceSpec{0,0} silently, disabling the only
// guard value shipped enabled by default while startup logged paced_domains=1).
func parseOxFetchPaceDomains(s string) map[string]engine.PaceSpec {
	if s == "" {
		return nil
	}
	out := make(map[string]engine.PaceSpec)
	for _, entry := range strings.Split(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		eq := strings.IndexByte(entry, '=')
		if eq < 0 {
			slog.Warn("OX_FETCH_PACE_DOMAINS: skipping malformed entry (no '=')", slog.String("entry", entry))
			continue
		}
		domain := strings.TrimSpace(entry[:eq])
		rest := strings.TrimSpace(entry[eq+1:])
		if domain == "" {
			slog.Warn("OX_FETCH_PACE_DOMAINS: skipping entry with empty domain", slog.String("entry", entry))
			continue
		}
		minMs, jitMs, ok := parsePaceSpecValue(rest)
		if !ok {
			slog.Warn("OX_FETCH_PACE_DOMAINS: skipping entry with invalid pace spec",
				slog.String("entry", entry), slog.String("value", rest))
			continue
		}
		out[domain] = engine.PaceSpec{
			Min:    time.Duration(minMs) * time.Millisecond,
			Jitter: time.Duration(jitMs) * time.Millisecond,
		}
		slog.Info("OX_FETCH_PACE_DOMAINS: effective spec",
			slog.String("domain", domain),
			slog.Duration("min", time.Duration(minMs)*time.Millisecond),
			slog.Duration("jitter", time.Duration(jitMs)*time.Millisecond))
	}
	return out
}

// parsePaceSpecValue parses a pace spec value "minMs" or "minMs:jitterMs" using
// strconv.Atoi (stdlib, not a hand-rolled walker). Returns ok=false on any
// parse error, negative value, or overflow — the caller skips the whole entry.
func parsePaceSpecValue(s string) (minMs, jitMs int, ok bool) {
	if colon := strings.IndexByte(s, ':'); colon >= 0 {
		min, err1 := strconv.Atoi(strings.TrimSpace(s[:colon]))
		jit, err2 := strconv.Atoi(strings.TrimSpace(s[colon+1:]))
		if err1 != nil || err2 != nil {
			return 0, 0, false
		}
		if min < 0 || jit < 0 {
			return 0, 0, false
		}
		return min, jit, true
	}
	min, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, 0, false
	}
	if min < 0 {
		return 0, 0, false
	}
	return min, 0, true
}

// loadRawSearchDomainBlacklist appends domains from a local file and/or a URL
// to the base raw-search blacklist. Empty file/URL path = skip. Errors are
// logged and do not prevent startup, so a missing external blocklist falls
// back to the configured defaults.
func loadRawSearchDomainBlacklist(ctx context.Context, base []string, filePath, url string) []string {
	if filePath == "" && url == "" {
		return base
	}

	added := make([]string, 0, len(base))
	added = append(added, base...)

	if filePath != "" {
		data, err := os.ReadFile(filePath)
		if err != nil {
			slog.Warn("raw_search_domain_blacklist_file not readable; using base list",
				slog.String("path", filePath),
				slog.Any("error", err),
			)
		} else {
			domains := parseDomainBlocklist(data)
			slog.Info("raw_search_domain_blacklist_file loaded",
				slog.String("path", filePath),
				slog.Int("domains", len(domains)),
			)
			added = append(added, domains...)
		}
	}

	if url != "" {
		data, err := fetchDomainBlocklist(ctx, url)
		if err != nil {
			slog.Warn("raw_search_domain_blacklist_url not reachable; using base list",
				slog.String("url", url),
				slog.Any("error", err),
			)
		} else {
			domains := parseDomainBlocklist(data)
			slog.Info("raw_search_domain_blacklist_url loaded",
				slog.String("url", url),
				slog.Int("domains", len(domains)),
			)
			added = append(added, domains...)
		}
	}

	return added
}

// parseDomainBlocklist parses a blocklist file. Supported formats:
//   - one domain per line
//   - hosts-file format: "0.0.0.0 example.com" or "127.0.0.1 example.com"
//   - comments start with # or ;
//   - empty lines and whitespace are ignored
//   - leading "*." or "." wildcard markers are stripped
func parseDomainBlocklist(data []byte) []string {
	seen := make(map[string]bool)
	out := make([]string, 0)
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if line[0] == '#' || line[0] == ';' {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}

		var domain string
		if len(fields) >= 2 && net.ParseIP(fields[0]) != nil {
			// hosts-file format: IP domain
			domain = fields[1]
		} else {
			domain = fields[0]
		}

		domain = strings.TrimSpace(domain)
		domain = strings.TrimPrefix(domain, "*.")
		domain = strings.TrimPrefix(domain, ".")
		domain = strings.TrimSuffix(domain, ".")
		domain = strings.ToLower(domain)

		if domain == "" || strings.Contains(domain, "/") || strings.Contains(domain, ":") || strings.Contains(domain, " ") {
			continue
		}
		if !seen[domain] {
			seen[domain] = true
			out = append(out, domain)
		}
	}
	return out
}

// fetchDomainBlocklist downloads a blocklist from a URL with a 30s timeout.
func fetchDomainBlocklist(ctx context.Context, url string) ([]byte, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// sanitizeModelNames filters fallback model names to a conservative charset
// ([A-Za-z0-9._/-]) so they are safe to embed as a Prometheus-style label
// in the in-house metrics registry. Tokens containing disallowed chars are
// dropped with a warn-log; an injected '=' or ',' would otherwise collide
// confusingly in the /metrics map-key namespace.
func sanitizeModelNames(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, m := range in {
		if isSafeModelName(m) {
			out = append(out, m)
			continue
		}
		slog.Warn("LLM_MODEL_FALLBACK token dropped (unsafe chars)", slog.String("model", m))
	}
	return out
}

func isSafeModelName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z',
			r >= 'a' && r <= 'z',
			r >= '0' && r <= '9',
			r == '.', r == '_', r == '/', r == '-':
		default:
			return false
		}
	}
	return true
}

// needsSpendCapRedis reports whether any Redis-backed spend cap (Brave API,
// YouTube Data API search, Marginalia daily budget) is in use. All of them
// fail closed without the shared client, so a missing entry here silently
// disables the source.
func needsSpendCapRedis(c engine.Config) bool {
	return c.BraveAPIKey != "" || c.YouTubeAPIKey != "" || c.DirectMarginalia
}
