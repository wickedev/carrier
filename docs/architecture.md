# Carrier Architecture — the unified server

Carrier ships as **one Go binary** (`cmd/carrier`, built by `scripts/build.sh`)
that hosts the agent runtime, the browser control plane, and the web UI. There
is no separate BFF process and no external database requirement — the TS BFF
was absorbed in plan 02 (`plans/02-unified-server.md`) and deleted.

## API surfaces

One `http.Server`, three surfaces, routed by path prefix (`cmd/carrier/main.go`):

| Prefix | Audience | Auth | Served by |
|---|---|---|---|
| `/v1/*` | machines (CI, scripts, other services) | `Authorization: Bearer $CARRIER_TOKEN` | `internal/server` |
| `/api/*` | the browser SPA | signed httpOnly cookie (HMAC-SHA256, `CARRIER_COOKIE_SECRET`) | `internal/api` |
| `/` | humans | none (static assets) | `internal/webui` |

- **`/v1`** is the machine session API: create sessions, submit input, answer
  approvals, stream events over SSE with history replay. Its semantics predate
  the unification and were deliberately left unchanged.
- **`/api`** is the control plane ported from the BFF: auth (GitHub OAuth +
  seeded dev login), orgs/memberships, projects, sessions, runs, the per-scope
  config layers, the plugin marketplace, and usage. It calls the runtime
  **in-process** — no HTTP hop, no relay.
- **`/`** serves the built SPA (`web/apps/web/dist`, copied into
  `internal/webui/dist` and compiled in with `go:embed`) with fallback routing
  so client-side routes deep-link. A committed placeholder `index.html` keeps a
  plain `go build ./...` working without a web build.

## Component map

| Package | Role |
|---|---|
| `cmd/carrier` | entrypoint: wires everything below, owns env resolution and the root mux |
| `internal/server` | runtime HTTP surface (`/v1`): session lifecycle, input, interrupt, approvals, SSE hub with per-session fan-out and history replay |
| `internal/api` | browser control plane (`/api`): cookie auth, authz (membership roles), orgs/projects/sessions/runs routes, config assembly, plugin marketplace + ed25519 attestation, usage |
| `internal/cp` | control-plane store: `database/sql` over embedded SQLite (modernc) or Postgres (pgx), idempotent boot-time DDL, plus `Workspace` (project base provisioning + per-session working-copy forks) |
| `internal/store` | runtime session log: append-only JSONL per session + a `SessionMeta` index; the durable half of every Flight |
| `internal/webui` | the embedded SPA and its fallback router |
| `internal/flight`, `internal/tower`, `internal/engine`, `internal/tool`, `internal/bay`, … | the agent runtime itself — see the top-level `README.md` layout table |

## Data directory

Everything durable defaults under one root, `$CARRIER_DATA_DIR`:

```
$CARRIER_DATA_DIR/
  sessions/      runtime session log store (index.json + per-session JSONL logs)
  carrier.db     control-plane SQLite database (unless DATABASE_URL is set)
  workspaces/    project bases + per-session working copies (unless WORKSPACE_ROOT)
  plugins/       content-addressed plugin WASM artifacts, "sha256-<hex>" filenames
                 (unless PLUGIN_ARTIFACTS_ROOT)
```

If `CARRIER_DATA_DIR` is unset the server falls back to `os.TempDir()/carrier`
and logs a warning — fine for a scratch run, not durable.

## DATABASE_URL dual mode

`internal/cp.Open` accepts either form:

- **unset / a file path** → embedded SQLite at `$CARRIER_DATA_DIR/carrier.db`
  (modernc.org/sqlite, CGO-free; WAL + busy_timeout + foreign keys). The
  default; zero external dependencies.
- **`postgres://` / `postgresql://`** → external Postgres via pgx's
  `database/sql` driver.

The schema is dialect-neutral (`internal/cp/schema.go`, all-TEXT primary keys,
RFC3339 TEXT timestamps) and bootstrapped idempotently on every open; dialect
differences are confined to placeholder rebinding.

## Session identity invariant

A session has **one id everywhere**: the control-plane `session` row id **is**
the runtime sid (`internal/server.Open` adopts it). There is no mapping column
and no healing job. When input arrives for a session whose Flight died with a
previous process, `internal/api` resumes it **on demand**: it rebuilds a Flight
for the same sid from the durable Store (log replay to the last checkpoint),
over the same working copy, coalesced per sid with `singleflight`. This is what
replaced the BFF's `ensureCarrierSession` healing loop.

## Local development

`make dev` (`scripts/dev.sh`) builds and runs the Go server on `:39099` and a
vite dev server on `:35173` that proxies `/api` and `/v1` to it — in dev the
SPA is served by vite, not the embedded copy. `make build` (`scripts/build.sh`)
produces the release binary `bin/carrier` with the SPA embedded.

See `docs/persistence.md` for the restart/recovery contract and the full
environment variable list.
