package engine

import (
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/anatolykoptev/go-engine/extract"
	"github.com/anatolykoptev/go-engine/fetch"
	engllm "github.com/anatolykoptev/go-engine/llm"
	"github.com/anatolykoptev/go-engine/pipeline"
	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-engine/websearch"
	"github.com/anatolykoptev/go-kit/embed"
	"github.com/anatolykoptev/go-kit/env"
	kitllm "github.com/anatolykoptev/go-kit/llm"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	"github.com/anatolykoptev/go-kit/pacing"
	"github.com/anatolykoptev/go-kit/rerank"
	"github.com/anatolykoptev/go-kit/svcauth"
	stealth "github.com/anatolykoptev/go-stealth"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/time/rate"
)

// scraperPacer is the singleton per-engine pacing gate for direct scrapers.
// Initialized once in Init(); shared across all directSearchConfig calls so
// per-engine spacing accumulates correctly over multi-query bursts.
// Constructed via search.NewScraperPacer (reads SCRAPER_PACE_MIN_MS /
// SCRAPER_PACE_JITTER_MS; default 1s min + 1.5s jitter). When both env vars
// are 0 the pacer is non-nil but disabled internally (all waits are no-ops).
var scraperPacer *pacing.KeyedPacer

// ceClient is the cross-encoder rerank client used by CE-snippets and
// CE-fulltext steps in the pipeline. Nil or Available()=false disables CE.
var ceClient *rerank.Client

const (
	// DefaultCEServerMaxDocs is the most documents embedding server accepts in
	// one /v1/rerank request (RERANK_MAX_INPUT_DOCS, default 32); override with
	// CROSS_ENCODER_SERVER_MAX_DOCS if the server is configured differently.
	// One more and the whole call is rejected with HTTP 400 `documents_too_many`,
	// which the client reports as a degraded call: every score falls back to
	// the doc vector, in ~0.2 s, and the real CE never runs.
	// Exported: it is the single source for the env default in package main's
	// config.go as well as the fallback here.
	DefaultCEServerMaxDocs = 32
	// defaultCEMaxDocs applies when CROSS_ENCODER_MAX_DOCS is unset; the
	// go-kit client's own default (50) is above the server cap.
	defaultCEMaxDocs = 20
	// defaultCESnippetPool is the snippet-stage CE pool when
	// CROSS_ENCODER_SNIPPET_POOL is unset. Offline, scoring 24 candidates
	// instead of 16 lifted NDCG@10 by 6.5 points; 24 sits under the server cap.
	defaultCESnippetPool = 24
)

// ceSnippetPool is the number of candidates the snippet stage sends to the CE
// in one call, clamped to what the server accepts. It is deliberately not
// ceMaxDocs: that budget counts passage chunks and stays as configured.
func ceSnippetPool() int {
	n := cfg.CrossEncoderSnippetPool
	if n <= 0 {
		n = defaultCESnippetPool
	}
	return min(n, ceServerMaxDocs())
}

// ceServerMaxDocs is the CE server's per-request document limit.
func ceServerMaxDocs() int {
	if cfg.CrossEncoderServerMaxDocs > 0 {
		return cfg.CrossEncoderServerMaxDocs
	}
	return DefaultCEServerMaxDocs
}

// ceMaxDocs is the per-call document budget: CROSS_ENCODER_MAX_DOCS clamped
// to what the CE server accepts.
func ceMaxDocs() int {
	n := cfg.CrossEncoderMaxDocs
	if n <= 0 {
		n = defaultCEMaxDocs
	}
	return min(n, ceServerMaxDocs())
}

