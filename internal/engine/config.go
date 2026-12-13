package engine

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/anatolykoptev/go-engine/extract"
	"github.com/anatolykoptev/go-engine/fetch"
	engllm "github.com/anatolykoptev/go-engine/llm"
	"github.com/anatolykoptev/go-engine/metrics"
	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-engine/text"
	"github.com/anatolykoptev/go-engine/websearch"
	"github.com/anatolykoptev/go-kit/embed"
	stealth "github.com/anatolykoptev/go-stealth"
	"github.com/anatolykoptev/go-stealth/proxypool"
	threads "github.com/anatolykoptev/go-threads"
	"github.com/anatolykoptev/go-twitter/social"
	"golang.org/x/time/rate"
)

// Config holds all engine configuration, injected from main.
type Config struct {
	SearxngURL         string
	LLMAPIKey          string
	LLMAPIKeyFallbacks []string
	LLMAPIBase         string
	LLMProxyURLs       []string // multi-proxy rotation: local first, remote fallback (CSV from LLM_PROXY_URLS)
	LLMProxyKeys       []string // keys matching LLMProxyURLs (CSV from LLM_PROXY_KEYS; empty = use LLMAPIKey)
	LLMModel           string
	LLMModelFallbacks  []string      // sanitized CSV-derived fallback model names ([A-Za-z0-9._/-]) tried after LLMModel before degrading to embedding-answer
	LLMTimeout         time.Duration // per-attempt LLM call deadline (default 30s). Total chain wall = (1+len(LLMModelFallbacks)) * LLMTimeout
	LLMTemperature     float64
	LLMMaxTokens       int
	// ResearchDisableLLM (env RESEARCH_DISABLE_LLM): when true, the research
	// pipeline never calls the LLM — collection runs as usual (fetch + CE
	// fulltext) and the answer is the deterministic embedding answer. The
	// consumer is a downstream LLM agent, so a server-side synthesized
	// summary only burns the per-attempt chain budget.
	ResearchDisableLLM        bool
	MaxFetchURLs              int
	MaxContentChars           int
	MaxTokenBudget            int     // per-source token budget for LLM context (0 = derive from MaxContentChars)
	CharsPerToken             float64 // bytes-per-token ratio (0 = text.DefaultCharsPerToken)
	FetchTimeout              time.Duration
	GithubToken               string
	GitLabToken               string
	GithubSearchRepos         []string
	Context7APIKey            string
	HuggingFaceToken          string
	YouTubeAPIKey             string
	YouTubeAPIKeyFallback     string
	YouTubeTranscriptsEnabled bool
	// YouTubeSearchDailyLimit caps YouTube Data API search.list calls per Pacific calendar day.
	// 0 = unlimited. Default 90: each search.list call costs 100 quota units against a 10 000-unit/day
	// budget → effective max 100 searches/day; 90 cap leaves 10 searches of headroom.
	// Bucket key uses America/Los_Angeles (Pacific) to match Google's own quota-reset boundary.
	// Controlled by YT_SEARCH_DAILY_CAP env var. When the cap is reached, SearchYouTube
	// falls back to the scrape path (searchYouTubeInitialData) transparently.
	YouTubeSearchDailyLimit int
	CacheMaxEntries         int
	CacheCleanupInterval    time.Duration
	ProxyPool               proxypool.ProxyPool    // replaces BrowserClient + HTTPClient
	CookieProvider          stealth.CookieProvider // CF challenge solver (Byparr/FlareSolverr)
	ByparrURL               string                 // Byparr fallback URL for proxy-blocked domains
	OxBrowserURL            string                 // ox-browser /fetch-smart fallback URL (empty = disabled)
	GoWowaRenderURL         string                 // renderer stealth-Chrome /api/v1/render URL for captcha-escalation (empty = disabled); set via GO_WOWA_RENDER_URL
	GoWowaInternalSecret    string                 // sent as X-Internal-Secret on every renderer call (renderer rejects unauthenticated requests); set via INTERNAL_SERVICE_SECRET
	GoWowaRenderTimeoutSecs int                    // per-render timeout_secs sent to renderer /api/v1/render; HTTP client deadline = this+4s to preserve ordering invariant (HTTP > render); default 8; set via GO_WOWA_RENDER_TIMEOUT_SECS
	DirectDDG               bool
	DirectStartpage         bool
	DirectBrave             bool
	DirectReddit            bool
	DirectBing              bool
	DirectYep               bool
	DirectYahoo             bool // Yahoo HTML scraper (search_yahoo.go); DIRECT_YAHOO, default true
	DirectKeenable          bool // Keenable keyless public API (search_keenable.go); DIRECT_KEENABLE, default true
	DirectWikipedia         bool
	DirectMarginalia        bool
	// MarginaliaAPIKey is the key path segment for api.marginalia.nu (MARGINALIA_API_KEY);
	// empty means the vendored default.
	MarginaliaAPIKey string
	// MarginaliaDailyBudget caps Marginalia queries per UTC day (MARGINALIA_DAILY_BUDGET,
	// default go-engine search.DefaultMarginaliaDailyBudget, also the ceiling: higher values are clamped by
	// ClampMarginaliaDailyBudget; non-positive falls back to the default, never unlimited). Enforced in Redis by
	// marginaliaBudget, so it survives restarts.
	MarginaliaDailyBudget int
	DirectMojeek          bool
	DirectFallbackBrowser bool // when true (default), proxy serves as fallback for direct on 402/407/5xx/net_err. Set false for direct-only (skip proxy fallback entirely)
	// FetchDirectFirst enables go-engine v1.12+ direct-first tiered fallback.
	// When true, the fetcher tries Chrome-TLS direct first and escalates to proxy
	// only on anti-bot signals (HTTP 401/403/429/503, Cloudflare/PerimeterX/DataDome
	// markers, soft-block heuristic, TLS errors). 16-domain hint list (LinkedIn, X, etc.)
	// always bypasses direct and goes proxy-first.
	// Controlled by FETCH_DIRECT_FIRST env var; set by config.go initEngine.
	FetchDirectFirst           bool
	EmbedCircuitEnabled        bool // when true, wrap embedder with go-kit/embed CircuitBreaker (5 fails → 30s open)
	CrossEncoderCircuitEnabled bool // when true, wrap CE client with go-kit/rerank CircuitBreaker (5 fails → 30s open)
	OxFetchCircuitEnabled      bool // when true, fast-fail ox-fetch after 5 consecutive fails (issue #213)
	// OxFetchCircuitThreshold is the consecutive-failure count that trips the
	// ox-browser breaker (per domain). Previously documented as
	// OX_FETCH_CIRCUIT_THRESHOLD but not wired; now honoured. Default 5.
	OxFetchCircuitThreshold int
	// OxFetchCircuitOpenSecs is the cooldown for the rate-limit breaker (upstream
	// 429/403 — the engine is refusing us). Previously documented as
	// OX_FETCH_CIRCUIT_OPEN_SECS but not wired; now honoured. Default 30.
	OxFetchCircuitOpenSecs int
	// OxFetchCircuitTransOpenSecs is the cooldown for the transport breaker
	// (timeout / network error — the service is slow). Default 5 (short, since a
	// slow service recovers faster than an engine rate-limit block).
	OxFetchCircuitTransOpenSecs int
	// OxFetchPaceDomains maps target-domain → pacing spec for human-like request
	// spacing. Default {search.brave.com: 8s min + 7s jitter → 8-15s}, matching
	// field-measured Brave 429 behaviour. Domains not in the map use the default
	// below. Set via OX_FETCH_PACE_DOMAINS (CSV "domain=minMs:jitterMs,...").
	OxFetchPaceDomains map[string]PaceSpec
	// OxFetchPaceDefaultMinMs / OxFetchPaceDefaultJitterMs are the fallback pacing
	// for domains not in OxFetchPaceDomains. Default 0/0 ⇒ unlisted domains (incl.
	// arbitrary /read pages and test hosts) are not paced.
	OxFetchPaceDefaultMinMs    int
	OxFetchPaceDefaultJitterMs int
	// CrossEncoderQualityFloor: when CE returns successfully but the top-1 score is below this threshold,
	// fall back to MathReranker (cosine on already-computed embeddings). Targets the case where CE gives
	// near-zero/negative scores on docs that are clearly relevant (cosine 0.9+) — typically on narrow
	// out-of-distribution English queries. 0 disables the quality gate. Default 0.1.
	CrossEncoderQualityFloor float32
	YandexAPIKey             string
	YandexFolderID           string
	YandexMonthlyLimit       int
	AmadeusAPIKey            string
	AmadeusAPISecret         string
	SocialClient             *social.Client  // account service Twitter account pool (nil = disabled)
	Threads                  *threads.Client // go-threads over renderer CDP (nil = threads tool disabled)
	EmbedURL                 string          // embed-server /v1/embeddings URL (empty = disabled)
	EmbedModel               string          // embedding model name (default: multilingual-e5-large)
	BudgetMode               string          // "legacy" = fixed budget, "" = adaptive tiers (default)

	// RedditArchiveURL is the base URL of an Arctic Shift-compatible public
	// Reddit archive (REDDIT_ARCHIVE_URL). Empty keeps web_url_read on the
	// ordinary page-fetch path for Reddit URLs.
	RedditArchiveURL string

	// Reddit OAuth credentials (Phase 4). Loaded by config.go (package main) from
	// REDDIT_CLIENT_ID/SECRET/USER_AGENT/OAUTH_ACCOUNT env vars. When ClientID+Secret
	// are set and UA passes validation, Init() constructs a RedditTokenManager enabling
	// Tier 1 OAuth search. Ships DORMANT — all empty by default.
	RedditClientID     string
	RedditClientSecret string
	RedditUserAgent    string // format: "platform:appname:vX.Y (by /u/<acct>)"
	RedditOAuthAccount string // optional; used for log context

	// Brave Search API (keyed JSON, last-resort escalation).
	// BraveAPIKey: subscription token (empty = disabled).
	// BraveMonthlyLimit: max API calls per calendar month (0 = unlimited).
	// BraveEscalateThreshold: escalate when merged result count < this (default 3).
	// DirectBraveAPI: enables the escalation gate (must also have non-empty BraveAPIKey).
	BraveAPIKey            string
	BraveMonthlyLimit      int
	BraveEscalateThreshold int
	DirectBraveAPI         bool

	// Fan-out timeout and early-return knobs (go-engine v1.36.0).
	// SearchPerSourceTimeout caps each source goroutine (retries included).
	// Zero means go-engine default (6s). Set via SEARCH_PER_SOURCE_TIMEOUT.
	// SearchEarlyReturnAt returns early when this many results are collected.
	// Zero means go-engine default (10). Set via SEARCH_EARLY_RETURN_AT.
	SearchPerSourceTimeout time.Duration
	SearchEarlyReturnAt    int

	// DirectBreakerThreshold is the number of consecutive failed SearchDirect
	// calls after which an engine is skipped for DirectBreakerOpenSecs. 0
	// disables the breaker. Set via DIRECT_BREAKER_THRESHOLD /
	// DIRECT_BREAKER_OPEN_SECS.
	DirectBreakerThreshold int
	DirectBreakerOpenSecs  int

	// OxBrowserEscalate activates the post-fan-out captcha-escalation tier in
	// SearchDirect. When true, engines in the code-defined allowlist {ddg, brave}
	// that return a typed *websearch.ErrRateLimited (anti-bot / captcha) are
	// re-fetched via the ox-browser stealth Chromium /fetch endpoint.
	//
	// Default false (dormant). Controlled by OX_BROWSER_ESCALATE. Kill-switch:
	// flip back to false and restart go-search. With false, all Ox* fields in
	// search.DirectConfig stay nil/zero → SearchDirect is byte-identical to
	// pre-v1.43.0 behaviour (the build output is byte-identical while the flag is off).
	OxBrowserEscalate bool

	// OxBrowserConcurrency caps concurrent ox-browser /fetch calls within a
	// single SearchDirect invocation. Default 2. Controlled by OX_BROWSER_CONCURRENCY.
	// Trades scraper-revival against renderer crawl headroom on the shared 4-core box.
	OxBrowserConcurrency int

	// OxFetchTimeoutSecs is the per-engine timeout for ox-browser /fetch calls
	// during ox-escalation. ox-browser /fetch is a patched TLS HTTP client — much
	// faster than Chrome render (renderer /render). Default 8s; set via
	// OX_FETCH_TIMEOUT_SECS. Kept separate from GoWowaRenderTimeoutSecs (which
	// is for Chrome render and defaults to 15s).
	OxFetchTimeoutSecs int

	// Cross-encoder rerank (via go-kit/rerank).
	CrossEncoderURL       string
	CrossEncoderModel     string
	CrossEncoderTimeoutMs int
	CrossEncoderMaxDocs   int
	// CrossEncoderSnippetPool is how many candidates the snippet stage hands
	// the CE in one call (CROSS_ENCODER_SNIPPET_POOL). Independent of
	// CrossEncoderMaxDocs, which keeps bounding the passage/fulltext stages.
	CrossEncoderSnippetPool int
	// EmbedMaxInflightTexts bounds snippet texts embedded concurrently across
	// all pipelines (EMBED_MAX_INFLIGHT_TEXTS, default 64).
	EmbedMaxInflightTexts int
	// CrossEncoderServerMaxDocs is the most documents the CE server accepts in
	// one /v1/rerank request (embedding server RERANK_MAX_INPUT_DOCS). 0 = 32.
	CrossEncoderServerMaxDocs          int
	CrossEncoderMaxCharsPerDocSnippet  int
	CrossEncoderMaxCharsPerDocFulltext int
	CrossEncoderEnabled                bool

	// Paired cosine/CE gate thresholds (safety-net mode). Each gate accepts a
	// result when BOTH cosine and CE scores exceed their respective threshold.
	// When CEDropCosineGate=true, only CE threshold is used.
	CETierConfidentMin float32
	CETierStandardMin  float32
	CESkipThreshold    float32
	CEDeepFetchMin     float32
	CEDropCosineGate   bool

	// CEOffTopicMin is the extractive answer's soft off-topic floor (env
	// CE_OFFTOPIC_MIN). Pages scoring below it are dropped from the answer pool
	// unless fewer than ExtractiveMinPages pages clear it; pages below
	// CEDeepFetchMin are always dropped. Separate from CEDeepFetchMin so
	// raising it does not change deep-fetch decisions elsewhere.
	CEOffTopicMin float32

	// CE deep-mode tuning. CEDeepTopN > 0 → after CE-fulltext in deep branch,
	// keep only top-N results by CE score (instead of all 12 fetched). Lets
	// CE re-ranking signal reach LLM by concentrating input. 0 = disabled.
	CEDeepTopN int

	// ResearchDomainBlacklist is a list of domain suffixes that are never
	// useful as research sources — image/video/social hosts whose content
	// is not informational text. Pre-dedup filter drops them before CE and
	// LLM ever see their URLs. Empty list = no filter.
	ResearchDomainBlacklist []string

	// RawSearchDomainBlacklist is a list of domain suffixes that are always
	// filtered from raw_web_search results. Defaults to a starter list of
	// adult/NSFW and other unsafe domains. Override via env
	// RAW_SEARCH_DOMAIN_BLACKLIST (comma-separated). Set to "" to disable.
	RawSearchDomainBlacklist []string

	// RawSearchDomainKeywordBlacklist is a list of substrings matched against
	// any host label in raw_web_search results. This catches brand-specific
	// mirrors that use alternate TLDs or subdomains (e.g. "pornhub" matches
	// pornhub.run, en-pornhub.com, pornhubpremium.com). Override via env
	// RAW_SEARCH_DOMAIN_KEYWORD_BLACKLIST (comma-separated). Set to "" to disable.
	RawSearchDomainKeywordBlacklist []string

	// ResearchDomainFilter and RawSearchDomainFilter are the compiled suffix
	// trie filters for the blacklists above. Built once in engine.Init for
	// O(host labels) matching even on 100k+ domain blocklists.
	ResearchDomainFilter  *DomainFilter
	RawSearchDomainFilter *DomainFilter

	// Cosine-side gate thresholds. Used in ScoreGate together with CE
	// thresholds. Note: on multilingual-e5-large, raw cosine is usually
	// 0.85-0.95 for almost any natural-language pair — these gates rarely
	// discriminate on their own; real signal comes from the CE pair.
	CosineSkipThreshold    float32 // top cosine ≥ → may skip LLM (high confidence)
	CosineTierConfidentMin float32 // top cosine ≥ → confident tier
	CosineTierStandardMin  float32 // top cosine ≥ → standard tier
	CosineDeepFetchMin     float32 // per-result cosine ≥ → eligible for fetch

	// Relevance floor. On CE-reranked results, Score holds the CE score,
	// which is the REAL relevance signal on multilingual-e5-large + gte
	// rerank stack (raw cosine is noise-level 0.85+ for everything).
	// MinTopScore > 0 requires at least one result's active Score to clear
	// this floor; RequirePositiveCE requires at least one reranked result
	// with positive CE score. If neither fires, the pipeline returns
	// "No relevant results found." instead of feeding noise to the LLM.
	MinTopScore       float32
	RequirePositiveCE bool

	// Jeff (gliformer) semantic aspect filtering for the deep iterate pass.
	// JeffURL empty = disabled (deterministic df-order fallback). JeffTimeout
	// bounds the score call — it sits inside the iterate budget window.
	JeffURL       string
	JeffAPIKey    string
	JeffModel     string
	JeffTimeout   time.Duration
	StopwordsPath string // iterate stopword JSON ("" = built-in fallback)
	// FurnitureVocabPath is the JSON with the word lists behind the
	// retrieval furniture detectors — engagement counters, wiki banners,
	// HTML attr names, template namespaces, references headings
	// (FURNITURE_VOCAB_PATH). "" or unreadable = built-in lists.
	FurnitureVocabPath string

	// ResearchPassageCE switches the fulltext CE stage to passage-level
	// scoring (issue #267): chunk each fetched page, CE-score chunks,
	// doc score = best chunk, top chunks feed the embedding answer.
	ResearchPassageCE bool
}

