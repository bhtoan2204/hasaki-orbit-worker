# hasaki-orbit-worker: platform-go (the Go service) and platform-supervise (the process launcher).
# `make` or `make help` lists the targets. CGO is required: the tree-sitter grammars are C.

export CGO_ENABLED := 1
GO ?= go
BIN := bin
IMAGE ?= hasaki-orbit-platform-go
RACE_UNIT := ./internal/supervise/ ./internal/sandboxd/ ./internal/worker/ ./internal/knowledge/ ./internal/jsstr/

.DEFAULT_GOAL := help
.PHONY: help build run test test-race test-integration vet fmt fmt-check vuln check docker clean

help: ## List the targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-z-]+:.*## / {printf "  %-18s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build bin/platform-go, bin/platform-supervise and bin/platform-sandboxd
	$(GO) build -trimpath -o $(BIN)/ ./cmd/platform-go ./cmd/platform-supervise ./cmd/platform-sandboxd

run: build ## Run platform-go with the settings in .env (see .env.example)
	@[ -f .env ] || { echo ".env is missing: copy .env.example, or run 'npm run -s worker:env > ../hasaki-orbit-worker/.env' in hasaki-orbit-core" >&2; exit 2; }
	@set -a; . ./.env; set +a; exec $(BIN)/platform-go

test: ## Unit and contract tests (integration tests skip without a database)
	$(GO) test ./...

test-race: ## The race-detector runs CI does
	$(GO) test -race $(RACE_UNIT)
	$(GO) test -race -run 'Search|Locale|QueryTerms|SortHits|Contract|AllowedRoots|IndexJobs' ./internal/codeintelligence/

test-integration: ## Tests against throwaway PostgreSQL clusters migrated by hasaki-orbit-core (ARGS="..." for go test)
	scripts/test-integration.sh $(ARGS)

vet: ## go vet
	$(GO) vet ./...

fmt: ## Format the sources (fixtures under testdata are left alone)
	gofmt -w cmd internal/*/*.go internal/retrieval/embed internal/codeintelligence/grammar

fmt-check: ## Fail when a source file is not gofmt-formatted
	@out=$$(gofmt -l cmd internal | grep -v /testdata/ || true); [ -z "$$out" ] || { echo "not formatted:"; echo "$$out"; exit 1; }

vuln: ## govulncheck, failing only on reachable vulnerabilities outside govulncheck-allowlist.json
	node --disable-warning=ExperimentalWarning scripts/govulncheck-gate.ts

check: fmt-check vet test ## What to run before a commit

docker: ## Build the platform-go image
	docker build -t $(IMAGE) .

clean: ## Remove build output
	rm -rf $(BIN)
