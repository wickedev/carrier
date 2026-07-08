# Persistence & the recovery contract

What a `carrier` process restart preserves, what it drops, and the environment
variables that control where durable state lives.

The governing requirement is `.kiro/specs/carrier/requirements.md` Requirement
8 ("Persistence & checkpoint"), in particular **8.6: runtime instances are
stateless — durable state lives in the `Store`, not in instance memory**. The
unified server extends the same rule to the control plane: everything worth
keeping is in the session log store (file-based, under `$CARRIER_DATA_DIR`) or
the control-plane database (**Postgres, required** — see `DATABASE_URL` below
and `docs/architecture.md`).

## Survives a restart

| State | Where | How it comes back |
|---|---|---|
| Conversation history | session log store (`$CARRIER_DATA_DIR/sessions`, append-only JSONL + index) | log replay to the most recent checkpoint when the session is resumed; replacement records make the replayed context byte-identical for prompt-cache stability |
| Session rows (title, status, project binding) | control-plane DB (Postgres) | read directly; `GET /api/projects/:id/sessions` lists them immediately after boot |
| A dead session's ability to continue | both of the above | **resume-on-demand**: the first input after a restart rebuilds a Flight for the same sid from the Store, over the same working copy (singleflight-coalesced) — no manual step |
| Run history | `run` table | `GET /api/projects/:id/runs`, `GET /api/runs/:id` |
| Configuration (agents, skills, MCP, context, hooks, env, model params, permission rules) | `config_*` / `permission_rule` tables; secret env values AES-256-GCM-encrypted at rest | assembled into session options on every session create/resume |
| Accounts, orgs, memberships, GitHub installations | control-plane DB | read directly |
| Usage accounting | `usage` table (persisted at session end) | `GET /api/usage` |
| Plugin marketplace state + artifacts | `plugin_*` tables + content-addressed WASM files under `$CARRIER_DATA_DIR/plugins` | artifacts resolve by digest; installs remain effective |
| Working copies & project bases | `$CARRIER_DATA_DIR/workspaces` | resumed sessions reattach to their existing working copy |
| Workspace checkpoints | per-session bare git repos (`internal/checkpoint`) | restore / structured diff after resume |

## Does NOT survive a restart

| State | Why | What happens instead |
|---|---|---|
| The in-flight turn | a turn in progress when the process dies is not replayed mid-stream | history up to the last persisted event survives; the next input starts a fresh turn from that context |
| Background subagent jobs | the job registry (`internal/subagent/jobs.go`) is in-memory | jobs are gone; re-issue the task |
| Pending approval / question waits | `internal/hitl` approvers are in-memory channels | the wait is dropped; approval requests also auto-deny on their timeout while the process lives |
| Live SSE subscriptions | network connections die with the process | clients reconnect to `/api/sessions/:id/events` (or `/v1/...`) and the stream **replays history first**, then continues live — reconnect is the recovery mechanism |
| Browser login sessions (only if `CARRIER_COOKIE_SECRET` is unset) | an unset secret is randomly generated per boot | cookies no longer verify; users log in again. Set the secret to keep logins across restarts |

## Environment contract

| Variable | Meaning | Default when unset |
|---|---|---|
| `CARRIER_DATA_DIR` | root of the file-based durable state (`sessions/`, `workspaces/`, `plugins/`) — **not** the control-plane DB, which is Postgres | `os.TempDir()/carrier` + a startup warning — **not durable** |
| `DATABASE_URL` | control-plane DB — **required**. Must be a `postgres://` (or `postgresql://`) URL; SQLite is not supported. The server refuses to boot if unset | none — startup fails |
| `WORKSPACE_ROOT` | project bases + per-session working copies | `$CARRIER_DATA_DIR/workspaces` |
| `PLUGIN_ARTIFACTS_ROOT` | content-addressed plugin WASM store written by the `/api` marketplace | `$CARRIER_DATA_DIR/plugins` |
| `CARRIER_PLUGIN_CACHE` | where the runtime's WASM loader reads plugins by digest; point it at the artifact store to make published plugins loadable | plugins disabled |
| `CARRIER_COOKIE_SECRET` | HMAC-SHA256 key signing the `/api` browser session cookie | random per boot + warning (logins don't survive restarts) |
| `CARRIER_COOKIE_SECURE` | `true` forces the `Secure` cookie attribute; otherwise it is set automatically on https transports (direct TLS or `X-Forwarded-Proto`) | auto-detect |
| `CONFIG_SECRET_KEY` | derives the AES-256-GCM key encrypting secret config env values at rest | fixed dev key + warning — production must set it |

(Serving/auth basics — `CARRIER_ADDR`, `CARRIER_TOKEN`, `ANTHROPIC_API_KEY`,
`GITHUB_CLIENT_ID/SECRET`, `DEV_USER_EMAIL/PASSWORD` — are documented in
`.env.example`.)

## Operational summary

A stateless deploy is: run the binary with `DATABASE_URL` pointing at Postgres
(required) and `CARRIER_DATA_DIR` on a durable volume for the session log and
workspaces, and restart freely. Sessions list again immediately, the first
input to each session transparently resumes it, run and usage history are
intact; anything that was mid-flight (turns, background jobs, approval waits,
SSE connections) restarts from its last durable point rather than resuming
mid-air.
