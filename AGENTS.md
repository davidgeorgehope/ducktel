# Agents

ducktel is one Go binary. It receives OTLP/HTTP, writes Parquet, and queries that Parquet with embedded DuckDB.

To query stored telemetry, use [llms.txt](llms.txt). That file lists the MCP tools and the CLI commands. Argument details are in [skills/ducktel/SKILL.md](skills/ducktel/SKILL.md).

## Build

```bash
go build -o ducktel ./cmd/ducktel
```

The DuckDB bindings use CGo. You need a C compiler. The Go version is the `go` line in `go.mod`.

The container image is linux/amd64 only. `go-duckdb` vendors a glibc `libduckdb.a` for that architecture. See `Containerfile`.

## Test

CI in `.github/workflows/ci.yml` runs these commands, in this order.

```bash
go build ./...
go vet ./...
gofmt -l .
go test -race -count=1 -timeout 5m ./...
node --check web/dashboard/*.js
node --test web/dashboard/*.test.mjs
```

The `analyze` job pins `staticcheck`, `govulncheck`, and `deadcode -test`, then runs a bounded fuzz pass. `govulncheck` scans the toolchain from the `go` line in `go.mod`.

```bash
go test -fuzz=FuzzDecodeOTLP -run='^$' -fuzztime=10s -timeout 3m ./internal/receiver
go test -fuzz=FuzzContentEncoding -run='^$' -fuzztime=10s -timeout 3m ./internal/receiver
```

`gofmt -l .` must print nothing. Compaction tests are the slow part of `go test`.

`make tla` model-checks the flush commit, the compaction reader view, and the tenant filter. It needs Java 21. The specs and the command are in [skills/formal-verification/SKILL.md](skills/formal-verification/SKILL.md). CI runs the same command.

`go test ./...` runs `internal/agenteval`. That package seeds data with `testharness.EmitBatch` and checks every MCP tool against the records the generator emitted. `flush_buffer` is included only when a flush URL is configured. `internal/agenteval/baseline.json` records the maximum payload of each scripted call. A larger payload fails the test.

The `-llm` flag runs an xAI agent loop. It accepts grok models only, reads `XAI_API_KEY`, and reads optional `XAI_MODEL` (default `grok-4`). Do not set `-llm` in CI.

The dashboard has no build step and no npm install.

## Layout

- `cmd/ducktel` holds the cobra commands (`serve`, `query`, `traces`, `logs`, `metrics`, `schema`, `services`, `saved`, `testdata`, `mcp`).
- `internal/receiver` accepts OTLP/HTTP and converts it to the writer structs.
- `internal/writer` buffers records, writes Parquet, deletes old date directories, and compacts past days.
- `internal/query` opens DuckDB and defines the `traces`, `logs`, and `metrics` views.
- `internal/feedback` validates an agent feedback report, stores it as one log, and optionally sends one sink.
- `internal/telemetry` is the query behavior. MCP and the dashboard API both call it. `ListFeedback` is the feedback list query.
- `internal/events` is the in-memory tenant ring for MCP events.
- `internal/mcp` registers the MCP tools and adapts their arguments. It also adapts the Events extension.
- `internal/webapi` registers the `/api` routes.
- `internal/httpauth` checks bearer tokens, and HTTP Basic (password = the token) on the dashboard and `/api`.
- `internal/savedquery` stores SQL saved queries in `saved_queries.json` and tenant-scoped MCP saved queries in `mcp_saved_queries.json`.
- `internal/cli` formats CLI results as json, table, or csv.
- `internal/testharness` generates the synthetic OTLP that `ducktel testdata` sends.
- `web/dashboard` is the static dashboard. `web/webui.go` embeds it.
- `skills/ducktel` is the agent skill and the schema and SQL references.
- `skills/formal-verification` is the TLA+ check for flush commits, the compaction reader view, and tenant filters. `specs/tla` holds the specs. `scripts/tla/check.sh` runs them.

## Conventions

Put a change to query results in `internal/telemetry`. Keep `internal/mcp` and `internal/webapi` as adapters. Both surfaces should keep calling the same core function.

Tools stay generic. Do not teach a tool what a particular attribute key means. `tenant` is the exception. Every query tool requires it, and every query filters on the `tenant.id` resource attribute. `list_tenants` takes no tenant and returns only tenant ids. `list_services`, `list_metric_names`, and `list_attribute_keys` require `tenant`.

Timestamps stored in Parquet are Unix microseconds.

One `ducktel serve` process owns a data directory. A second process for that directory exits instead of writing the same files.

When you add, remove, or rename a tool, change `Register` in `internal/mcp/server.go`. Put the same names in `llms.txt`, `README.md`, `skills/ducktel/SKILL.md`, and `ducktel mcp --help`.

`submit_feedback` is always registered. `save_query` will not store it. `flush_buffer` is registered only when a flush URL is configured. Document that condition with the tool. Do not describe it as always present, and do not drop it.

`sql_query` is read-only ad-hoc SQL over the tenant views `spans`, `logs`, and `metrics`. `ducktel saved` accepts and runs only the same read-only shape, over `traces`, `logs`, and `metrics`. `ducktel query` is still unsandboxed. The tool is always registered.

What is still absent is listed in [PLAN.md](PLAN.md). Do not document a feature that is not on `main`.
