# Webhooks, automations & the trigger layer

How external events — a Sentry error, a GitHub issue, a generic webhook, or a
cron tick — turn into headless agent runs. This is carrier's remote-first path:
"Sentry error → automatic fix PR" without a human clicking anything.

Governed by `plans/03-webhook-ingress.md`. The trigger layer sits on top of the
unified server (`docs/architecture.md`) and reuses its run-creation path; it
does not reimplement `Server.Open`.

## The path

```
inbound POST /v1/webhooks/{provider}/{sourceId}
  → read RAW body → verify signature → persist delivery (durable) → 2xx FAST
  → async worker: dedup → filter match → headless run (trigger_source=webhook)
  → onSessionEnd finalizes the run (succeeded / usage recorded)
```

The request handler does **no** run work: it verifies, stores a `delivery`
row, and returns within the provider's deadline (GitHub 10s / Sentry 1s). An
async worker owns classification. Cron and the `/v1/runs` API share the same
run-creation path (`launchRun`), differing only in `trigger_source`.

## Providers

Each connected source gets its own endpoint URL. `{sourceId}` is the lookup key
that resolves the per-source signing secret (minted once at source creation,
stored AES-256-GCM-encrypted, returned in the clear exactly once). `{provider}`
is validated against the stored source's provider.

| Provider | Endpoint | Signature header | Algorithm (over the **raw body**) | Event / delivery headers |
|---|---|---|---|---|
| **github** | `POST /v1/webhooks/github/{sourceId}` | `X-Hub-Signature-256: sha256=<hex>` | HMAC-SHA256(secret, body), constant-time compare | `X-GitHub-Event` (event type), `X-GitHub-Delivery` (GUID; constant across redeliveries → dedup key) |
| **sentry** | `POST /v1/webhooks/sentry/{sourceId}` | `Sentry-Hook-Signature: <hex>` | HMAC-SHA256(clientSecret, body), bare hex | `Sentry-Hook-Resource` (event type), `Request-ID` (delivery id) |
| **generic** | `POST /v1/webhooks/generic/{sourceId}` | `X-Carrier-Signature: t=<unix>,v1=<hex>` | HMAC-SHA256(secret, `t + "." + body`); ±5 min tolerance (timestamp bound into the MAC for replay protection) | `X-Carrier-Event` (event type), `X-Carrier-Delivery` (delivery id) |

Signature verification uses Go stdlib only (`crypto/hmac` + `crypto/sha256`,
compared with `hmac.Equal` — never `==`). Verification happens on the exact raw
bytes **before anything is parsed as JSON**.

### Responses

| Outcome | Status | Delivery row |
|---|---|---|
| Valid signature | `200` | stored with `signature_ok=1`, `outcome=NULL`, enqueued for the worker |
| Bad/absent signature | `202` | stored with `signature_ok=0`, terminal `outcome="unsigned"`, **not** enqueued, logged |
| Unknown / provider-mismatched `{sourceId}` | `404` | none (no detail leaked) |
| Body over 5 MiB | truncated at the read cap | — |

A signed delivery is always **persisted before** the 2xx and before the worker
touches it, which is what makes the no-retry contract safe (below).

## Delivery outcomes

Every delivery ends in exactly one terminal `outcome` (or `NULL` until the
worker classifies it):

| Outcome | Meaning |
|---|---|
| `run:<id>` | matched an automation, created run `<id>` |
| `dedup_drop` | a prior in-window delivery with the same dedup key already fired |
| `filter_drop` | matched a source scope but failed the automation's filter |
| `no_match` | no enabled automation matched this source/event |
| `unsigned` | signature verification failed |

## Filters

An automation's trigger carries a list of filters, evaluated with **AND** over
values extracted from the payload by dot-path (e.g. `label.name`,
`issue.number`, `level`). All must pass or the delivery is `filter_drop`. A
missing key or unknown operator **fails closed**.

| `op` | Meaning | Accepted spellings |
|---|---|---|
| `=` | string equality | `""`, `=`, `==`, `eq` |
| `>=` | numeric greater-or-equal | `>=`, `≥`, `gte` |

```json
{ "filters": [
    { "key": "label.name", "op": "=",  "value": "agent-fix" },
    { "key": "level",      "op": ">=", "value": "error" }
] }
```

## Dedup

`dedup` is a `"field/window"` string, e.g. `delivery/24h` or `fingerprint/1h`.

- **field** — which value identifies a repeat. Default (`""`, `delivery`,
  `external_id`) uses the provider delivery id; GitHub's `X-GitHub-Delivery` is
  constant across redeliveries, so redeliveries dedup naturally. A custom field
  dedups on a payload value.
- **window** — a duration: Go duration syntax (`1h`, `30m`, `90s`) or a bare
  `<n>d` for days. Unparseable / absent → default **24h**.

