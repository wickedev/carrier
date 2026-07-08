# Carrier — local development.
#
#   make dev     set up (if needed) and run the whole stack locally:
#                unified carrier server (Go, /v1 + /api) + web, on "3"-prefixed ports.
#   make build   single-binary release build (web SPA embedded) → bin/carrier.
#   make setup   install Go + web dependencies only.
#   make kill    free the dev ports.
#   make clean   remove local dev state (.carrier-dev).
#
# Ports (override on the command line, e.g. `make dev WEB_PORT=45173`):
#   web      35173   carrier  39099   postgres  35432
# The control-plane database is Postgres. `make dev` launches a disposable
# pgvector container (carrier-dev-pg) unless DATABASE_URL is already set;
# `make clean` removes it. Requires Docker (or export your own DATABASE_URL).

WEB_PORT     ?= 35173
CARRIER_PORT ?= 39099

export WEB_PORT CARRIER_PORT

.PHONY: dev build setup kill clean

dev: setup
	@bash scripts/dev.sh

build: setup
	@bash scripts/build.sh

setup:
	@command -v pnpm >/dev/null 2>&1 || { echo "pnpm not found — run: corepack enable"; exit 1; }
	@echo "▸ go mod download"
	@go mod download
	@echo "▸ pnpm install (web)"
	@cd web && pnpm install --frozen-lockfile

kill:
	@for p in $(WEB_PORT) $(CARRIER_PORT); do \
	  pids=$$(lsof -ti tcp:$$p 2>/dev/null); \
	  if [ -n "$$pids" ]; then echo "▸ killing port $$p ($$pids)"; kill -9 $$pids 2>/dev/null || true; fi; \
	done

clean: kill
	@rm -rf .carrier-dev
	@echo "▸ removed .carrier-dev"
	@if command -v docker >/dev/null 2>&1; then \
	  docker rm -f carrier-dev-pg >/dev/null 2>&1 && echo "▸ removed dev Postgres container" || true; \
	  docker volume rm carrier-dev-pgdata >/dev/null 2>&1 && echo "▸ removed dev Postgres volume" || true; \
	fi
