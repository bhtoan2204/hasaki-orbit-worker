# hasaki-orbit-worker (platform-go)

The Go module of Hasaki Orbit, split out of hasaki-orbit-core. Paths below that start with `src/`, `test/`, `docs/`
or `migrations/`, and every `npm` command, belong to hasaki-orbit-core: keep both checkouts side by side
(`../hasaki-orbit-core`). Core never builds or starts this service; it calls it over HTTP, and its tests build it from `../hasaki-orbit-worker`.

Go backend of the platform. Modules: semantic retrieval over `knowledge_items` with pgvector
(ADR `docs/architecture/adr/0001-go-backend-semantic-retrieval.md`, contract `contracts/retrieval-v1.schema.json`,
examples in `contracts/examples/`), code intelligence indexing (ADR
`docs/architecture/adr/0002-go-code-intelligence-indexing.md`, contract `contracts/code-intelligence-v1.schema.json`)
read-only engineering analytics dashboards (ADR `docs/architecture/adr/0003-go-analytics.md`, contract
`contracts/analytics-v1.schema.json`) and durable background jobs, starting with production error scans (ADR
`docs/architecture/adr/0004-go-background-workers.md`, contract `contracts/prod-errors-v1.schema.json`).

```
cmd/platform-go/          wiring, signals, graceful shutdown
internal/platform/        config, pgxpool, OpenTelemetry, bearer auth, request deadline, /healthz /readyz
internal/retrieval/       http.go → service.go → store.go; worker.go (queue consumer); chunk.go; secrets.go
internal/retrieval/embed/ Ollama and OpenAI-compatible embedding clients
internal/codeintelligence/ index.go (job) → git.go, extract.go (tree-sitter), store.go; jstext.go (JS string rules);
                          grammar/sql (vendored generated parser); testdata/parity (TypeScript golden)
internal/analytics/       http.go → service.go (read-only pool, slots, node-postgres value mapping);
                          execution.go (usage, performance, workflows), health*.go, options.go
cmd/platform-supervise/   per-process launcher (ADR 0005): `platform-supervise [flags] -- command args`
internal/supervise/       cgroup leaf + limits, process-tree fallback (subreaper, pidfds), admission, report, OTel
internal/worker/          durable job runner: bounded pool, wake/poll, lease keeper, backoff, retry budget, rate limits
internal/proderrors/      production error scan job: store.go (claim, fence, publish), gateway.go (TypeScript provider
                          gateway client), merge.go (grouping, TypeScript golden in testdata/), scan.go
internal/testutil/        deterministic embedding provider emulator for tests and benchmarks
```

The schema (`retrieval.*`, migration `084_semantic_retrieval.sql`) is created only by the TypeScript migration
runner. The binary refuses to start below schema version 84.

## Run locally

Requires Go 1.26 with a C compiler (CGO: the tree-sitter grammars), a migrated database (`npm start` migrates on boot) and an embedding provider
(`ollama pull bge-m3`, or the `ollama` compose service).

```sh
cp .env.example .env    # or, for a local core: (in hasaki-orbit-core) npm run -s worker:env > ../hasaki-orbit-worker/.env
make run                # builds bin/platform-go and bin/platform-supervise, then runs platform-go with .env
```

Nothing in hasaki-orbit-core builds or starts this service: start it yourself (`make run`, the Docker image, or a
process manager). `make build` also produces `bin/platform-supervise`, the process launcher core runs in front of its
agent and verification commands. `make help` lists every target (`test`, `test-race`, `test-integration`, `check`,
`vuln`, `docker`, ...).

```sh
curl -s localhost:4646/readyz
curl -s -H "Authorization: Bearer $RETRIEVAL_INTERNAL_TOKEN" localhost:4646/internal/v1/retrieval/status
curl -s -H "Authorization: Bearer $RETRIEVAL_INTERNAL_TOKEN" -H 'X-Request-Timeout-Ms: 800' \
  -d '{"owner_id":1,"query":"order confirmation deadline","top_k":10,"min_similarity":0.35}' \
  localhost:4646/internal/v1/retrieval/search
```

```sh
curl -s -H "Authorization: Bearer $RETRIEVAL_INTERNAL_TOKEN" -H 'X-Request-Timeout-Ms: 15000' \
  -d '{"scope":{"owner_id":1,"all":false},"prod_namespaces":[],"filters":{"from":"2026-11-01","to":"2026-11-08",
  "timezone":"Asia/Bangkok","bucket":"day","provider":null,"model":null,"user":null,"workflow":null,"repository":null,
  "project":null,"service":null,"namespace":null,"severity":null,"incident_status":null,"environment":null,
  "group_by":"provider","page":1,"page_size":25}}' localhost:4646/internal/v1/analytics/usage
curl -s -H "Authorization: Bearer $RETRIEVAL_INTERNAL_TOKEN" localhost:4646/internal/v1/analytics/stats
```