// initCEClient constructs the cross-encoder client from config. Called from
// the main Init() path alongside the embedder.
func initCEClient() {
	if !cfg.CrossEncoderEnabled {
		ceClient = nil
		slog.Info("CE rerank disabled via CROSS_ENCODER_ENABLED=false")
		return
	}
	// v2 functional-options API. Default RetryPolicy (3 attempts, exp backoff
	// 200ms→2s, retries on 500/502/503/504) is auto-enabled — no opt-in needed.
	// MaxCharsPerDoc is NOT set here because it differs per call site
	// (snippet vs fulltext). Adapters CERerankSnippets and CERerankFulltext
	// truncate inputs themselves using the per-site constants from cfg.
	if cfg.CrossEncoderMaxDocs > ceServerMaxDocs() {
		slog.Warn("CROSS_ENCODER_MAX_DOCS above the embed-server per-request cap; clamping",
			slog.Int("configured", cfg.CrossEncoderMaxDocs),
			slog.Int("cap", ceServerMaxDocs()))
	}
	rerankOpts := []rerank.Opt{
		rerank.WithModel(cfg.CrossEncoderModel),
		rerank.WithTimeout(time.Duration(cfg.CrossEncoderTimeoutMs) * time.Millisecond),
		// Client-side ceiling: the widest stage (snippet pool or passage budget).
		// Each stage trims its own input first (splitCEInput / passageDocs).
		rerank.WithMaxDocs(max(ceMaxDocs(), ceSnippetPool())),
		// Disable G1 default retry: CE upstream is the embed-server cross-encoder
		// session pool. On timeout/5xx, retrying 3× × 8s = 24s of waste before
		// caller gives up. We have a MathReranker fallback that delivers cosine
		// scores in microseconds — fast-fail is strictly better than retry.
		rerank.WithRetry(rerank.NoRetry),
		// Process-local cache: (query, doc.Text) → score. Most pipeline runs
		// rerank the same snippet text twice (snippet + fulltext stage) and
		// follow-up queries on the same domain often hit identical docs.
		// Each hit saves ~1.84s avg CE inference. 4096 entries × ~16 bytes
		// ≈ 64KB process RAM.
		rerank.WithCache(newRerankCache(4096)),
	}
	if cfg.CrossEncoderCircuitEnabled {
		// Defaults: 5 consecutive fails → Open for 30s → 1 probe → close on success.
		// Trips the circuit when CE server is timing out repeatedly so we stop
		// burning timeout budget on dead requests.
		rerankOpts = append(rerankOpts, rerank.WithCircuit(rerank.CircuitConfig{}))
	}
	ceClient = rerank.NewClient(cfg.CrossEncoderURL, rerankOpts...)
	if ceClient.Available() {
		slog.Info("CE rerank enabled",
			slog.String("url", cfg.CrossEncoderURL),
			slog.String("model", cfg.CrossEncoderModel),
			slog.Int("max_docs", cfg.CrossEncoderMaxDocs),
		)
	}
}

// CEAvailable reports whether the cross-encoder rerank client is configured.
func CEAvailable() bool {
	return ceClient != nil && ceClient.Available()
}

