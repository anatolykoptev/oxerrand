# OxErrand

Direct scrapers + optional SearXNG + LLM summarization. Two packages: `main` (MCP + tools) → `internal/engine` (search/LLM logic).

**Build**: `make build` → `bin/oxerrand` | **Transport**: HTTP (default) or `--stdio`

Every document is indexed in [docs/INDEX.md](docs/INDEX.md). Contribution rules: [CONTRIBUTING.md](CONTRIBUTING.md).

## Gate

`make preflight` is what CI runs on the self-hosted runner: gostall (`-lockorder -missingunlock
-starvation`), `gofmt -l` (vendor excluded), `go vet ./...`, `go build ./...`,
`go test -race -count=1 ./...`. CI then runs golangci-lint on new issues only
(`--new-from-merge-base=origin/main`). The `nightly` workflow (manual dispatch only) repeats the race
suite and replays the golden-set research eval (`make eval`, `cmd/eval`, [docs/eval.md](docs/eval.md))
against prod. A docs-only PR (Markdown, `docs/`,
licence, templates) skips the heavy job through the `docs-scope` job in
`.github/workflows/preflight.yml`; that block is canonical across the fleet, do not edit it here.

Dependencies are **vendored** and the `Dockerfile` builds with `-mod=vendor`. After any `go.mod`
change run `go mod vendor` and commit `vendor/`, or the image build and CI disagree. Always use
`GOWORK=off`. Versions are assigned by release-please from Conventional Commits; never tag by hand.

## MCP Tools

| Tool | Core behavior |
|------|--------------|
| `research` | Domain routing → specialized pipeline → LLM answer with citations; `source`: web (default), academic, news, code, reddit, twitter, youtube, or a configured regional vertical alias |
| `raw_web_search` | Raw search results, no LLM |
| `web_url_read` | Fetch URL → go-readability + ox-browser readability → markdown |
| `wp_dev_search` | WP REST API (4 types parallel) + web fallback + WP-specific LLM prompt |
| `hn_search` | HN Algolia API → LLM-summarized community opinions |
| `youtube` | YouTube toolkit — `action`: search / transcript / metadata / harvest |
| `outlier_posts` | Per-account TikTok/YouTube-Shorts outlier finder — lists recent posts, flags lift vs. the account's median views |
| `flight_search` | Flight search via Amadeus API (`AMADEUS_API_KEY` + `AMADEUS_API_SECRET`) |
| `hf_model_search` | HuggingFace Hub models (likes, downloads, task, tags) → LLM recommendation |
| `hf_dataset_search` | HuggingFace Hub datasets → LLM recommendation |
| `twitter` | Twitter/X toolkit — `action`: search_tweets / search_users / user / user_tweets / tweet. Read-only, social account pool (`GO_SOCIAL_URL` + `GO_SOCIAL_TOKEN`) |
| `twitter_search` | Latest-mode tweet search, same account service pool and env |
| `threads` | Threads toolkit — `action`: search_posts / search_users / user / user_threads / thread. Read-only, logged-in browser session via renderer (`THREADS_WOWA_URL`) |

## Search Pipeline

```
ExtraResults (direct APIs) + Parallel SearXNG queries + Direct scrapers (DDG, Startpage)
    → Merge → Filter by score → Dedup by URL → Dedup by domain
    → Fetch contents (optional URL rewriter) → LLM summarize OR raw output
```

> **SearXNG is wired but NOT deployed** — `SEARXNG_URL` is empty in prod, so the
> "Parallel SearXNG queries" leg never runs. The active legs are the direct
> scraper DDG (`DIRECT_DDG=true` in prod; Startpage is off by default and in prod)
> + direct API integrations. Don't assume a SearXNG
> instance exists; `SearxngResult` is just the internal result struct name.

### PipelineOpts

| Field | Type | Notes |
|-------|------|-------|
| `Queries` | `[]SearchQuery` | Parallel SearXNG queries (query + engines) |
| `ExtraResults` | `[]SearxngResult` | Pre-fetched results merged before dedup |
| `Language` | `string` | Default: `"all"` |
| `TimeRange` | `string` | `day`, `month`, `year` |
| `Instruction` | `string` | Custom LLM prompt (empty = auto-detect query type) |
| `MaxPerDomain` | `int` | Default: 2 |
| `ContentLimit` | `int` | Default: `MaxContentChars` |
| `MinScore` | `float64` | 0 = no filter |
| `MinKeep` | `int` | Min results kept after score filter |
| `URLRewriter` | `func(string) string` | e.g. `GithubRawURL` (blob→raw) |

