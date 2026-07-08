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

## Trigger layer

On top of those surfaces sits the trigger layer (`plans/03-webhook-ingress.md`):
external events become headless agent runs without a human in the loop.

```
inbound webhook  →  delivery (durable)  →  router  →  headless run
                                              ↑
                          cron tick ──────────┤   (same run-creation path,
                     POST /v1/runs  ──────────┘    different trigger_source)
```

- **Webhook ingress** mounts at `/v1/webhooks/{provider}/{sourceId}`
  (`internal/api/webhooks.go`), ahead of the `/v1/` machine API. The handler
  reads the raw body, verifies the provider signature (GitHub / Sentry /
  generic, stdlib HMAC only) **before parsing anything**, persists a `delivery`
  row, and returns a 2xx inside the provider's deadline. An async worker then
  dedups, evaluates filters, and — on a match — creates a run. Deliveries are
  durable: on boot the worker re-enqueues anything left unclassified, so carrier
  owns re-processing rather than relying on provider redelivery.
- **Cron** (`internal/api/cron.go` + a self-written 5-field parser in
  `cronspec.go`, zero third-party dependency) fires enabled cron automations on
  their schedule straight into the same run-creation path.
- The run-creation path itself (`launchRun`) is shared by webhook, cron, and
  `/v1/runs`; it reuses `assembleSessionOptions` + `rt.Open` — the same pieces
  `handleCreateSession` uses — and never reimplements `Server.Open`.

This adds a **third auth model** to the two above:

| Surface | Auth |
|---|---|
| `/v1/*` machine API | `Authorization: Bearer $CARRIER_TOKEN` |
| `/api/*` browser control plane (incl. automation/source/key admin) | signed httpOnly cookie |
| `/v1/webhooks/*` inbound | the request **signature** (per-source HMAC secret) — no bearer/cookie |
| `/v1/runs` programmatic runs | `Authorization: Bearer <api key>` (SHA-256-hashed, scoped `runs:write` / `runs:read`) |

See `docs/webhooks.md` for provider signatures, filter/dedup/policy syntax, the
cron grammar, and the no-retry contract.

## Component map

| Package | Role |
|---|---|
| `cmd/carrier` | entrypoint: wires everything below, owns env resolution and the root mux |
| `internal/server` | runtime HTTP surface (`/v1`): session lifecycle, input, interrupt, approvals, SSE hub with per-session fan-out and history replay |
| `internal/api` | browser control plane (`/api`): cookie auth, authz (membership roles), orgs/projects/sessions/runs routes, config assembly, plugin marketplace + ed25519 attestation, usage; also the trigger layer — `/v1/webhooks/*` ingress, the async delivery router, the cron scheduler, and the `/v1/runs` api-key surface |
| `internal/cp` | control-plane store: `database/sql` over Postgres (pgx; the `pgvector/pgvector` image is recommended for the Context Engine), idempotent boot-time DDL, plus `Workspace` (project base provisioning + per-session working-copy forks) |
| `internal/store` | runtime session log: append-only JSONL per session + a `SessionMeta` index; the durable half of every Flight |
| `internal/webui` | the embedded SPA and its fallback router |
| `internal/flight`, `internal/tower`, `internal/engine`, `internal/tool`, `internal/bay`, … | the agent runtime itself — see the top-level `README.md` layout table |

## Data directory

Everything durable defaults under one root, `$CARRIER_DATA_DIR`:

```
$CARRIER_DATA_DIR/
  sessions/      runtime session log store (index.json + per-session JSONL logs)
  workspaces/    project bases + per-session working copies (unless WORKSPACE_ROOT)
  plugins/       content-addressed plugin WASM artifacts, "sha256-<hex>" filenames
                 (unless PLUGIN_ARTIFACTS_ROOT)
```

The control-plane database is **not** here — it lives in Postgres (see
`DATABASE_URL` below). If `CARRIER_DATA_DIR` is unset the server falls back to
`os.TempDir()/carrier` and logs a warning — fine for a scratch run, not durable.

## DATABASE_URL — Postgres required

The control-plane store is **Postgres-only**; SQLite has been removed (runtime
and tests). `DATABASE_URL` is **required** and `internal/cp.Open` accepts only a
`postgres://` (or `postgresql://`) URL — any other value (including empty)
fails startup with a clear error. The `pgvector/pgvector:pg17` image is
recommended so the Context Engine's `CREATE EXTENSION vector` (plan 04) works
without swapping images; `docker-compose.yml` at the repo root wires exactly
this (a `carrier` service + a healthchecked `postgres` service on that image).

The schema (`internal/cp/schema.go`, all-TEXT primary keys, RFC3339 TEXT
timestamps) is bootstrapped idempotently on every open via pgx's `database/sql`
driver.

### Tests require Docker

Control-plane tests (`internal/cp`, `internal/api`) spin up a throwaway
`pgvector/pgvector:pg17` container via **testcontainers-go**
(`internal/cptest`), one per test binary, and hand each test its own
freshly-created database for isolation. Running them therefore requires a
working Docker daemon. If Docker is unavailable, set `TEST_DATABASE_URL` to a
reachable base `postgres://` URL and the harness will create/drop its per-test
databases there instead; with neither, the DB-backed tests skip. testcontainers
is a test-only dependency — it is never linked into the `cmd/carrier` binary.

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
environment variable list, and `docs/webhooks.md` for the trigger layer
(webhook providers, filters, dedup, policies, cron, and the `/v1/runs` API).