// Init initializes the engine with the given configuration.
func Init(c Config) {
	cfg = c
	Cfg = &cfg

	// Compile domain suffix tries once. The trie lets raw/research filtering stay
	// fast even when operators mount 100k+ domain blocklists.
	cfg.ResearchDomainFilter = NewDomainFilter(cfg.ResearchDomainBlacklist)
	cfg.RawSearchDomainFilter = NewDomainFilter(cfg.RawSearchDomainBlacklist, cfg.RawSearchDomainKeywordBlacklist...)

	// Cross-encoder rerank client (step 6.05 equivalent in go-search pipeline).
	initCEClient()

	// ox-fetch circuit breaker + per-domain pacer (issue #213). Per-domain
	// go-kit/breaker replaces the old global hand-rolled circuit: a rate-limited
	// engine (Brave 429) no longer fast-fails a healthy one (DDG/Bing). See
	// ox_circuit.go for the keying rationale and 429-vs-transport cooldown split.
	initOxCircuit()
	initDirectBreakers()

	// Reddit OAuth token manager (Phase 4). Constructs manager when REDDIT_CLIENT_ID,
	// REDDIT_CLIENT_SECRET, and a valid REDDIT_USER_AGENT are all set. Stays nil
	// (dormant) by default — legacy direct-scrape path unchanged.
	initRedditOAuth()

	// Metrics registry — prom-backed so reg.Incr/Gauge/Timer calls are
	// automatically mirrored to the default Prometheus registry (scraped at :9890).
	reg = kitmetrics.NewPrometheusRegistry(env.Str("METRICS_NAMESPACE", "oxerrand"))

	// Pre-register alert-facing YouTube-bulk series at 0 so the four
	// increase()-based alerts in alerts-go-search-youtube-bulk.yml are never
	// blind to a series' first real increment after a restart. See
	// warmYouTubeBulkAlertMetrics doc comment (metrics.go) for the full
	// rationale.
	warmYouTubeBulkAlertMetrics()

	// Per-URL retry tracker: skip URLs that returned permanent errors (403, 404, etc.).
	retryTracker = stealth.NewRetryTracker(3, 10*time.Minute)

	initFetchers(c)

	// SearXNG client (optional, local, no proxy needed).
	if c.SearxngURL != "" {
		searxngInst = search.NewSearXNG(c.SearxngURL, search.WithMetrics(reg))
	}

	initLLM(c)

	initEmbedder(c)

	initDirectSearchState(c)

	slog.Info("engine: initialized",
		slog.Bool("proxy", c.ProxyPool != nil),
		slog.Bool("ddg", c.DirectDDG),
		slog.Bool("startpage", c.DirectStartpage),
		slog.Bool("brave", c.DirectBrave),
		slog.Bool("reddit", c.DirectReddit),
		slog.Bool("reddit_oauth", redditTokenManagerInst != nil),
		slog.Bool("bing", c.DirectBing),
		slog.Bool("yep", c.DirectYep),
		slog.Bool("yahoo", c.DirectYahoo),
		slog.Bool("keenable", c.DirectKeenable),
		slog.Bool("wikipedia", c.DirectWikipedia),
		slog.Bool("marginalia", c.DirectMarginalia),
		slog.Bool("mojeek", c.DirectMojeek),
		slog.Bool("yandex", c.YandexAPIKey != ""),
		slog.Bool("browser", BrowserAvailable()),
		slog.Bool("cf_solver", c.CookieProvider != nil),
		slog.Bool("ox_browser_escalate", c.OxBrowserEscalate),
		slog.Int("ox_browser_concurrency", c.OxBrowserConcurrency),
		slog.Bool("scraper_pacer", scraperPacer != nil),
	)
}

// initFetchers builds the proxy-aware and direct fetchers and the content extractor.
func initFetchers(c Config) {
	// Fetcher with proxy (for web pages, direct scrapers).
	fetcherOpts := []fetch.Option{
		fetch.WithTimeout(c.FetchTimeout),
		fetch.WithRetryTracker(retryTracker),
	}
	if c.FetchDirectFirst {
		// Direct-first tiered fallback (go-engine v1.12+, Webshare bandwidth optimization).
		// Tries Chrome-TLS BrowserClient directly first; escalates to Webshare proxy pool
		// only on anti-bot signals (401/403/429/503, CF/PerimeterX/DataDome/Akamai markers,
		// soft-block heuristic, TLS errors). 16-domain proxy-first hint list is always
		// respected regardless of this flag. When ProxyPool is nil (FETCH_DIRECT_FIRST=direct
		// or no WEBSHARE_* vars set), go-engine operates direct-only with no fallback.
		fetcherOpts = append(fetcherOpts, fetch.WithDirectFirst(true))
	}
	if c.ProxyPool != nil {
		fetcherOpts = append(fetcherOpts, fetch.WithProxyPool(c.ProxyPool))
	}
	if c.CookieProvider != nil {
		fetcherOpts = append(fetcherOpts, fetch.WithCookieSolver(c.CookieProvider))
	}
	if c.OxBrowserURL != "" {
		// ox-browser#173: every ox call carries X-Internal-Secret via svcauth.
		// Empty env → calls go out unauthenticated and 401 once ox-browser
		// enforces inbound auth — warn at startup (never log the value).
		if os.Getenv(svcauth.EnvInternalSecret) == "" {
			slog.Warn("INTERNAL_SERVICE_SECRET is empty — ox-browser calls will carry no X-Internal-Secret and 401 once ox-browser enforces inbound auth",
				slog.String("ox_browser_url", c.OxBrowserURL))
		}
		// F1: route go-engine's /fetch-smart fallback through a local guard
		// proxy so it goes through oxExecute (breaker + pacer + 429
		// classification) — the same guard /fetch and /read use. Without this,
		// /fetch-smart bypasses the guard entirely. go-engine exposes no guard
		// hook on WithOxBrowser, so the proxy is the seam. If the proxy fails
		// to start, fall back to the raw URL (unguarded — logged as a warning).
		gp := startOxGuardProxy(c.OxBrowserURL)
		if gp != nil {
			oxGuardProxyInst = gp
			fetcherOpts = append(fetcherOpts, fetch.WithOxBrowser("http://"+gp.addr))
		} else {
			fetcherOpts = append(fetcherOpts, fetch.WithOxBrowser(c.OxBrowserURL))
		}
	}
	if c.ByparrURL != "" {
		fetcherOpts = append(fetcherOpts, fetch.WithByparrFallback(c.ByparrURL))
	}
	// go-engine v1.13.0 tier router metrics — counts direct/proxy fetches,
	// block signals, escalations, sticky cache size. Registered on
	// prometheus.DefaultRegisterer (same sink as kitmetrics.NewPrometheusRegistry).
	// Exposed via existing /metrics endpoint.
	if tierMet, err := fetch.NewPromMetrics(prometheus.DefaultRegisterer); err != nil {
		slog.Warn("fetch tier metrics registration failed (duplicate?)", slog.Any("error", err))
	} else {
		fetcherOpts = append(fetcherOpts, fetch.WithMetrics(tierMet))
	}
	fetcherProxy = fetch.New(fetcherOpts...)

	// Fetcher without proxy (for raw content, internal APIs).
	fetcherDirect = fetch.New(
		fetch.WithTimeout(c.FetchTimeout),
		// WithDirectFirst(true) builds the no-proxy Chrome-TLS stealth client so
		// DirectClient() returns a usable client for direct-first search wiring.
		// The FetchDirectFirst flag on the fetcherProxy path controls the tier
		// router for general web fetches; this flag here is for the search-engine
		// browser pool specifically.
		fetch.WithDirectFirst(true),
	)

	// HTML content extractor (no LLM fallback — headless Chrome covers JS pages).
	extractorInst = extract.New(
		extract.WithMaxContentLen(c.MaxContentChars),
		extract.WithFormat(extract.FormatMarkdown),
	)
}