### Domain Routing (research)

`queryclass.Classify` runs once per `research`/`raw_web_search` request. Its tags select rows from the single routing table in `routing_table.go`; legacy `source` values are aliases for asserted tags (a configured vertical alias→its tag, `code`→`code`, `academic`→`academic`, `news`→`news`, `reddit`/`twitter`/`youtube`→`social` variants). Non-obvious route behavior:

| Tag | Detection examples | Extra sources | LLM prompt |
|-----|--------------------|---------------|------------|
| `code.wordpress` | `wordpress`, `wp_`, `gutenberg`, … | WP REST API (4 types) | `WPDevInstruction` |
| `code.claude` | `claude code`, `anthropic plugin`, … | GitHub Code Search API | `GHCodeSearchInstruction` |
| `code.repo` | `library for`, `best library`, … | — | `GHRepoSearchInstruction` |
| `code.libdocs` | 100+ known lib names (`react`, `fastapi`, …) | Context7 API | `LibDocsInstruction` |
| `code.model` | `huggingface`, `hf model`, `model for `, `local llm`, … | HuggingFace models API | `HFModelSearchInstruction` |
| `academic` | paper/scholar intent or `source=academic` | arXiv | — |
| `code` | `source=code` | SO, GitHub, Context7, registries, GitLab | — |
| `news` | news intent or `source=news` | Startpage leg | — |
| `social` | `source=reddit`/`twitter`/`youtube` or platform wording | platform APIs where available | — |
| none | general query | — | auto by query format |

No regional verticals are enabled by default. Set `REGIONAL_VERTICALS_PATH` to a JSON file defining site restrictions, API legs and render sites. See [docs/verticals.md](docs/verticals.md).

### Direct Scrapers (TLS Fingerprint Bypass)

Search engines detect non-browser JA3 hash → CAPTCHA. `BrowserClient` uses `bogdanfinn/tls-client` the go-stealth default profile (Chrome 156) to bypass.

```
Pipeline:  SearXNG (parallel) ──┐
           Direct DDG ──────────┼→ Merge → Dedup → Fetch → LLM
           Direct Startpage ────┘
```

| Scraper | Method | Endpoint | Gotcha |
|---------|--------|----------|--------|
| DuckDuckGo | POST form → HTML parse; d.js JSON API fallback | `html.duckduckgo.com/html/` | URLs are `//duckduckgo.com/l/?uddg=<encoded>` → unwrap via `DDGUnwrapURL()` |
| Startpage | POST form → goquery parse | `startpage.com/sp/search` | — |
| Bing | direct; rate-limited from DC IP → escalates to browser render | — | `DIRECT_BING`, default `true` |
| Yep | direct | — | `DIRECT_YEP`, default `true` |
| Yahoo | HTML scrape of `search.yahoo.com`, redirect links unwrapped | — | `DIRECT_YAHOO`, default `true`; `internal/engine/search_yahoo.go`; own rank-list in RRF; skipped for `time_range=year`. Yahoo's terms prohibit automated access |
| Keenable | `POST api.keenable.ai/v1/search/public` (keyless) | — | `DIRECT_KEENABLE`, default `true`; `internal/engine/search_keenable.go`; needs the `X-Keenable-Title` header; skipped when `time_range` is set |
| Mojeek | direct | — | auto-on only with a residential proxy (`WEBSHARE_PROXY_RESIDENTIAL=true`); `DIRECT_MOJEEK=false` force-disables |
| Brave | direct scrape | — | `DIRECT_BRAVE`, default `false` |
| Brave API | Brave Search API, monthly spend cap | — | `DIRECT_BRAVE_API=true` + `BRAVE_API_KEY`; `BRAVE_MONTHLY_LIMIT` (1500) |
| Reddit | direct scrape; OAuth when credentials set | — | `DIRECT_REDDIT`, default `false`; OAuth needs `REDDIT_CLIENT_ID`, `REDDIT_CLIENT_SECRET`, `REDDIT_USER_AGENT` |
| Wikipedia / Marginalia | direct | — | `DIRECT_WIKIPEDIA` / `DIRECT_MARGINALIA`, default `false` |
| Yandex | Yandex Search API | — | `YANDEX_SEARCH_API_KEY` + `YANDEX_SEARCH_FOLDER_ID`; `YANDEX_MONTHLY_LIMIT` |