A same-key delivery within the window becomes `dedup_drop`.

## Policies

`automation.policy` maps onto the run's permission gating:

| Policy | Effect |
|---|---|
| `auto` (or `""`) | fully autonomous — no gate added; the assembled permission rules stand |
| `gate_pr` | gate before the run acts (currently a single gate on write-class actions) |
| `gate_plan` | gate (as above) |
| `gate_merge` | gate (as above) |
| `gate_writes` | gate (as above) |

The non-`auto` policies all currently install the same write-class gate;
distinguishing `gate_pr` / `gate_merge` / `gate_writes` at the action boundary
is a plan 03/04 follow-up (see `applyPolicy`).

## The no-retry contract

Neither GitHub nor Sentry guarantees redelivery (GitHub has a 10s deadline and
no automatic retry; Sentry's retry behavior is undocumented). Carrier therefore
takes responsibility itself:

1. A verified delivery is written to the `delivery` table **before** the 2xx.
2. On boot, `ListUnprocessedDeliveries` re-enqueues every delivery whose
   `outcome IS NULL` (the async worker never classified it — e.g. the process
   died mid-flight). Recovery logs `webhook: re-enqueued N unprocessed
   deliveries`.

So a crash between "persisted" and "classified" loses nothing: the next boot
reclassifies it. Do **not** rely on the provider resending.

## Programmatic run API — `/v1/runs`

A third auth model (distinct from the `/v1` server bearer and `/api` cookie):
an **api key** minted in the dashboard (`ck_` + 32 random hex bytes; only its
SHA-256 hash is stored, plaintext shown once), sent as `Authorization: Bearer
<key>`.

| Scope | Grants |
|---|---|
| `runs:write` | `POST /v1/runs` |
| `runs:read` | `GET /v1/runs`, `GET /v1/runs/{id}` |
| `usage:read` | (reserved) |

Unknown/revoked key → `401`; valid key lacking the scope → `403`.

```
POST /v1/runs          { "project", "prompt", "model?", "maxTurns?", "policy?", "costCap?" }  → creates a run (trigger_source=api)
GET  /v1/runs/{id}                                                                              → poll one run's status
GET  /v1/runs?automation=<id>&project=<id>                                                      → run history
```

`project` must belong to the key's org. `costCap` is accepted but not yet
plumbed (see the `launchRun` TODO).

## Cron

A cron automation fires on a schedule with no inbound delivery
(`trigger_source=cron`). The scheduler is a self-written, zero-dependency
5-field parser + `time.Timer` (robfig/cron is banned by the plan; it has been
effectively unmaintained since 2020). Panics in a fired automation are
recovered so one bad schedule can't take down the server.

Fields, in order: **minute hour day-of-month month day-of-week** (dow: Sunday=0).

| Syntax | Example |
|---|---|
| any | `*` |
| single | `5` |
| range | `1-5` |
| step over field | `*/15` |
| step over range | `0-30/10` |
| comma list | `1,15,30` / `0-5,20-23` |

Day-of-month and day-of-week follow the standard OR quirk: when both are
restricted, a match on **either** fires.

Named descriptors expand before parsing:

| Descriptor | Equivalent |
|---|---|
| `@hourly` | `0 * * * *` |
| `@daily` / `@midnight` | `0 0 * * *` |
| `@weekly` | `0 0 * * 0` |
| `@monthly` | `0 0 1 * *` |
| `@yearly` / `@annually` | `0 0 1 1 *` |

`Next(reference)` takes the reference time as a parameter and never calls
`time.Now()`, so schedules are reproducible and testable.

## Admin surface (`/api`, cookie auth, manager-gated)

| Route | Purpose |
|---|---|
| `GET/POST /api/orgs/{org}/automations`, `GET/PATCH/DELETE /api/automations/{id}` | automation CRUD |
| `POST /api/automations/{id}/enable` · `/disable` | toggle |
| `POST /api/automations/dry-run` | replay stored deliveries against a rule (counts + latest match) |
| `GET/POST /api/orgs/{org}/sources`, `DELETE /api/sources/{id}` | webhook sources (create returns `endpointUrl` + one-time `secret`) |
| `POST /api/sources/{id}/rotate` | rotate the signing secret |
| `GET /api/sources/{id}/deliveries` | delivery log (time, event, `signatureOk`, `outcome`) |
| `GET/POST /api/orgs/{org}/keys`, `DELETE /api/keys/{id}` | api key issue / revoke |

## Related

- `docs/architecture.md` — the three auth models and where the trigger layer mounts.
- `docs/persistence.md` — the general restart/recovery contract this extends.
- `plans/03-webhook-ingress.md` — the plan of record, including the Sentry
  raw-vs-JSON signature risk note and the plan 04 web-UI handoff.
