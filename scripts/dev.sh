#!/usr/bin/env bash
# Local all-in-one dev stack for Carrier: the unified Go server (machine /v1 +
# browser /api control plane) and the web app (vite, proxying /api and /v1 to
# the Go server). The BFF is gone — plan 02 folded it into the Go binary.
# Ports are "3"-prefixed to dodge common defaults, and any process already
# holding one is killed before (re)starting. Ctrl-C tears the whole stack down.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# ── Ports (override via env) ─────────────────────────────────────────────────
WEB_PORT="${WEB_PORT:-35173}"         # vite dev server (default 5173 → 35173)
CARRIER_PORT="${CARRIER_PORT:-39099}" # unified carrier server (default 8080 → 39099)
DB_PORT="${DB_PORT:-35432}"           # dev Postgres (default 5432 → 35432)
CARRIER_TOKEN="${CARRIER_TOKEN:-dev-carrier-token}"

# Seeded dev login (email/password) so you can sign in immediately.
DEV_USER_EMAIL="${DEV_USER_EMAIL:-dev@carrier.local}"
DEV_USER_PASSWORD="${DEV_USER_PASSWORD:-carrierdev}"

# Persistent dev state (session store, workspaces, plugin artifacts) under
# CARRIER_DATA_DIR; the control-plane DB is Postgres (below), not embedded.
DEV_DIR="$ROOT/.carrier-dev"
DATA_DIR="$DEV_DIR/data"
mkdir -p "$DATA_DIR" "$DEV_DIR/bin"

# Optional: source a root .env (e.g. real GitHub App creds, a real DATABASE_URL)
# if present.
if [ -f "$ROOT/.env" ]; then
  set -a; . "$ROOT/.env"; set +a
fi

# ── Control-plane Postgres (pgvector) ────────────────────────────────────────
# Carrier requires a postgres:// DATABASE_URL (SQLite was removed). If the env
# (or .env) already provides one, use it as-is. Otherwise spin up a disposable
# pgvector container for dev, reused across restarts; `make clean` removes it.
PG_CONTAINER="carrier-dev-pg"
if [ -z "${DATABASE_URL:-}" ]; then
  if ! command -v docker >/dev/null 2>&1; then
    echo "✗ DATABASE_URL is unset and docker is not installed." >&2
    echo "  Start a Postgres (pgvector) and export DATABASE_URL, e.g.:" >&2
    echo "  export DATABASE_URL=postgres://carrier:carrier@localhost:5432/carrier?sslmode=disable" >&2
    exit 1
  fi
  if [ -z "$(docker ps -q -f "name=^${PG_CONTAINER}$" 2>/dev/null)" ]; then
    if [ -n "$(docker ps -aq -f "name=^${PG_CONTAINER}$" 2>/dev/null)" ]; then
      echo "▸ starting existing dev Postgres container (${PG_CONTAINER})"
      docker start "$PG_CONTAINER" >/dev/null
    else
      echo "▸ launching dev Postgres (pgvector/pgvector:pg17) on :${DB_PORT}"
      docker run -d --name "$PG_CONTAINER" \
        -e POSTGRES_USER=carrier -e POSTGRES_PASSWORD=carrier -e POSTGRES_DB=carrier \
        -p "${DB_PORT}:5432" -v carrier-dev-pgdata:/var/lib/postgresql/data \
        pgvector/pgvector:pg17 >/dev/null
    fi
  else
    echo "▸ reusing running dev Postgres container (${PG_CONTAINER})"
  fi
  echo -n "▸ waiting for Postgres to accept connections"
  pg_ready=false
  for _ in $(seq 1 30); do
    if docker exec "$PG_CONTAINER" pg_isready -U carrier -d carrier >/dev/null 2>&1; then
      pg_ready=true; echo " — ready"; break
    fi
    echo -n "."; sleep 1
  done
  if [ "$pg_ready" != true ]; then
    echo
    echo "✗ dev Postgres (${PG_CONTAINER}) did not become ready within 30s — not starting the stack." >&2
    echo "  last container logs:" >&2
    docker logs --tail 20 "$PG_CONTAINER" >&2 2>/dev/null || true
    exit 1
  fi
  export DATABASE_URL="postgres://carrier:carrier@localhost:${DB_PORT}/carrier?sslmode=disable"