Yahoo and Keenable are not part of go-engine's `SearchDirect`; `collectDirectLegs` (`pipeline_sources.go`) runs them beside it, so both `research` and `raw_web_search` get them. Outcomes land in the same `source_result_total{source=yahoo|keenable}` series.

DDG and Startpage: `DIRECT_DDG` / `DIRECT_STARTPAGE`, both default `false`. Captcha escalation of ddg/brave/bing through ox-browser (`OX_BROWSER_URL`) and browser render (`GO_WOWA_RENDER_URL`): `OX_BROWSER_ESCALATE=true` (default `false`).

### Direct API Integrations

| API | Endpoint | Auth | Notes |
|-----|----------|------|-------|
| WordPress | `developer.wordpress.org/wp-json/wp/v2/{type}` | none | 4 post types parallel |
| GitHub Code Search | `api.github.com/search/code` | `GITHUB_TOKEN` | repos via `GITHUB_SEARCH_REPOS` |
| Context7 | `context7.com/api/v2` | `CONTEXT7_API_KEY` (optional) | name→ID resolve; 100+ known libs |
| HackerNews | `hn.algolia.com/api/v1/search` | none | direct to LLM (skips pipeline); `hn_search` |
| arXiv | arXiv Atom API | none | `research` `source=academic` |
| Stack Overflow | Stack Exchange API | none | `research` `source=code` |
| crates.io / npm / Packagist / pkg.go.dev / RubyGems / NuGet / Hex.pm | public registry search APIs | none | `research` `source=code`, parallel with SO, GitHub, Context7, GitLab |
| GitLab | `gitlab.com/api/v4` projects | `GITLAB_TOKEN` (optional) | `research` `source=code` |
| HuggingFace | `huggingface.co/api/models`, `/api/datasets` | `HF_TOKEN` (optional) | `hf_model_search`, `hf_dataset_search`, HuggingFace domain route |
| Amadeus | `test.api.amadeus.com/v2/shopping/flight-offers` | `AMADEUS_API_KEY` + `AMADEUS_API_SECRET` | `flight_search` |
| YouTube | Data API v3 + innertube + yt-dlp | `YOUTUBE_API_KEY` (`YOUTUBE_API_KEY_FALLBACK`), `YT_SEARCH_DAILY_CAP` (90) | `youtube` tool and `research` `source=youtube`; transcripts need `YOUTUBE_TRANSCRIPTS_ENABLED=true`; cookies via `YT_COOKIES_URL` or `YTDLP_COOKIES_FILE` |
| TikTok / YouTube Shorts posts | profile pages / yt-dlp | none | `outlier_posts` |
| KudaGo | `kudago.com/public-api/v1` | none | a configured regional vertical's `api` leg (`docs/verticals.md`) |
| Twitter/X | social account pool | `GO_SOCIAL_URL` + `GO_SOCIAL_TOKEN` | `twitter`, `twitter_search`, `research` `source=twitter` |
| Threads | go-threads via renderer browser session | `THREADS_WOWA_URL` | `threads` |

## Config (env vars)