// initLLM builds the LLM client (model chain, key fallbacks, reasoning-effort models).
func initLLM(c Config) {
	// LLM client.
	//
	// Chain-on-client wiring: when LLMModelFallbacks is set, the model-fallback
	// chain + per-attempt timeout + a single chain observer are configured on
	// llmInst once. All 6 LLM paths (research, HN, HF, YouTube summarize,
	// transcript, query-expansion) route through llmInst via bridge.go, so they
	// all failover for free with zero per-call-site edits.
	//
	// WithModelFallbackChain and WithAPIKeyFallbacks are mutually exclusive:
	// the engine enforces chain-precedence so only one branch is taken.
	llmOpts := []engllm.Option{
		engllm.WithAPIBase(c.LLMAPIBase),
		engllm.WithAPIKey(c.LLMAPIKey),
		engllm.WithModel(c.LLMModel),
		engllm.WithTemperature(c.LLMTemperature),
		engllm.WithMaxTokens(c.LLMMaxTokens),
		engllm.WithMetrics(reg),
	}
	if len(c.LLMModelFallbacks) > 0 {
		llmOpts = append(llmOpts,
			engllm.WithModelFallbackChain(c.LLMModelFallbacks),
			engllm.WithPerAttemptTimeout(c.LLMTimeout),
			engllm.WithModelChainObserver(func(ep engllm.Endpoint, err error) {
				if err != nil {
					IncrLLMModelFail(ep.Model, kitllm.ClassifyErrorType(err))
					return
				}
				IncrLLMModelOK(ep.Model)
			}),
			// Health-aware filtering (go-engine v1.28.0): probes /v1/models once at
			// construction, drops absent models before building the chain. Observer
			// fires synchronously during New() — safe to call IncrLLMModelAbsent here
			// because reg is already initialized above.
			engllm.WithModelFilterObserver(func(ev engllm.ModelFilterEvent) {
				for _, m := range ev.Dropped {
					IncrLLMModelAbsent(m)
				}
			}),
		)
		// Multi-proxy rotation: if >1 proxy URL, build cross-product of
		// proxies × models (local first, remote fallback per model).
		if len(c.LLMProxyURLs) > 1 {
			llmOpts = append(llmOpts,
				engllm.WithProxyURLs(c.LLMProxyURLs),
				engllm.WithProxyKeys(c.LLMProxyKeys),
			)
		}
	} else if len(c.LLMAPIKeyFallbacks) > 0 {
		llmOpts = append(llmOpts, engllm.WithAPIKeyFallbacks(c.LLMAPIKeyFallbacks))
	}
	if raw := os.Getenv("LLM_REASONING_EFFORT_MODELS"); raw != "" {
		parts := strings.Split(raw, ",")
		models := parts[:0]
		for _, p := range parts {
			if t := strings.TrimSpace(p); t != "" {
				models = append(models, t)
			}
		}
		llmOpts = append(llmOpts, engllm.WithReasoningEffortModels(models))
	}
	inst, hasKey := engllm.NewOptional(llmOpts...)
	llmInst = inst
	if !hasKey {
		slog.Warn("research: LLM disabled (LLM_API_KEY unset) — deep queries will degrade to embedding-answer")
	}

	// Compile-time assert that go-engine pipeline.SearchOutput carries
	// LLMSkipped/DegradeReason. These fields were hand-patched in the vendor
	// copy prior to v1.28.0; they are now native in go-engine. Guard retained
	// so a future accidental downgrade fails loudly at compile time rather than
	// silently dropping the degrade flag from MCP JSON output.
	_ = pipeline.SearchOutput{}.LLMSkipped
	_ = pipeline.SearchOutput{}.DegradeReason
}

