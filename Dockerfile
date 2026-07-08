# Multi-stage build for the unified carrier binary (Go server + embedded SPA).
#
#   stage 1 (web)  — build the React SPA with pnpm
#   stage 2 (go)   — stage the SPA into internal/webui/dist, compile the binary
#   stage 3 (final) — minimal runtime image with just the binary
#
# Mirrors scripts/build.sh. The control-plane store is Postgres-only, supplied
# at runtime via DATABASE_URL (see docker-compose.yml).

# ── stage 1: web SPA ──────────────────────────────────────────────────────────
FROM node:22-slim AS web
RUN corepack enable
WORKDIR /src/web
COPY web/ ./
RUN pnpm install --frozen-lockfile && pnpm --filter @carrier/web build

# ── stage 2: go binary ────────────────────────────────────────────────────────
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# go:embed cannot reach outside internal/webui, so stage the built bundle in.
COPY --from=web /src/web/apps/web/dist ./internal/webui/dist
RUN CGO_ENABLED=0 go build -o /out/carrier ./cmd/carrier

# ── stage 3: runtime ──────────────────────────────────────────────────────────
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/carrier /usr/local/bin/carrier
EXPOSE 8080
ENV CARRIER_ADDR=:8080
ENTRYPOINT ["/usr/local/bin/carrier"]
CMD ["serve"]
