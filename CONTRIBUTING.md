# Contributing to go-search

go-search is licensed under the [AGPL-3.0](LICENSE). By contributing you agree that your
contribution is licensed under the same terms.

## Build and run

You need Go 1.27.3 or newer (see `go.mod`); dependencies are vendored.

```sh
make build                      # bin/oxerrand
LLM_API_KEY=... ./bin/oxerrand # HTTP MCP server on MCP_PORT (default 8899)
./bin/oxerrand --stdio         # stdio transport
```

Configuration is environment variables only; see the table in [README.md](README.md) and the
per-source switches in [CLAUDE.md](CLAUDE.md).

## Test and the gate

```sh
GOWORK=off go test ./...        # quick loop
make preflight                  # the merge gate
make lint                       # golangci-lint
```

`make preflight` runs gostall (install it with `go install github.com/erfanmomeniii/gostall/cmd/gostall@v1.0.0`),
`gofmt -l`, `go vet ./...`, `go build ./...` and `go test -race -count=1 ./...`. CI runs the same
target on the self-hosted runner, plus golangci-lint on the issues a change introduces. Tests run in
CI and are never skipped to get green. A pull request that changes only documents skips the heavy
job automatically.

`make eval` replays the golden research set in `cmd/eval/golden.jsonl` against a running
go-search (`GOSEARCH_URL`) and needs the judge credentials (`LLM_API_BASE`, `LLM_API_MODEL`). It
runs nightly in CI; run it yourself when a change touches ranking or the research pipeline.

## Dependencies

`vendor/` is committed and the container build uses `-mod=vendor`. After changing `go.mod`, run
`go mod vendor` and commit the result.

## Commits

[Conventional Commits](https://www.conventionalcommits.org/): `feat`, `fix`, `perf`, `refactor`,
`docs`, `deps` and `revert` appear in the changelog; `chore`, `ci`, `test`, `build` and `style` are
hidden. Use `!` or a `BREAKING CHANGE:` footer for a breaking change. release-please reads the
messages, opens the release pull request and tags the release; do not tag, edit `CHANGELOG.md` or
change the version by hand.

## Pull requests

- One change per pull request. State what changed, why and how you tested it (the template asks).
- Add or update tests for behaviour changes. Adding an MCP tool means a `tool_<name>.go`, a line in
  `register.go`, and an entry in the tool tables of README.md and CLAUDE.md.
- Add a row to [docs/INDEX.md](docs/INDEX.md) when you add a document.
- No secrets or tokens in code, tests, fixtures or logs; keys come from the environment.

## Conduct and security

Participation is covered by the [Code of Conduct](CODE_OF_CONDUCT.md). Report vulnerabilities
privately as described in [SECURITY.md](SECURITY.md).