// initEmbedder builds the optional embedder client.
func initEmbedder(c Config) {
	// Embedder client (optional, for relevance scoring). Uses go-kit/embed
	// HTTP backend — auto-retry on 5xx (3 attempts, exp backoff 200ms→2s)
	// is default-on per E1 resiliency. WithCircuit/WithFallback available
	// but not wired yet.
	if c.EmbedURL != "" {
		model := c.EmbedModel
		if model == "" {
			model = "multilingual-e5-large"
		}
		embedOpts := []embed.Opt{
			embed.WithModel(model),
			embed.WithTimeout(30 * time.Second),
			// Process-local cache cuts repeat embed calls for identical inputs.
			// Same query embedded across pipeline stages (cosine + CE prep) and
			// hot URLs from snippetEmbedCache evictions both benefit. 5000
			// entries × ~4KB/entry (1024-dim float32) ≈ 20MB.
			embed.WithCache(newEmbedCache(5000)),
			// Explicit chunk size = embedding server EMBED_MAX_INPUT_ARRAY cap.
			// go-search's pipeline never exceeds 32 texts per call today
			// (MAX_FETCH_URLS+1 = 9 max, embedding_answer caps at 24), but
			// making the policy explicit ensures auditability if MAX_FETCH_URLS
			// is ever raised above 31. Without this opt, go-kit defaults silently
			// to 32 from GOKIT_EMBED_CHUNK_SIZE — the explicit value documents
			// the intent at the call site and decouples from go-kit's default
			// drift.
			embed.WithChunkSize(32),
		}
		if c.EmbedCircuitEnabled {
			// Defaults: 5 consecutive fails → Open for 30s → 1 probe → close on success.
			embedOpts = append(embedOpts, embed.WithCircuit(embed.CircuitConfig{}))
		}
		client, err := embed.NewClient(c.EmbedURL, embedOpts...)
		if err != nil {
			slog.Warn("embedder init failed", slog.String("url", c.EmbedURL), slog.String("model", model), slog.Any("error", err))
		} else {
			embedInst = client
			slog.Info("embedder initialized", slog.String("url", c.EmbedURL), slog.String("model", model))
		}
	}
}

