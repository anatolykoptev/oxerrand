BINARY = bin/oxerrand
SERVICE = oxerrand
GOSTALL_VERSION := v1.0.0
GOSTALL := $(shell command -v gostall 2>/dev/null || echo $$(go env GOPATH)/bin/gostall)

.PHONY: preflight gostall build clean lint

.PHONY: gostall

# Uses -lockorder -missingunlock -starvation only; -waitgroup -channel -livelock
# excluded (intra-procedural false positives on defer wg.Done() in goroutines,
# signal.Notify channels, and test spin loops).
gostall:
	@[ -x "$(GOSTALL)" ] || { echo "gostall not installed: run scripts/install-gostall.sh (gostall $(GOSTALL_VERSION) built against a current x/tools)"; exit 1; }
	@echo "==> gostall"
	GOWORK=off "$(GOSTALL)" -lockorder -missingunlock -starvation ./...

preflight: gostall
	@echo "==> gofmt -l (vendor/ excluded — upstream code, never reformatted)"
	@dirty=$$(gofmt -l . | grep -v '^vendor/' || true); 	  if [ -n "$$dirty" ]; then 	    echo "FAIL: gofmt -- the following files are not formatted (run: gofmt -w <file>):"; 	    echo "$$dirty"; 	    exit 1; 	  fi
	@echo "==> go vet ./..."
	GOWORK=off go vet ./...
	@echo "==> go build ./..."
	GOWORK=off go build ./...
	@echo "==> go test -race -count=1 ./..."
	GOWORK=off go test -race -count=1 ./...

build:
	GOWORK=off go build -o $(BINARY) .

# Golden-set eval (issue #269, docs/eval.md): ~20-query run against a live
# oxerrand REST bridge, gated on point coverage vs cmd/eval/baseline.json.
# Needs GOSEARCH_URL (default http://127.0.0.1:8890; local targets need
# EVAL_ARGS=--allow-any-target, only http://10.x.x.x:PORT is allowed otherwise).
# EVAL_DEPTH sets the research depth (read by the binary, never word-split). The nightly workflow
# passes EVAL_ARGS="--judge llm", which needs LLM_API_BASE, LLM_MODEL and
# (for keyed proxies) LLM_API_KEY. Without --judge the default is jeff (JEFF_URL).
eval:
	GOWORK=off go run ./cmd/eval --target-url "$${GOSEARCH_URL:-http://127.0.0.1:8890}" --golden cmd/eval/golden.jsonl $${EVAL_ARGS}

lint:
	GOWORK=off golangci-lint run ./...

clean:
	rm -f $(BINARY)