Without pgvector the worker still indexes (embeddings are stored as `real[]`) and search answers
`503 {"code":"vector_unavailable"}`.

## Sandbox daemon (`platform-sandboxd`)

For a containerised installation: hasaki-orbit-core is the control plane (database, auth secret, scheduler) and
executes nothing; `platform-sandboxd` runs in its own container, without those secrets, and executes what core asks
over a Unix socket on a volume the two share (`internal/sandboxd`). No network listener, no token: access is the
socket file's permission.

```sh
bin/platform-sandboxd --socket /run/orbit/sandboxd.sock --root /data    # or PLATFORM_SANDBOX_SOCKET / PLATFORM_SANDBOX_ROOTS
```

- `exec`: one connection per command, with stdin, stdout and stderr streamed both ways. The command's environment is
  exactly what the request carries. With launcher flags it runs under `internal/supervise` (rlimits, admission,
  process-tree cleanup, report). Closing the connection stops the command and everything it started.
- Ephemeral files: a request may carry files (a git credential, a provider login). They are created 0600 in a private
  directory of that request (`@@SANDBOX_FILES@@` in argv and environment values) and removed before the result is sent.
- `capabilities`: whether bubblewrap can create a nested sandbox in this container. When the container runtime blocks
  unprivileged user namespaces it cannot, and commands run without one: the container (no capabilities, no route to
  the database) is then the boundary. `--privileged` is never required.
- `inside`: live processes whose working directory is below given paths (core's recovery cannot see this container's
  `/proc`).
- Commands start only below `--root` (symlinks resolved).

Core uses it when `PLATFORM_SANDBOX_SOCKET` is set there; unset, core starts processes itself as before.

## Test

```sh
go test ./...                         # unit + contract tests; integration tests skip without a database
scripts/test-integration.sh            # throwaway PG17 clusters (with and without pgvector), migrated by
                                       # hasaki-orbit-core (checkout next to this one, or ORBIT_CORE_DIR),
                                       # then go test -p 1 ./...
scripts/test-integration.sh -run '^$' -bench . -benchtime 100x ./internal/retrieval/
```

The script uses `PG_VECTOR_BIN` / `PG_PLAIN_BIN` (PostgreSQL `bin` directories, defaults point at the local Nix
store) and `GO`. Integration tests read `PLATFORM_GO_TEST_DATABASE_URL` and `PLATFORM_GO_TEST_NOVECTOR_DATABASE_URL`
and truncate `users` and `knowledge_items`: never point them at a real database. Benchmark results:
`docs/benchmarks/retrieval-go.md`.

## Build

`make build` writes `bin/platform-go` and `bin/platform-supervise` (CGO, `-trimpath`); `make docker` builds the image.

## Analytics parity

`test/analytics-go.integration.ts` loads every dashboard through a real platform-go and compares it with the
TypeScript engine on the same database (fixtures and a generated dataset, owner and support scopes, time zones
including a DST change, pagination, empty ranges), plus fallback, timeout, cancellation and contract checks.
Engine benchmark: `npm run bench:analytics` (isolated local database; `BENCH_DB_LATENCY_MS=20` adds latency).

## Code intelligence parity

The Go extractor must match the TypeScript one byte for byte (shared index). Compare a whole repository:

```sh
node src/cli/codeIndexParity.ts repo ~/src/oms-src/oms-api HEAD /tmp/oms-api.jsonl
CODE_INDEX_PARITY_REPO=~/src/oms-src/oms-api CODE_INDEX_PARITY_DUMP=/tmp/oms-api.jsonl \
  go test -run TestParityRepository ./internal/codeintelligence/
```

After an intended extraction change, update both extractors and regenerate `testdata/parity/golden.jsonl`
(`node src/cli/codeIndexParity.ts files ../hasaki-orbit-worker/internal/codeintelligence/testdata/parity/src <golden>`).
Engine benchmark: `npm run bench:code-index -- <checkout>...` (isolated local database).

## Knowledge scan parity

`internal/knowledge` reproduces the importer's text rules (JavaScript semantics): `testdata/text-golden.json` is what
the TypeScript functions compute on edge cases. After an intended change to a rule in `src/knowledge/importer.ts`,
port it, bump `KNOWLEDGE_SCAN_VERSION` / `ScanVersion` together and regenerate the golden:

```sh
node --disable-warning=ExperimentalWarning --import ./test/env.ts test/fixtures/knowledgeTextGolden.ts
```

`test/knowledge-import-go.integration.ts` compares both engines end to end (discovery, reports, registry, embedding
eligibility). Engine benchmark: `npm run bench:knowledge-import` (isolated local database).

## Docker

```sh
docker compose --profile go up -d --build platform-go
```

Debian bookworm-slim image (CGO binary, git for indexing), non-root, `GOMEMLIMIT=256MiB`, published on
`127.0.0.1:4646` only. Indexing receives absolute paths: compose mounts `~/src` and `~/.claude-task-platform`
read-only at the same paths. Compose sets
`DATABASE_URL` to the `postgres` service (image `pgvector/pgvector:pg17`) and `EMBEDDING_URL` to the `ollama`
service; the rest comes from `.env` (at least `RETRIEVAL_INTERNAL_TOKEN`). Indexing, code search and knowledge scans in
the container need `PLATFORM_TRUSTED_ROOTS` in `.env` (the mounted paths, e.g. `/home/<user>/src:/home/<user>/.claude-task-platform`);
without it they answer 503 — search and scans then fall back to the TypeScript engines; indexing jobs fail (and
retry) with that message, since an indexing job never reads outside the trusted roots.

## Environment

| Variable | Default | Notes |
|---|---|---|
| `PLATFORM_GO_ADDR` | `127.0.0.1:4646` | must be loopback unless `PLATFORM_GO_ALLOW_NONLOOPBACK=true` (container only) |
| `DATABASE_URL` | required | |
| `DATABASE_POOL_MAX` | `4` | 1–16 |
| `RETRIEVAL_INTERNAL_TOKEN` | required | ≥ 32 characters; `Authorization: Bearer` on `/internal/*` |
| `REQUEST_TIMEOUT_MAX_MS` | `2000` | request deadline = min(`X-Request-Timeout-Ms`, this) |
| `PLATFORM_TRUSTED_ROOTS` | empty | `:`-separated directories indexing, code search and knowledge scans may read below (ADR 0002, 0006, 0007); set by the supervising server; empty → those endpoints answer 503 |
| `EMBEDDING_PROVIDER` | `ollama` | `ollama` or `openai` (any OpenAI-compatible `/v1/embeddings`) |
| `EMBEDDING_URL` | `http://127.0.0.1:11434` | `https://api.openai.com` for `openai` |
| `EMBEDDING_MODEL` | `bge-m3` | |
| `EMBEDDING_DIMS` | `1024` | every returned vector is checked |
| `EMBEDDING_API_KEY` | | required for `openai` |
| `EMBEDDING_REMOTE_AUTHORIZED` | | must be `true` for `openai` or a non-loopback `EMBEDDING_URL`, else startup fails |
| `EMBEDDING_CONCURRENCY` | `2` | concurrent embedding requests of the worker |
| `EMBEDDING_BATCH` | `16` | texts per embedding request; the worker claims 2× this many sources at a time |
| `WORKER_ENABLED` | `true` | |
| `CODE_INDEX_PARSE_WORKERS` | `0` | parse goroutines per indexing job; 0 = half the cores, at most 4 |
| `CODE_INDEX_JOBS` | `1` | indexing jobs at a time (callers beyond it wait: backpressure) |
| `ANALYTICS_MAX_CONCURRENT` | `2` | 1–8: connections of the separate read-only analytics pool = statements at once |
| `ANALYTICS_TIMEOUT_MS` | `15000` | analytics request deadline (slot wait included) and the pool's `statement_timeout` |
| `PROD_ERRORS_ENGINE` | `typescript` | `go`: claim and run production error scans (requires `PLATFORM_INTERNAL_URL`); the platform always passes `go` |
| `PLATFORM_INTERNAL_URL` | | loopback URL of the supervising platform server (its provider gateway); set by the supervisor |
| `PROD_SCAN_WORKERS` | `1` | 1–4 scans at once |
| `PROD_SCAN_POLL_MS` | `60000` | fallback claim poll; TypeScript wakes the runner when it queues a scan |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | | enables OTLP/HTTP traces and metrics (standard `OTEL_*` variables apply) |

The model id stored with every embedding is `<provider>/<model>@<dims>`. Changing any part re-queues every eligible
source at startup; rows of the previous model are removed per source once the new model has handled it.
