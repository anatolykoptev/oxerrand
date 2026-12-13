# Regional verticals

A regional vertical is a deployment-specific search route: a source alias that restricts the SERP to a set of domains, adds a language-prefixed leg, merges results from a public events API and from sites rendered through the browser fetcher. Verticals are described by data, not code. With no data file the service has no verticals and `source=<alias>` is treated like any unknown source (generic web path).

## Enabling

Set `REGIONAL_VERTICALS_PATH` to a JSON file holding a list of verticals. Default is empty (no verticals). The file is read once at startup:

- a missing or unreadable file, or invalid JSON, logs one warning and the service starts with no verticals;
- an invalid vertical is skipped with a warning: empty `key` or `alias`, a `key` with characters outside letters, digits, `-`, `_`, `.`, an unknown `tag`, a duplicate `key` or `alias`, an `alias` or `key` equal to a reserved name (below), or a vertical with no `domains`, `api`, `render_sites` and an empty `query_prefix` (a no-op route);
- an invalid API or render-site entry is skipped with a warning naming the vertical `key` and the site `domain`; the other entries keep working.

The service logs one `regional verticals` line at startup with the configured `path` and the `loaded` count, also when the path is empty or nothing loaded.

The old `REGIONAL_SOURCES_PATH` variable is no longer read.

Reserved names (case-insensitive; derived from the built-in routing table and source aliases): `web`, `academic`, `code`, `news`, `reddit`, `twitter`, `youtube`, `wordpress`, `claude_code`, `github_repo`, `huggingface`, `libdocs`, `code.wordpress`, `code.claude`, `code.repo`, `code.model`, `code.libdocs`, `social.reddit`, `social.twitter`, `social.youtube`.

## Schema

```json
[
  {
    "key": "example-city",
    "alias": "example-region",
    "tag": "finance",
    "language": "en",
    "max_per_domain": 3,
    "query_prefix": "Example City ",
    "domains": ["news.example.com", "events.example.com"],
    "api": [
      {"type": "kudago", "location": "example-slug", "per_source": 5}
    ],
    "render_sites": [
      {
        "domain": "news.example.com",
        "search_url": "https://news.example.com/search?q={q}",
        "result_re": "class=\"result\"[^>]*href=\"([^\"]+)\"[^>]*>(.*?)</a>",
        "min_title_len": 5,
        "render_timeout_secs": 15
      },
      {
        "domain": "events.example.com",
        "search_url": "https://events.example.com/find?query={q}",
        "block_re": "(?s)<a\\s+[^>]*card-link[^>]*>.*?</a>",
        "href_re": "href=\"([^\"]+)\"",
        "title_re": "(?s)card-title\"[^>]*>(.*?)</div>",
        "accept_path_prefixes": ["/event/", "/news/"],
        "accept_contains": "",
        "reject_suffixes": [".css", ".js", ".png", ".jpg", ".ico", ".svg"],
        "strip_query_params": ["tracking"]
      }
    ]
  }
]
```

### Vertical

| Field | Meaning |
|---|---|
| `key` | Unique name; becomes the routing row `vertical.<key>` and the metric source label. |
| `alias` | The `source` value that selects the vertical (case-insensitive, unique). |
| `tag` | A valid go-engine `queryclass` tag. A request carrying this tag (inferred by the classifier or passed explicitly) selects the vertical row; `source=<alias>` asserts it. |
| `language` | Language applied on the research path when the request has none and the route is asserted. `raw_web_search` maps an empty language to `all` first, so it applies the default only when that mapping leaves it empty. |
| `max_per_domain` | Per-domain result cap for the route (0 keeps the default). |
| `query_prefix` | Prepended verbatim to the query for the first SERP leg. |
| `domains` | When set, direct scrapers also run `<query> site:a OR site:b ...` in file order, even with SearXNG disabled. |
| `api` | API legs run in parallel with the render sites. Supported `type`: `kudago` (public events and places API; `location` is the city slug, `per_source` the page size, default 5). |
| `render_sites` | Sites whose search page is rendered through the browser fetcher and parsed with regexps. |

The two SERP legs are `query_prefix + query` and `query + " " + restriction`.

### Render site

| Field | Meaning |
|---|---|
| `domain` | Relative links resolve against this domain. Only HTTP(S) links with an exact hostname match are accepted. |
| `search_url` | Search page URL; `{q}` is replaced with the URL-escaped query. |
| `result_re` | One regexp with two capture groups: href, then title HTML. |
| `block_re`, `href_re`, `title_re` | Alternative to `result_re`: `block_re` selects each result block, then `href_re` (group 1) and `title_re` (group 1) are applied inside the block. Block-mode and `result_re` cannot be mixed. |
| `accept_path_prefixes` | The absolute URL must start with `https://<domain><prefix>` for one prefix. Empty accepts any path. |
| `accept_contains` | The URL must contain this substring. |
| `reject_suffixes` | URLs ending in one of these (case-insensitive) are dropped, e.g. static assets. |
| `strip_query_params` | Query parameters removed from the URL before de-duplication. A URL carrying none of them is left byte-for-byte unchanged. Removing a parameter re-encodes the remaining query (keys sorted). |
| `min_title_len` | Minimum title length after tag stripping (default 5). |
| `render_timeout_secs` | Render timeout (default 15). |

Every regexp is compiled once at load. Per site, results are processed in order: decode `&amp;`, make relative URLs absolute, require the domain, apply the accept filters, strip configured params, de-duplicate by final URL, strip tags from the title, enforce the minimum title length, score by position (0.35, step 0.03, floor 0.10), and cap at 3 results. A site that fails 3 times in a row is skipped for 5 minutes.

## Routing

Vertical rows are evaluated after the built-in rows. `source=<alias>` asserts the vertical's tag; the same row is also selected when the classifier infers the tag. Raw and research routes use the same configuration. Configured aliases are appended to the `research` and `raw_web_search` tool descriptions at registration time.

Keep deployment data files (real domains, queries, regexps) outside this repository.