| Var | Default | Notes |
|-----|---------|-------|
| `SEARXNG_URL` | (empty) | Optional, **not deployed in prod** — direct scrapers work without it |
| `LLM_API_KEY` | (required) | |
| `LLM_API_BASE` | `https://generativelanguage.googleapis.com/v1beta/openai` | Gemini OpenAI-compatible endpoint; the deploy overrides it with its own proxy |
| `LLM_MODEL` | `gemini-3.1-flash-lite-preview` | |
| `LLM_TEMPERATURE` | `0.1` | |
| `LLM_MAX_TOKENS` | `16384` | |
| `RESEARCH_DISABLE_LLM` | `false` | `true` = research never calls the LLM: collection (fetch + CE fulltext) then deterministic embedding answer; also skips LLM query-expansion in deep. For agent-consumers that re-synthesize anyway |
| `ROUTING_MODE` | `tags` | `tags` = queryclass tag routing; `legacy` = rollback to the old substring/source switches |
| `ROUTING_EMBED_MODE` | `off` | `off`/`shadow`/`on` for the shared queryclass embedding layer; `shadow` scores in background without changing routing, `on` may fill a domain tag when rules abstain |
| `MCP_PORT` | `8899` | systemd overrides to 8890 |
| `METRICS_NAMESPACE` | `oxerrand` | Prometheus prefix. The existing fleet deployment needs `METRICS_NAMESPACE=gosearch` to preserve dashboards and alerts. |
| `MCP_HOST` / `PROM_HOST` | (empty = all interfaces) | Listener bind hosts for the MCP/REST and Prometheus servers |
| `REQUIRE_LOOPBACK` | `false` | `true` = exit at start unless `MCP_HOST` and `PROM_HOST` are loopback addresses. For an unauthenticated local run (`~/src/utilities/go-search-local`) |
| `REST_CONSUMERS` | (empty) | JSON `{"scoped-client":{"token":"...","tools":["raw_web_search"]}}`: per-consumer bearer tokens; `tools` omitted = all tools. One data set for both `/api/tools*` and `/mcp` |
| `REST_AUTH_MODE` | `soft` | `/api/tools*`: `soft` (missing token admitted + counted, wrong token 401) / `required` / `off` |
| `MCP_AUTH_MODE` | `off` | `/mcp` + `/mcp/` (same `REST_CONSUMERS`): `off` / `soft` (missing or invalid token warned, counted, admitted) / `enforce` (401; `required` accepted). A valid token applies the consumer's `tools` allowlist (tools/list filtered, out-of-scope tools/call denied). Unknown value fails closed to `enforce`. `/health` and `/metrics` stay open. Rollout: set `REST_CONSUMERS`, `soft`, watch `mcp_unauthenticated_calls_total` go quiet, then `enforce` |
| `MAX_FETCH_URLS` | `8` | |
| `MAX_CONTENT_CHARS` | `6000` | |
| `FETCH_TIMEOUT` | `10` | seconds |
| `REDDIT_ARCHIVE_URL` | (empty) | Arctic Shift-compatible archive base URL for `web_url_read` on Reddit thread URLs (post + comments). Empty = route off; archive errors fall through to the normal fetch path |
| `GITHUB_TOKEN` | (optional) | 5000 req/hr vs 60/hr without |
| `GITHUB_SEARCH_REPOS` | `anthropics/knowledge-work-plugins,anthropics/claude-code` | |
| `CONTEXT7_API_KEY` | (optional) | higher rate limits |
| `REDIS_URL` | (optional) | L2 cache; L1-only if empty (e.g. `redis://localhost:6379/2`) |
| `CACHE_TTL` | `900` | seconds |
| `CACHE_MAX_ENTRIES` | `1000` | L1 eviction threshold |
| `CACHE_CLEANUP_INTERVAL` | `300` | L1 cleanup interval (seconds) |
| `CE_OFFTOPIC_MIN` | `0.20` | Extractive-answer soft off-topic floor on passage-CE score; default equals `CE_DEEP_FETCH_MIN`, so it is off unless set (0.35 dropped Wikipedia sources with no coverage gain). Pages below it are dropped unless fewer than 3 pages clear it (best pages above `CE_DEEP_FETCH_MIN` refill); below `CE_DEEP_FETCH_MIN` (0.20) a page is always dropped |
| `FURNITURE_VOCAB_PATH` | `/app/configs/furniture-vocab.json` | Word lists for the retrieval furniture detectors (engagement counters, wiki banners, attr names, template/reference headings). Missing/invalid file → built-in lists |
| `DIRECT_DDG` | `false` | Chrome TLS fingerprint DDG scraper |
| `DIRECT_STARTPAGE` | `false` | Chrome TLS fingerprint Startpage scraper |
| `DIRECT_BREAKER_THRESHOLD` | `3` | Consecutive failed calls after which a breaker-registered direct engine is skipped — every `SearchDirect` source plus the extra engines (yahoo, keenable, and anything registered via `registerExtraEngine`); `0` = off. Skips count as `source_result_total{outcome="breaker_open"}`. An HTTP 429 gives the breaker no verdict (neither trips nor closes it) and is counted in `source_rate_limited_total{source}`, a series separate from `source_result_total`. Caveat: with `0` (breaker off) the tally is never installed, so vendored-engine 429s are NOT counted there in that mode — the extra engines count their own regardless |
| `DIRECT_BREAKER_OPEN_SECS` | `60` | Cooldown before one probe call decides whether the engine comes back |
| `FETCH_DIRECT_FIRST` | `auto` | Direct-first fetcher (go-engine v1.12+). `auto`=direct-first w/ proxy fallback on anti-bot signals; `proxy`=legacy proxy-first; `direct`=direct-only, no proxy pool init; `off`=disable Webshare entirely. Saves Webshare bandwidth on public URLs (~80% reduction). |