// Package-level go-engine instances, set by Init().
var (
	cfg              Config
	fetcherProxy     *fetch.Fetcher        // with proxy, for web pages
	fetcherDirect    *fetch.Fetcher        // no proxy, for raw content + internal APIs
	extractorInst    *extract.Extractor    // HTML content extraction
	searxngInst      *search.SearXNG       // SearXNG client
	llmInst          *engllm.Client        // LLM client. Init-startup-only. Single client with a transport-level model-fallback chain + per-attempt timeout (go-kit WithEndpoints); failover is handled by the transport, not a per-call loop.
	reg              *metrics.Registry     // metrics counters
	httpClient       *http.Client          // plain HTTP client for GitHub API etc.
	ddgLimiter       *rate.Limiter         // DDG: 2 rps, burst 3
	startpageLimiter *rate.Limiter         // Startpage: 1 rps, burst 2
	braveLimiter     *rate.Limiter         // Brave: 1 rps, burst 2
	redditLimiter    *rate.Limiter         // Reddit: 1 rps, burst 2
	bingLimiter      *rate.Limiter         // Bing: 1 rps, burst 2
	retryTracker     *stealth.RetryTracker // per-URL retry state (skip permanent 4xx)
	embedInst        embed.Embedder        // embedding client (optional, nil = disabled)

	// oxBlockCache is the shared DirectBlockCache for the ox-browser escalation
	// tier (OX_BROWSER_ESCALATE). Marks engines that returned ErrRateLimited so
	// subsequent fan-outs can skip the doomed direct attempt via IsBlocked (10m
	// TTL, 1024 host cap). Initialized unconditionally in Init() (lightweight,
	// ~1KB); only threaded into search.DirectConfig when OxBrowserEscalate=true.
	oxBlockCache *fetch.DirectBlockCache

	// oxSearchSem is the process-level semaphore for the always-on parallel
	// DDG-via-ox-browser leg (searchViaOxBrowser). Unlike the escalation tier's
	// per-invocation semaphore (go-engine runOxEscalation, cap=OxConcurrency),
	// this one bounds the leg across ALL in-flight Collect calls — one leg per
	// query would otherwise add an unbounded dispatch outside every cap.
	// TryAcquire semantics (mirroring the escalation tier): when full, the leg
	// is skipped and counted, never queued. Capacity = cfg.OxBrowserConcurrency.
	oxSearchSem chan struct{}
)

