#!/usr/bin/env bash
# Single-binary build for Carrier (plan 02 Phase U5): build the web SPA, copy
# the bundle into internal/webui/dist (go:embed cannot reach outside its
# package directory), then compile the Go binary that embeds it.
#
#   scripts/build.sh            → bin/carrier
#   OUT=/somewhere scripts/build.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

OUT="${OUT:-$ROOT/bin/carrier}"
EMBED_DIR="$ROOT/internal/webui/dist"

echo "▸ building web SPA (@carrier/web)"
( cd "$ROOT/web" && pnpm --filter @carrier/web build )

echo "▸ staging bundle → internal/webui/dist"
rm -rf "$EMBED_DIR"
mkdir -p "$(dirname "$EMBED_DIR")"
cp -R "$ROOT/web/apps/web/dist" "$EMBED_DIR"

echo "▸ building carrier binary → $OUT"
mkdir -p "$(dirname "$OUT")"
go build -o "$OUT" ./cmd/carrier

echo "▸ done: $OUT (SPA embedded)"