else
  echo "▸ using DATABASE_URL from env"
fi

kill_port() {
  local port="$1"
  local pids
  pids="$(lsof -ti "tcp:${port}" 2>/dev/null || true)"
  if [ -n "$pids" ]; then
    echo "▸ freeing port ${port} (killing: ${pids})"
    # shellcheck disable=SC2086
    kill -9 $pids 2>/dev/null || true
  fi
}

echo "▸ freeing ports ${WEB_PORT} ${CARRIER_PORT}"
kill_port "$WEB_PORT"
kill_port "$CARRIER_PORT"

PIDS=()
cleanup() {
  echo
  echo "▸ shutting down dev stack"
  for pid in "${PIDS[@]:-}"; do
    [ -n "${pid:-}" ] && kill "$pid" 2>/dev/null || true
  done
  # Belt and suspenders: free the ports too (kills any orphaned children).
  kill_port "$WEB_PORT"; kill_port "$CARRIER_PORT"
  wait 2>/dev/null || true
}
trap cleanup INT TERM EXIT

# ── Carrier unified server (Go: /v1 machine API + /api control plane) ────────
# Build to a binary first so we own a single killable PID (go run leaves a
# child). In dev the SPA is served by vite (below), not the embedded copy, so
# a plain `go build` (placeholder embed) is fine here.
echo "▸ building carrier server"
go build -o "$DEV_DIR/bin/carrier" ./cmd/carrier
echo "▸ carrier  → http://localhost:${CARRIER_PORT}"
# LLM auth: default is the Anthropic API engine (ANTHROPIC_API_KEY). For a
# no-API-key local run, opt into Codex BYOS with `CARRIER_AUTH=codex make dev`
# (your local ChatGPT subscription token from `codex login`) — LOCAL DEV ONLY.
# Carrier binds to 127.0.0.1 so the BYOS safety guard (loopback-only) is
# satisfied and the runtime is never reachable by other hosts.
CARRIER_ADDR="127.0.0.1:${CARRIER_PORT}" \
CARRIER_TOKEN="$CARRIER_TOKEN" \
DATABASE_URL="$DATABASE_URL" \
CARRIER_DATA_DIR="$DATA_DIR" \
CARRIER_COOKIE_SECRET="${CARRIER_COOKIE_SECRET:-carrier-dev-cookie-secret}" \
DEV_USER_EMAIL="$DEV_USER_EMAIL" \
DEV_USER_PASSWORD="$DEV_USER_PASSWORD" \
CARRIER_PLUGIN_CACHE="$DATA_DIR/plugins" \
CARRIER_AUTH="${CARRIER_AUTH:-}" \
ANTHROPIC_API_KEY="${ANTHROPIC_API_KEY:-}" \
  "$DEV_DIR/bin/carrier" serve &
# ANTHROPIC_BASE_URL (optional proxy) flows through from the env / sourced .env
# above; we deliberately do NOT set it inline, so when it's unset the SDK keeps
# its default endpoint instead of receiving an empty base URL.
# The control-plane lives in Postgres (DATABASE_URL); workspaces, the session
# log, and plugin artifacts default into CARRIER_DATA_DIR
# ($DATA_DIR/{workspaces,sessions,plugins}); CARRIER_PLUGIN_CACHE points the
# wasm loader at the same artifact store the /api marketplace writes.
PIDS+=("$!")

# ── Web (Vite; proxies /api and /v1 → the Go server) ─────────────────────────
echo "▸ web      → http://localhost:${WEB_PORT}  (proxies /api,/v1 → ${CARRIER_PORT})"
( cd "$ROOT/web" && \
  WEB_PORT="$WEB_PORT" \
  CARRIER_PROXY_TARGET="http://localhost:${CARRIER_PORT}" \
  VITE_DEV_EMAIL="$DEV_USER_EMAIL" \
  VITE_DEV_PASSWORD="$DEV_USER_PASSWORD" \
  pnpm --filter @carrier/web dev ) &
PIDS+=("$!")

echo
echo "▸ stack up. open  →  http://localhost:${WEB_PORT}   (Ctrl-C to stop everything)"
echo "▸ dev login       →  ${DEV_USER_EMAIL} / ${DEV_USER_PASSWORD}"
wait
