# Go Search — Internals

## Adding a New Search Tool

1. Define input type in `internal/engine/types.go` (output: reuse `SmartSearchOutput`)
2. Add LLM instruction to `internal/engine/prompt.go` (if custom)
3. Create `tool_<name>.go` — configure `engine.PipelineOpts` and call `engine.RunSearchPipeline`
4. Add one line to `registerTools()` in `register.go`
5. Update tool count in `main.go`

Example (minimal tool, ~20 lines):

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

## Adding a New Direct Scraper

1. Create `internal/engine/direct_<name>.go` — scraper function returning `[]SearxngResult`
2. Add `Direct<Name> bool` to `Config` in `config.go`
3. Add `metrics.Direct<Name>Requests` counter to `metrics.go`
4. Add scraper call inside `SearchDirect()` in `search.go`
5. Add `DIRECT_<NAME>` env var in root `config.go`
6. Create `internal/engine/direct_<name>_test.go` — parser unit tests

All direct scrapers share the same `BrowserClient` (Chrome TLS fingerprint). Results merge into the pipeline before dedup, so overlap with SearXNG is handled automatically.
