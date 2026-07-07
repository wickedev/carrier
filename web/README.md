# Carrier Web Client

The user-facing coding surface for [Carrier](../) — a TypeScript pnpm monorepo
holding the React **IDE** web app. The control plane lives in the Go server
(`internal/api`, `/api/*`); the SPA built here is embedded into the single
`carrier` binary via `internal/webui` (`scripts/build.sh`). Plan and design
live in [`.kiro/specs/web-client`](../.kiro/specs/web-client/).

- **GitHub SSO**; **Org-or-Personal → Project → Session** (a Project owns a
  persistent base workspace and optionally binds one GitHub repo; each Session
  runs in its own **isolated git worktree** forked from the base, so concurrent
  sessions never collide).
- **IDE split-view**: file tree · editor/diff · agent trace + chat, streamed
  live from the Carrier runtime over SSE (`/api/sessions/:id/events`).

## Layout

```
apps/web              React 19 + Vite + React Router v7 + Tailwind v4
                      + shadcn/ui (Base UI) + TanStack Query + CodeMirror 6
packages/contract     zod schemas + inferred types (single source of truth)
packages/ui           shared shadcn-style components (Base UI) + tokens
e2e                   Playwright tests against the unified server
```

## Develop

Requires Node 22+ and pnpm 11 (both available via asdf).

```sh
pnpm install
pnpm -r typecheck
pnpm -r test
pnpm --filter @carrier/web build
```

For the full local stack (Go server + vite dev server), run `make dev` from the
repo root — vite proxies `/api` and `/v1` to the Go server. See
[`docs/architecture.md`](../docs/architecture.md) for the API surfaces.