// Cfg exposes the engine configuration for sub-packages (jobs, sources).
var Cfg = &cfg

// HTTPClient returns the plain HTTP client for API calls (GitHub, HuggingFace, etc.).
func HTTPClient() *http.Client { return httpClient }

// TokenBudget returns the total token budget for LLM context and chars-per-token ratio.
// This budget is distributed across sources by rank (not uniform).
func TokenBudget() (totalBudget int, charsPerToken float64) {
	charsPerToken = cfg.CharsPerToken
	if charsPerToken <= 0 {
		charsPerToken = text.DefaultCharsPerToken
	}
	if cfg.MaxTokenBudget > 0 {
		return cfg.MaxTokenBudget, charsPerToken
	}
	// Default: 6000 tokens total (vs old: 1715 per source × 8 = 13,720).
	return 6000, charsPerToken
}

// EmbedderAvailable returns true if the embedding client is configured.
func EmbedderAvailable() bool { return embedInst != nil }

// EmbedBatch embeds texts using the configured embedder. Returns nil if embedder not configured.
func EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if embedInst == nil {
		return nil, nil
	}
	return embedInst.Embed(ctx, texts)
}

// RedditOAuthEnabled reports whether Reddit OAuth is fully configured and ready
// to construct a token manager. Requires non-empty ClientID + ClientSecret and
// a UA that passes placeholder validation.
//
// UA validation rules (all must pass):
//   - non-empty
//   - contains "(by /u/" substring (Reddit script-app format)
//   - does not contain placeholder tokens: changeme, your-app, example, <, placeholder
func (c Config) RedditOAuthEnabled() bool {
	if c.RedditClientID == "" || c.RedditClientSecret == "" {
		return false
	}
	return redditUAValid(c.RedditUserAgent)
}

// redditUAValid validates a Reddit User-Agent for the OAuth script-app format.
// Returns false for empty UA, missing "(by /u/" marker, or any placeholder token.
func redditUAValid(ua string) bool {
	if ua == "" {
		return false
	}
	if !strings.Contains(ua, "(by /u/") {
		return false
	}
	lower := strings.ToLower(ua)
	for _, bad := range []string{"changeme", "your-app", "example.com", "<", "placeholder"} {
		if strings.Contains(lower, bad) {
			return false
		}
	}
	return true
}

// redditTokenManagerInst holds the active token manager, set by initRedditOAuth.
// nil when Reddit OAuth is not configured (dormant). Package-level so
// directSearchConfig (search.go) can thread it into search.DirectConfig.
var redditTokenManagerInst websearch.RedditTokenManager
