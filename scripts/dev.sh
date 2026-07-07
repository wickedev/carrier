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
CARRIER_TOKEN="${CARRIER_TOKEN:-dev-carrier-token}"

# Seeded dev login (email/password) so you can sign in immediately.
DEV_USER_EMAIL="${DEV_USER_EMAIL:-dev@carrier.local}"
DEV_USER_PASSWORD="${DEV_USER_PASSWORD:-carrierdev}"

# Persistent dev state (control-plane SQLite, session store, workspaces,
# plugin artifacts) — all under CARRIER_DATA_DIR, no separate database.
DEV_DIR="$ROOT/.carrier-dev"
DATA_DIR="$DEV_DIR/data"
mkdir -p "$DATA_DIR" "$DEV_DIR/bin"

# Optional: source a root .env (e.g. real GitHub App creds) if present.
if [ -f "$ROOT/.env" ]; then
  set -a; . "$ROOT/.env"; set +a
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
# Workspaces, the control-plane DB, and plugin artifacts all default into
# CARRIER_DATA_DIR ($DATA_DIR/{workspaces,carrier.db,plugins}); CARRIER_PLUGIN_CACHE
# points the wasm loader at the same artifact store the /api marketplace writes.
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
