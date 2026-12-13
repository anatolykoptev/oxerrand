# OxErrand

[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](LICENSE)

Self-hosted Perplexity alternative — an [MCP](https://modelcontextprotocol.io/) server that combines direct web scrapers, API integrations, and LLM summarization to deliver answers with citations.

## Features

- **Web search + LLM summarization** — search via direct scrapers (DDG, Startpage, Brave) + optional SearXNG, fetch page content as markdown, summarize with any OpenAI-compatible LLM
- **Domain routing** — auto-detects query domain (WordPress, GitHub, library docs) and activates specialized pipelines with direct API access
- **Direct API integrations** — WordPress Code Reference, GitHub Code Search, Context7 library docs — results merged with web search before dedup
- **Content extraction** — go-readability + html-to-markdown for clean, structured page content
- **2-tier caching** — L1 in-memory + L2 Redis for instant repeated queries (15min TTL)
- **MCP protocol** — works with Claude Code, Claude Desktop, and any MCP client over HTTP or stdio

## MCP Tools

| Tool | Description |
|------|-------------|
| `research` | Web search with domain routing + LLM summarization. Returns answer with citations. `source`: web (default), academic, news, code, reddit, twitter, youtube, or a configured regional vertical alias |
| `raw_web_search` | Raw search results with relevance scores (no LLM) |
| `web_url_read` | Fetch a URL and extract content as clean markdown |
| `wp_dev_search` | WordPress developer docs via REST API + web search |
| `hn_search` | HackerNews discussions via Algolia API + LLM summary |
| `hf_model_search` | HuggingFace model search |
| `hf_dataset_search` | HuggingFace dataset search |
| `youtube` | YouTube toolkit (search/transcript/metadata/harvest via `action`) |
| `outlier_posts` | Per-account TikTok / YouTube Shorts outlier finder: recent posts whose views lift above the account's median |
| `flight_search` | Flight search |
| `twitter` | Twitter/X toolkit (search_tweets/search_users/user/user_tweets/tweet via `action`) |
| `twitter_search` | Legacy flat tweet search (alias of `twitter` search_tweets) |
| `threads` | Threads toolkit (search_posts/search_users/user/user_threads/thread via `action`) |

## How It Works

```
Query → Domain Detection → Specialized Pipeline
                              ↓
         Direct API results + Parallel SearXNG queries
                              ↓
              Merge → Score filter → Dedup by URL → Dedup by domain
                              ↓
              Fetch pages (HTML → Markdown) → LLM summarize → JSON response
```

`research` auto-detects query domain and activates the right pipeline:

| Domain | Detection | Extra Sources |
|--------|-----------|---------------|
| WordPress | `wordpress`, `wp_`, `gutenberg`, ... | WP REST API (4 post types) |
| Claude Code | `claude code`, `anthropic plugin`, ... | GitHub Code Search API |
| GitHub Repo | `library for`, `best library`, ... | — |
| Library Docs | 100+ known libraries (`react`, `fastapi`, ...) | Context7 API |
| General | (default) | — |

## Quick Start

### Prerequisites

- Go 1.27.3 or newer (see `go.mod`; dependencies are vendored)
- An OpenAI-compatible LLM API key (Gemini, OpenAI, etc.)
- Optional: [SearXNG](https://github.com/searxng/searxng) instance (direct scrapers work without it)

### Build

```bash
make build    # → bin/oxerrand
```

### Run

```bash
# Set required env vars
export LLM_API_KEY=your-api-key
# Optional: export SEARXNG_URL=http://127.0.0.1:8888

# HTTP mode (default): MCP on :8899/mcp (MCP_PORT), REST bridge under /api/tools,
# /health, and Prometheus metrics on :9890/metrics (PROM_PORT)
./bin/oxerrand

# Stdio mode (for SSH/pipe)
./bin/oxerrand --stdio
```

The client examples below use port 8890, which is what the container image exposes; set `MCP_PORT=8890` to match when you run the binary directly.

### Container image

The `Dockerfile` builds a static binary from the vendored dependencies and ships it with `yt-dlp` and the files under `configs/`. It exposes port 8890. Production deploys from release tags through external fleet tooling. Set `METRICS_NAMESPACE=gosearch` in the existing service environment before deploying this release to preserve dashboard and alert queries. New installations default to `oxerrand`.

## Configuration

All configuration is via environment variables, read in `config.go`. The table lists the common ones; [CLAUDE.md](CLAUDE.md) documents the per-source switches (`DIRECT_*`, `OX_BROWSER_*`, cross-encoder and cache tuning) and the REST bridge auth (`REST_CONSUMERS`, `REST_AUTH_MODE`).

| Variable | Default | Description |
|----------|---------|-------------|
| `SEARXNG_URL` | (empty) | SearXNG instance URL (optional, direct scrapers work without it) |
| `LLM_API_KEY` | (required) | API key for LLM provider |
| `LLM_API_BASE` | `https://generativelanguage.googleapis.com/v1beta/openai` | OpenAI-compatible chat endpoint (Gemini by default; any OpenAI-compatible proxy works) |
| `LLM_MODEL` | `gemini-3.1-flash-lite-preview` | LLM model name |
| `MCP_PORT` | `8899` | HTTP server port |
| `MAX_FETCH_URLS` | `8` | Max pages to fetch per query |
| `MAX_CONTENT_CHARS` | `6000` | Max chars extracted per page |
| `FETCH_TIMEOUT` | `10` | Page fetch timeout (seconds) |
| `GITHUB_TOKEN` | (optional) | GitHub API token for code search (5000 req/hr vs 60/hr) |
| `GITHUB_SEARCH_REPOS` | `anthropics/knowledge-work-plugins,anthropics/claude-code` | Repos for GitHub code search |
| `CONTEXT7_API_KEY` | (optional) | Context7 API key for library docs |
| `REDIS_URL` | (optional) | Redis URL for L2 cache (e.g. `redis://host:6379/2`). L1 memory always active |
| `CACHE_TTL` | `900` | Cache TTL in seconds (15 minutes default) |

No regional verticals are enabled by default. Set `REGIONAL_VERTICALS_PATH` to a JSON file defining site restrictions, API legs and render sites. See [docs/verticals.md](docs/verticals.md).

## MCP Client Configuration

### Claude Code (`~/.mcp.json`)

```json
{
  "mcpServers": {
    "go-search": {
      "type": "http",
      "url": "http://127.0.0.1:8890/mcp"
    }
  }
}
```

### Windsurf (`~/.codeium/windsurf/mcp_config.json`)

Windsurf may require `streamable-http` depending on version:

```json
{
  "mcpServers": {
    "go-search": {
      "disabled": false,
      "type": "streamable-http",
      "url": "http://127.0.0.1:8890/mcp"
    }
  }
}
```

If that doesn't work, try `"type": "http"` instead.

### Gemini CLI (`~/.gemini/settings.json` or per-project `mcp_config.json`)

Gemini CLI does not support HTTP transport — use stdio via Docker:

```json
{
  "mcpServers": {
    "go-search": {
      "command": "docker",
      "args": ["exec", "-i", "go-search", "./oxerrand", "--stdio"]
    }
  }
}
```

### Disabling specific tools

Any client supports `disabledTools` to exclude tools you don't need:

```json
{
  "mcpServers": {
    "go-search": {
      "command": "docker",
      "args": ["exec", "-i", "go-search", "./oxerrand", "--stdio"],
      "disabledTools": ["youtube", "flight_search"]
    }
  }
}
```

## Architecture

Two-layer structure: `package main` handles MCP server + tool registration, `internal/engine` contains all search, fetch, and LLM logic.

```
├── main.go                          # Entry point
├── config.go                        # Env vars → engine.Config
├── register.go                      # Tool registration
├── tool_*.go                        # One file per MCP tool (13 registered in register.go)
└── internal/engine/
    ├── pipeline.go                  # Search → fetch → summarize pipeline
    ├── search.go                    # SearXNG client
    ├── fetch.go                     # URL content extraction (readability + markdown)
    ├── llm.go                       # LLM summarization
    ├── detect.go                    # Query type & domain detection
    ├── github.go                    # GitHub API client
    ├── wordpress.go                 # WordPress REST API client
    ├── context7.go                  # Context7 docs API client
    ├── linkedin.go                  # LinkedIn Guest API client
    ├── cache.go                     # 2-tier cache (L1 memory + L2 Redis)
    ├── prompt.go                    # LLM prompt templates
    ├── output.go                    # Response formatting
    ├── types.go                     # Shared types
    └── config.go                    # Config struct + Init()
```

## Adding a New Tool

1. Define input struct in `internal/engine/types.go`
2. Add LLM instruction to `internal/engine/prompt.go` (optional)
3. Create `tool_<name>.go` with pipeline call
4. Register in `register.go`

Minimal example (~20 lines):

```go
func registerMySearch(server *mcp.Server) {
    mcp.AddTool(server, &mcp.Tool{
        Name: "my_search", Description: "...",
    }, func(ctx context.Context, req *mcp.CallToolRequest, input engine.MyInput) (*mcp.CallToolResult, engine.SmartSearchOutput, error) {
        out, err := engine.RunSearchPipeline(ctx, input.Query, engine.PipelineOpts{
            Queries:     []engine.SearchQuery{{Query: input.Query, Engines: "my-engine"}},
            Instruction: engine.MyInstruction,
        })
        return nil, engine.FormatOutput(out, engine.DefaultOutputOpts), err
    })
}
```

## Status

The MCP tool names and their `action` arguments are the public contract; internals under `internal/` change freely.

## Development

```sh
make build       # bin/oxerrand
make preflight   # the merge gate: gostall, gofmt, go vet, go build, go test -race
make lint        # golangci-lint
```

See [CONTRIBUTING.md](CONTRIBUTING.md) and the documentation index in [docs/INDEX.md](docs/INDEX.md).

## License

[AGPL-3.0](LICENSE). Copyright (c) 2026 Anatoly Koptev.

If you run a modified OxErrand as a network service, the AGPL requires you to offer its users the
corresponding source. Vendored dependencies keep their own permissive licences; see
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
