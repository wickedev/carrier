package cp

// Dialect-neutral schema, ported from the BFF bootstrap DDL + MIGRATIONS
// (web/apps/bff/src/db/client.ts:12-206) and drizzle schema (db/schema.ts).
// The MIGRATIONS block is folded into the base DDL (fresh start): account
// carries password_hash from the beginning, github_user_id is nullable, and
// the partial unique index on account(email) is part of the bootstrap.
//
// The run table is NOT a BFF port: it is new in plan 02 Phase U3 (execution
// records for the automation surface — see runs.go). The usage table is also
// new (plan 02 Phase U4 step 3): the BFF's UsageStore (usage.ts) was
// in-memory only — a known gap this table closes (see usage.go).
//
// Type conventions (identical SQL runs on SQLite and Postgres):
//   - Primary keys: TEXT ids (as in the BFF — no SERIAL anywhere).
//   - Timestamps:   TEXT, UTC RFC 3339 (see Now()). No DB-side defaults —
//     now()/strftime() are not portable, so the application supplies
//     created_at on insert.
//   - Booleans:     INTEGER 0/1 in BOTH dialects (Postgres has a real
//     BOOLEAN, but INTEGER keeps the DDL and every query dialect-neutral;
//     scan into int/int64 and compare against 0).
//
// Partial unique index syntax (CREATE UNIQUE INDEX … ON t (col) WHERE …) is
// identical in SQLite (3.8.0+) and Postgres, so no per-dialect split is
// needed. Statements are separated by ';' and must not contain literal
// semicolons or SQL comments (bootstrap splits on ';').
const ddl = `
CREATE TABLE IF NOT EXISTS account (
  id TEXT PRIMARY KEY,
  github_user_id TEXT UNIQUE,
  login TEXT NOT NULL,
  name TEXT,
  avatar_url TEXT NOT NULL,
  email TEXT,
  password_hash TEXT,
  created_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS account_password_email_unique
  ON account (email) WHERE password_hash IS NOT NULL;
CREATE TABLE IF NOT EXISTS org (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  github_org_id TEXT,
  slug TEXT NOT NULL,
  name TEXT NOT NULL,
  owner_account_id TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS membership (
  account_id TEXT NOT NULL,
  org_id TEXT NOT NULL,
  role TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS github_installation (
  id TEXT PRIMARY KEY,
  installation_id INTEGER NOT NULL,
  org_id TEXT NOT NULL,
  account_login TEXT NOT NULL,
  suspended INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS project (
  id TEXT PRIMARY KEY,
  org_id TEXT NOT NULL,
  slug TEXT NOT NULL,
  name TEXT NOT NULL,
  archived INTEGER NOT NULL DEFAULT 0,
  base_path TEXT NOT NULL,
  repo_bound INTEGER NOT NULL DEFAULT 0,
  repo_full_name TEXT,
  repo_default_branch TEXT,
  installation_id INTEGER,
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS session (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  carrier_session_id TEXT,
  title TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'idle',
  plan_mode INTEGER NOT NULL DEFAULT 0,
  created_by TEXT NOT NULL,
  archived INTEGER NOT NULL DEFAULT 0,
  working_copy_path TEXT NOT NULL,
  working_branch TEXT,
  forked_from_rev TEXT,
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS permission_rule (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  action TEXT NOT NULL,
  pattern TEXT NOT NULL,
  effect TEXT NOT NULL,
  source TEXT
);
CREATE TABLE IF NOT EXISTS config_agent (
  id TEXT PRIMARY KEY,
  scope TEXT NOT NULL,
  owner_id TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  name TEXT NOT NULL,
  description TEXT NOT NULL,
  prompt TEXT NOT NULL,
  model TEXT
);
CREATE TABLE IF NOT EXISTS config_skill (
  id TEXT PRIMARY KEY,
  scope TEXT NOT NULL,
  owner_id TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  name TEXT NOT NULL,
  description TEXT NOT NULL,
  body TEXT NOT NULL,
  agent TEXT,
  allowed_tools TEXT
);
CREATE TABLE IF NOT EXISTS config_mcp (
  id TEXT PRIMARY KEY,
  scope TEXT NOT NULL,
  owner_id TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  name TEXT NOT NULL,
  command TEXT NOT NULL,
  args TEXT NOT NULL,
  env_keys TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS config_context (
  id TEXT PRIMARY KEY,
  scope TEXT NOT NULL,
  owner_id TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  name TEXT NOT NULL,
  body TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS config_hook (
  id TEXT PRIMARY KEY,
  scope TEXT NOT NULL,
  owner_id TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  name TEXT NOT NULL,
  event TEXT NOT NULL,
  command TEXT NOT NULL,
  matcher TEXT
);
CREATE TABLE IF NOT EXISTS config_env (
  id TEXT PRIMARY KEY,
  scope TEXT NOT NULL,
  owner_id TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  key TEXT NOT NULL,
  value_enc TEXT NOT NULL,
  secret INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS config_model_params (
  id TEXT PRIMARY KEY,
  scope TEXT NOT NULL,
  owner_id TEXT NOT NULL,
  model TEXT NOT NULL,
  effort TEXT NOT NULL,
  max_steps INTEGER NOT NULL DEFAULT 0,
  context_budget INTEGER NOT NULL DEFAULT 0,
  plan_mode INTEGER NOT NULL DEFAULT 0,
  UNIQUE (scope, owner_id)
);
CREATE TABLE IF NOT EXISTS plugin_publisher (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  public_key TEXT NOT NULL,
  verified INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS plugin (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  publisher_id TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  latest_version TEXT
);
CREATE TABLE IF NOT EXISTS plugin_version (
  id TEXT PRIMARY KEY,
  plugin_id TEXT NOT NULL,
  version TEXT NOT NULL,
  manifest_digest TEXT NOT NULL,
  manifest_json TEXT NOT NULL,
  signature TEXT NOT NULL,
  wasm_digest TEXT,
  artifact_ref TEXT,
  created_at TEXT NOT NULL,
  UNIQUE (plugin_id, version)
);
CREATE TABLE IF NOT EXISTS plugin_install (
  id TEXT PRIMARY KEY,
  scope TEXT NOT NULL,
  owner_id TEXT NOT NULL,
  plugin_name TEXT NOT NULL,
  version TEXT NOT NULL,
  manifest_digest TEXT NOT NULL,
  granted_caps_json TEXT NOT NULL,
  allow_permissions INTEGER NOT NULL DEFAULT 0,
  enabled INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS org_plugin_allowlist (
  org_id TEXT NOT NULL,
  plugin_name TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS usage (
  id TEXT PRIMARY KEY,
  org_id TEXT NOT NULL,
  project_id TEXT NOT NULL,
  session_id TEXT NOT NULL,
  model TEXT NOT NULL DEFAULT '',
  input_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0,
  cost_usd REAL NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS usage_org_created_idx
  ON usage (org_id, created_at);
CREATE TABLE IF NOT EXISTS run (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  session_id TEXT,
  trigger_source TEXT NOT NULL,
  trigger_ref TEXT,
  status TEXT NOT NULL,
  created_at TEXT NOT NULL,
  started_at TEXT,
  finished_at TEXT,
  cost_usd REAL,
  outcome_json TEXT,
  automation_id TEXT
);
CREATE INDEX IF NOT EXISTS run_project_created_idx
  ON run (project_id, created_at);
CREATE TABLE IF NOT EXISTS webhook_source (
  id TEXT PRIMARY KEY,
  org_id TEXT NOT NULL,
  project_id TEXT,
  provider TEXT NOT NULL,
  signing_secret_enc TEXT NOT NULL,
  created_at TEXT NOT NULL,
  last_delivery_at TEXT
);
CREATE INDEX IF NOT EXISTS webhook_source_org_idx
  ON webhook_source (org_id);
CREATE TABLE IF NOT EXISTS automation (
  id TEXT PRIMARY KEY,
  org_id TEXT NOT NULL,
  project_id TEXT NOT NULL,
  name TEXT NOT NULL,
  enabled INTEGER NOT NULL,
  trigger_json TEXT NOT NULL,
  policy TEXT NOT NULL,
  playbook_json TEXT NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  rev INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS automation_org_idx
  ON automation (org_id);
CREATE TABLE IF NOT EXISTS delivery (
  id TEXT PRIMARY KEY,
  source_id TEXT NOT NULL,
  provider TEXT NOT NULL,
  received_at TEXT NOT NULL,
  signature_ok INTEGER NOT NULL,
  event_type TEXT NOT NULL,
  external_id TEXT,
  payload_json TEXT NOT NULL,
  outcome TEXT,
  automation_id TEXT
);
CREATE INDEX IF NOT EXISTS delivery_source_received_idx
  ON delivery (source_id, received_at);
CREATE INDEX IF NOT EXISTS delivery_external_id_idx
  ON delivery (external_id);
CREATE TABLE IF NOT EXISTS api_key (
  id TEXT PRIMARY KEY,
  org_id TEXT NOT NULL,
  name TEXT NOT NULL,
  key_hash TEXT NOT NULL,
  scopes_json TEXT NOT NULL,
  created_at TEXT NOT NULL,
  last_used_at TEXT,
  revoked_at TEXT
);
CREATE INDEX IF NOT EXISTS api_key_org_idx
  ON api_key (org_id);
CREATE UNIQUE INDEX IF NOT EXISTS api_key_hash_idx
  ON api_key (key_hash);
`