// initDirectSearchState sets up per-engine limiters, the ox-browser block cache and
// admission semaphore, the scraper pacer, the plain HTTP client and the browser.
func initDirectSearchState(c Config) {
	// Per-engine rate limiters for direct scrapers.
	ddgLimiter = rate.NewLimiter(2, 3)       // 2 rps, burst 3
	startpageLimiter = rate.NewLimiter(1, 2) // 1 rps, burst 2
	braveLimiter = rate.NewLimiter(1, 2)     // 1 rps, burst 2
	redditLimiter = rate.NewLimiter(1, 2)    // 1 rps, burst 2
	bingLimiter = rate.NewLimiter(1, 2)      // 1 rps, burst 2
	yahooLimiter = rate.NewLimiter(1, 2)     // 1 rps, burst 2
	keenableLimiter = rate.NewLimiter(1, 2)  // 1 rps, burst 2

	// Dedicated client for the Yahoo/Keenable legs (request deadline = per-source timeout).
	initExtraClient()

	// ox-browser escalation block cache. Always initialized (lightweight, ~1KB);
	// only threaded into search.DirectConfig when OxBrowserEscalate=true.
	// TTL=10m / cap=1024 (defaults). Marks engines that returned ErrRateLimited
	// so subsequent fan-outs skip the doomed direct attempt via IsBlocked.
	oxBlockCache = fetch.NewDirectBlockCache(0, 0)

	// Process-level admission semaphore for the always-on DDG leg
	// (searchViaOxBrowser) — see config.go for why per-invocation caps can't
	// cover it. c.OxBrowserConcurrency is already defaulted (env default 2).
	semCap := c.OxBrowserConcurrency
	if semCap <= 0 {
		semCap = 2
	}
	oxSearchSem = make(chan struct{}, semCap)
	if c.OxBrowserEscalate && c.OxBrowserURL == "" {
		slog.Warn("ox-browser escalation enabled (OX_BROWSER_ESCALATE=true) but OX_BROWSER_URL is not set — escalation will stay dormant")
	}

	// Scraper pacer (go-engine v1.49.0+). Singleton: shared by every
	// directSearchConfig call so per-engine nextAllowed accumulates across
	// the lifetime of the process rather than resetting each request.
	// Reads SCRAPER_PACE_MIN_MS / SCRAPER_PACE_JITTER_MS; defaults 1000 / 1500.
	// Set both to 0 to disable. Distinct engines in the parallel fan-out are
	// never serialized — only repeated hits to the SAME engine within a burst.
	scraperPacer = search.NewScraperPacer()

	// Plain HTTP client for GitHub API and similar direct calls.
	httpClient = &http.Client{Timeout: 15 * time.Second}

	// Headless Chrome for JS-rendered pages (lazy init).
	initBrowser()
}

// initRedditOAuth constructs the package-level redditTokenManagerInst when
// cfg holds valid OAuth credentials and a UA that passes validation.
// Called from Init(); safe to call multiple times (idempotent for a given cfg).
//
// DORMANCY invariant: when cfg.RedditClientID == "" the manager stays nil and
// the legacy direct-scrape path (search.go runRedditDirect) is unchanged.
//
// FAIL-SAFE: if UA fails validation, logs a warning and keeps manager nil.
// Never panics or crashes — bad credentials result in disabled OAuth only.
func initRedditOAuth() {
	if cfg.RedditClientID == "" || cfg.RedditClientSecret == "" {
		redditTokenManagerInst = nil
		return
	}
	if !cfg.RedditOAuthEnabled() {
		slog.Warn("reddit OAuth disabled: REDDIT_USER_AGENT failed validation")
		redditTokenManagerInst = nil
		return
	}
	creds := websearch.RedditCredentials{
		ClientID:     cfg.RedditClientID,
		ClientSecret: cfg.RedditClientSecret,
		UserAgent:    cfg.RedditUserAgent,
	}
	redditTokenManagerInst = websearch.NewRedditTokenManager(creds, nil)
	slog.Info("reddit OAuth enabled",
		slog.String("account", cfg.RedditOAuthAccount),
		slog.String("ua", cfg.RedditUserAgent),
	)
}

// Close shuts down engine resources (browser, guard proxy, etc.).
func Close() {
	closeBrowser()
	if oxGuardProxyInst != nil {
		oxGuardProxyInst.close()
		oxGuardProxyInst = nil
	}
}

// Reg returns the package-level metrics registry. Init must run first;
// callers using this for the prom scrape handler / mcpmw middleware should
// invoke after Init() returns. Returns nil pre-Init.
func Reg() *kitmetrics.Registry {
	return reg
}
