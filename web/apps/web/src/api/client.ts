import {
  MeSchema,
  OrgSchema,
  ProjectSchema,
  SessionSchema,
  TreeEntrySchema,
  FileContentSchema,
  FileDiffSchema,
  PermissionRuleSchema,
  UsageSchema,
  AgentDefSchema,
  SkillDefSchema,
  McpServerSchema,
  ContextDocSchema,
  HookDefSchema,
  EnvVarSchema,
  ModelParamsSchema,
  SessionModelDefaultsSchema,
  MarketplacePluginSchema,
  PluginVersionSchema,
  PluginManifestSchema,
  PluginInstallSchema,
  type Me,
  type Org,
  type Project,
  type Session,
  type TreeEntry,
  type FileContent,
  type FileDiff,
  type PermissionRule,
  type Usage,
  type AgentDef,
  type SkillDef,
  type McpServer,
  type ContextDoc,
  type HookDef,
  type EnvVar,
  type ModelParams,
  type SessionModelDefaults,
  type ConfigScope,
  type MarketplacePlugin,
  type PluginVersion,
  type PluginManifest,
  type PluginInstall,
  type InstallPlugin,
} from "@carrier/contract";

/**
 * Minimal structural type for the zod schemas we consume from `@carrier/contract`.
 * The web app does not depend on `zod` directly, so we only rely on the runtime
 * `.parse` surface the schemas expose (plus the inferred TS types from contract).
 */
interface Parser<T> {
  parse(input: unknown): T;
}

/**
 * Typed fetch client for the Go control plane (`/api/*`). Same-origin: in dev
 * the Vite proxy forwards `/api` to the unified carrier server, in production
 * the SPA is embedded in that same binary — cookie auth rides along
 * automatically either way. Every response is validated against the shared
 * contract zod schemas so the frontend never trusts an unvalidated shape.
 */

export class ApiError extends Error {
  constructor(
    public status: number,
    message: string,
    public body?: unknown,
  ) {
    super(message);
    this.name = "ApiError";
  }
}

/** Thrown by the root loader to trigger a redirect to /login. */
export class UnauthorizedError extends ApiError {
  constructor(body?: unknown) {
    super(401, "Unauthorized", body);
    this.name = "UnauthorizedError";
  }
}

type Json = Record<string, unknown> | unknown[] | undefined;

interface RequestOptions {
  method?: string;
  body?: Json;
  signal?: AbortSignal;
}

async function request<T>(
  path: string,
  schema: Parser<T>,
  opts: RequestOptions = {},
): Promise<T> {
  const res = await fetch(`/api${path}`, {
    method: opts.method ?? "GET",
    credentials: "same-origin",
    headers: opts.body
      ? { "content-type": "application/json", accept: "application/json" }
      : { accept: "application/json" },
    body: opts.body ? JSON.stringify(opts.body) : undefined,
    signal: opts.signal,
  });

  if (res.status === 401) throw new UnauthorizedError();

  if (!res.ok) {
    let body: unknown;
    try {
      body = await res.json();
    } catch {
      body = await res.text().catch(() => undefined);
    }
    const message =
      (body && typeof body === "object" && "message" in body
        ? String((body as { message: unknown }).message)
        : undefined) ?? `Request failed: ${res.status} ${res.statusText}`;
    throw new ApiError(res.status, message, body);
  }

  // Empty body (e.g. 204) — only valid when schema accepts undefined.
  if (res.status === 204) {
    return schema.parse(undefined);
  }

  const data = await res.json();
  return schema.parse(data);
}

/** POST JSON to an `/api/auth` endpoint (outside the cookie-gated surface).
 *  Throws ApiError with the server's error code on a non-2xx response. */
async function authPost(path: string, body: unknown): Promise<void> {
  const res = await fetch(path, {
    method: "POST",
    credentials: "same-origin",
    headers: { "content-type": "application/json", accept: "application/json" },
    body: JSON.stringify(body),
  });
  if (res.ok) return;
  let parsed: unknown;
  try {
    parsed = await res.json();
  } catch {
    parsed = undefined;
  }
  const code =
    parsed && typeof parsed === "object" && "error" in parsed
      ? String((parsed as { error: unknown }).error)
      : `Request failed: ${res.status}`;
  throw new ApiError(res.status, code, parsed);
}

/** Build an array parser from an element schema (avoids a direct zod import). */
function arrayOf<T>(element: Parser<T>): Parser<T[]> {
  return {
    parse(input: unknown): T[] {
      if (!Array.isArray(input)) throw new Error("Expected an array response");
      return input.map((item) => element.parse(item));
    },
  };
}

/** Parser that ignores the body (for 2xx with no meaningful payload). */
const VoidSchema: Parser<void> = { parse: () => undefined };

/** The unified server's session DTO (internal/api/sessions.go sessionDTO)
 *  omits `workingCopy` — the git working-copy state endpoint is not ported
 *  yet. The contract requires the key (nullable), so default it to null in
 *  this one place instead of loosening the shared schema. */
const SessionParser: Parser<Session> = {
  parse(input: unknown): Session {
    const candidate =
      input && typeof input === "object" && !Array.isArray(input)
        ? { workingCopy: null, ...(input as Record<string, unknown>) }
        : input;
    return SessionSchema.parse(candidate);
  },
};

const OrgListSchema = arrayOf(OrgSchema);
const ProjectListSchema = arrayOf(ProjectSchema);
const SessionListSchema = arrayOf(SessionParser);
const TreeSchema = arrayOf(TreeEntrySchema);
const PermissionListSchema = arrayOf(PermissionRuleSchema);

export interface PromoteResult {
  ok: boolean;
  prUrl?: string | null;
  message?: string;
}

const PromoteResultSchema: Parser<PromoteResult> = {
  parse(input: unknown): PromoteResult {
    const o = (input ?? {}) as Record<string, unknown>;
    // The server returns `pullRequestUrl`; accept `prUrl` too for forward-compat.
    const url =
      typeof o.pullRequestUrl === "string"
        ? o.pullRequestUrl
        : typeof o.prUrl === "string"
          ? o.prUrl
          : null;
    return {
      ok: Boolean(o.ok),
      prUrl: url,
      message: typeof o.message === "string" ? o.message : undefined,
    };
  },
};

// ── Members (org membership management — Req 17/21) ──────────────────────────
export interface Member {
  accountId: string;
  login: string;
  name?: string | null;
  avatarUrl?: string | null;
  role: "owner" | "admin" | "member";
}

const MemberSchema: Parser<Member> = {
  parse(input: unknown): Member {
    const o = (input ?? {}) as Record<string, unknown>;
    if (typeof o.login !== "string") throw new Error("Invalid member: login");
    const role = o.role;
    if (role !== "owner" && role !== "admin" && role !== "member") {
      throw new Error("Invalid member: role");
    }
    return {
      accountId: typeof o.accountId === "string" ? o.accountId : String(o.accountId ?? ""),
      login: o.login,
      name: typeof o.name === "string" ? o.name : null,
      avatarUrl: typeof o.avatarUrl === "string" ? o.avatarUrl : null,
      role,
    };
  },
};
const MemberListSchema = arrayOf(MemberSchema);

// ── GitHub installations (Req 9/21) ──────────────────────────────────────────
export interface InstallationRepo {
  fullName: string;
  defaultBranch: string;
  private: boolean;
}
export interface Installation {
  installationId: number;
  accountLogin: string;
  repos: InstallationRepo[];
}

const InstallationSchema: Parser<Installation> = {
  parse(input: unknown): Installation {
    const o = (input ?? {}) as Record<string, unknown>;
    if (typeof o.installationId !== "number") {
      throw new Error("Invalid installation: installationId");
    }
    const repos = Array.isArray(o.repos) ? o.repos : [];
    return {
      installationId: o.installationId,
      accountLogin: typeof o.accountLogin === "string" ? o.accountLogin : "",
      repos: repos.map((r) => {
        const rr = (r ?? {}) as Record<string, unknown>;
        return {
          fullName: String(rr.fullName ?? ""),
          defaultBranch: String(rr.defaultBranch ?? "main"),
          private: Boolean(rr.private),
        };
      }),
    };
  },
};
const InstallationListSchema = arrayOf(InstallationSchema);

// ── Configuration (agents / skills / MCP / context / hooks / env / model) ─────
//
// All config kinds live at two scopes — an Org-level shared layer and a
// Project-level layer. The server exposes identical CRUD shapes under either
// `/orgs/:owner/config/<kind>` or `/projects/:owner/config/<kind>`, plus a
// singleton model-params row under `/config/model`. We keep one typed entry per
// kind that pairs the entity schema with its create/update input types so the
// generic helpers below stay fully typed without repetition.

/** Maps each config kind to its full entity type and its create-body type. */
export interface ConfigKindMap {
  agents: { entity: AgentDef; create: Omit<AgentDef, "id" | "scope"> };
  skills: { entity: SkillDef; create: Omit<SkillDef, "id" | "scope"> };
  mcp: { entity: McpServer; create: Omit<McpServer, "id" | "scope"> };
  context: { entity: ContextDoc; create: Omit<ContextDoc, "id" | "scope"> };
  hooks: { entity: HookDef; create: Omit<HookDef, "id" | "scope"> };
  env: { entity: EnvVar; create: Omit<EnvVar, "id" | "scope" | "hasValue"> };
}
export type ConfigKind = keyof ConfigKindMap;

/** Per-kind element parsers (list responses are arrays of these). */
const CONFIG_SCHEMAS: { [K in ConfigKind]: Parser<ConfigKindMap[K]["entity"]> } = {
  agents: AgentDefSchema,
  skills: SkillDefSchema,
  mcp: McpServerSchema,
  context: ContextDocSchema,
  hooks: HookDefSchema,
  env: EnvVarSchema,
};

/** Base path for a (scope, owner) pair — the server resolves slug or id for owner. */
function configBase(scope: ConfigScope, ownerKey: string): string {
  const seg = scope === "org" ? "orgs" : "projects";
  return `/${seg}/${encodeURIComponent(ownerKey)}/config`;
}

// ── Plugin marketplace (Req 4/5) ──────────────────────────────────────────────
//
// The registry is reachable ONLY through the control plane; the browser never
// talks to the registry or fetches unverified artifacts directly. Listings,
// versions and version-detail are public (read) endpoints; installs live at org
// or project scope and reuse the manager-gating that config mutations use.

const MarketplacePluginListSchema = arrayOf(MarketplacePluginSchema);
const PluginVersionListSchema = arrayOf(PluginVersionSchema);
const PluginInstallListSchema = arrayOf(PluginInstallSchema);

/** Response of `GET /marketplace/plugins/:name/:version` — the resolved, signed
 *  manifest plus the detached attestation the server verified on the operator's
 *  behalf (digest + signature + the wasm artifact digest, when present). */
export interface PluginVersionDetail {
  manifest: PluginManifest;
  manifestDigest: string;
  signature: string;
  wasmDigest: string;
}

const PluginVersionDetailSchema: Parser<PluginVersionDetail> = {
  parse(input: unknown): PluginVersionDetail {
    const o = (input ?? {}) as Record<string, unknown>;
    return {
      manifest: PluginManifestSchema.parse(o.manifest),
      manifestDigest: typeof o.manifestDigest === "string" ? o.manifestDigest : "",
      signature: typeof o.signature === "string" ? o.signature : "",
      wasmDigest: typeof o.wasmDigest === "string" ? o.wasmDigest : "",
    };
  },
};

/** Base path for a (scope, owner) install collection (org slug or project id). */
function pluginInstallBase(scope: ConfigScope, ownerKey: string): string {
  const seg = scope === "org" ? "orgs" : "projects";
  return `/${seg}/${encodeURIComponent(ownerKey)}/plugins`;
}

export const api = {
  // ── Identity ───────────────────────────────────────────────────────────
  me(signal?: AbortSignal): Promise<Me> {
    return request("/me", MeSchema, { signal });
  },

  logout(): Promise<void> {
    // auth endpoints sit outside the cookie-gated surface — call directly.
    return fetch("/api/auth/logout", {
      method: "POST",
      credentials: "same-origin",
    }).then(() => undefined);
  },

  // Email/password auth: the unified server exposes dev-login (seeded via
  // DEV_USER_EMAIL/PASSWORD) — the BFF's public register/login pair was
  // retired in plan 02 Phase U2. Throws ApiError on failure so the form can
  // surface the message.
  async login(body: { email: string; password: string }): Promise<void> {
    await authPost("/api/auth/dev-login", body);
  },

  // ── Orgs ───────────────────────────────────────────────────────────────
  orgs(signal?: AbortSignal): Promise<Org[]> {
    return request("/orgs", OrgListSchema, { signal });
  },

  // ── Projects ───────────────────────────────────────────────────────────
  projects(orgSlug: string, signal?: AbortSignal): Promise<Project[]> {
    return request(`/orgs/${encodeURIComponent(orgSlug)}/projects`, ProjectListSchema, {
      signal,
    });
  },

  createProject(orgSlug: string, name: string): Promise<Project> {
    return request(`/orgs/${encodeURIComponent(orgSlug)}/projects`, ProjectSchema, {
      method: "POST",
      body: { name },
    });
  },

  project(projectId: string, signal?: AbortSignal): Promise<Project> {
    return request(`/projects/${encodeURIComponent(projectId)}`, ProjectSchema, { signal });
  },

  bindRepo(
    projectId: string,
    binding: { installationId: number; repoFullName: string; defaultBranch?: string },
  ): Promise<Project> {
    return request(`/projects/${encodeURIComponent(projectId)}/bind`, ProjectSchema, {
      method: "POST",
      body: binding,
    });
  },

  unbindRepo(projectId: string): Promise<Project> {
    return request(`/projects/${encodeURIComponent(projectId)}/bind`, ProjectSchema, {
      method: "DELETE",
    });
  },

  archiveProject(projectId: string): Promise<void> {
    return request(`/projects/${encodeURIComponent(projectId)}/archive`, VoidSchema, {
      method: "POST",
    });
  },

  // ── Org members (Req 17/21) ─────────────────────────────────────────────
  members(orgSlug: string, signal?: AbortSignal): Promise<Member[]> {
    return request(`/orgs/${encodeURIComponent(orgSlug)}/members`, MemberListSchema, {
      signal,
    });
  },

  addMember(
    orgSlug: string,
    member: { login: string; role: "owner" | "admin" | "member" },
  ): Promise<Member> {
    return request(`/orgs/${encodeURIComponent(orgSlug)}/members`, MemberSchema, {
      method: "POST",
      body: member,
    });
  },

  removeMember(orgSlug: string, accountId: string): Promise<void> {
    return request(
      `/orgs/${encodeURIComponent(orgSlug)}/members/${encodeURIComponent(accountId)}`,
      VoidSchema,
      { method: "DELETE" },
    );
  },

  // ── GitHub installations (Req 9/21) — scoped to the caller's org ─────────
  installations(org: string, signal?: AbortSignal): Promise<Installation[]> {
    return request(
      `/github/orgs/${encodeURIComponent(org)}/installations`,
      InstallationListSchema,
      { signal },
    );
  },

  // ── Sessions ───────────────────────────────────────────────────────────
  sessions(projectId: string, signal?: AbortSignal): Promise<Session[]> {
    return request(`/projects/${encodeURIComponent(projectId)}/sessions`, SessionListSchema, {
      signal,
    });
  },

  createSession(
    projectId: string,
    opts: { title?: string; planMode?: boolean },
  ): Promise<Session> {
    return request(`/projects/${encodeURIComponent(projectId)}/sessions`, SessionParser, {
      method: "POST",
      body: opts,
    });
  },

  session(sessionId: string, signal?: AbortSignal): Promise<Session> {
    return request(`/sessions/${encodeURIComponent(sessionId)}`, SessionParser, { signal });
  },

  /** The session's RESOLVED effective model params (org⊕project⊕plugins), shown
   *  as the real defaults in the composer. */
  sessionModelDefaults(
    sessionId: string,
    signal?: AbortSignal,
  ): Promise<SessionModelDefaults> {
    return request(
      `/sessions/${encodeURIComponent(sessionId)}/model-params`,
      SessionModelDefaultsSchema,
      { signal },
    );
  },

  // ── Files / tree / diff (session-scoped working copy) ────────────────────
  tree(sessionId: string, path = "", signal?: AbortSignal): Promise<TreeEntry[]> {
    const q = path ? `?path=${encodeURIComponent(path)}` : "";
    return request(`/sessions/${encodeURIComponent(sessionId)}/tree${q}`, TreeSchema, { signal });
  },

  file(sessionId: string, path: string, signal?: AbortSignal): Promise<FileContent> {
    return request(
      `/sessions/${encodeURIComponent(sessionId)}/file?path=${encodeURIComponent(path)}`,
      FileContentSchema,
      { signal },
    );
  },

  diff(sessionId: string, path: string, signal?: AbortSignal): Promise<FileDiff> {
    return request(
      `/sessions/${encodeURIComponent(sessionId)}/diff?path=${encodeURIComponent(path)}`,
      FileDiffSchema,
      { signal },
    );
  },

  // ── Session control ──────────────────────────────────────────────────────
  sendInput(
    sessionId: string,
    text: string,
    opts: {
      steer?: boolean;
      model?: string;
      effort?: string;
      planMode?: boolean;
    } = {},
  ): Promise<void> {
    // Only include overrides the user actually set, so the runtime falls back to
    // the session defaults for the rest. Effort is sent even when "" — that's the
    // explicit adaptive "auto" override of a non-empty default.
    const body: Record<string, unknown> = { text, steer: opts.steer ?? false };
    if (opts.model) body.model = opts.model;
    if (opts.effort !== undefined) body.effort = opts.effort;
    if (opts.planMode !== undefined) body.planMode = opts.planMode;
    return request(`/sessions/${encodeURIComponent(sessionId)}/input`, VoidSchema, {
      method: "POST",
      body,
    });
  },

  interrupt(sessionId: string): Promise<void> {
    return request(`/sessions/${encodeURIComponent(sessionId)}/interrupt`, VoidSchema, {
      method: "POST",
    });
  },

  approve(sessionId: string, reqId: string, allow: boolean): Promise<void> {
    return request(
      `/sessions/${encodeURIComponent(sessionId)}/approvals/${encodeURIComponent(reqId)}`,
      VoidSchema,
      { method: "POST", body: { allow } },
    );
  },

  answerQuestion(sessionId: string, reqId: string, answer: string): Promise<void> {
    return request(
      `/sessions/${encodeURIComponent(sessionId)}/questions/${encodeURIComponent(reqId)}`,
      VoidSchema,
      { method: "POST", body: { answer } },
    );
  },

  promote(sessionId: string): Promise<PromoteResult> {
    return request(`/sessions/${encodeURIComponent(sessionId)}/promote`, PromoteResultSchema, {
      method: "POST",
    });
  },

  // ── Usage / cost (Req 16/20) ─────────────────────────────────────────────
  sessionUsage(sessionId: string, signal?: AbortSignal): Promise<Usage> {
    return request(`/sessions/${encodeURIComponent(sessionId)}/usage`, UsageSchema, {
      signal,
    });
  },

  projectUsage(projectId: string, signal?: AbortSignal): Promise<Usage> {
    return request(`/projects/${encodeURIComponent(projectId)}/usage`, UsageSchema, {
      signal,
    });
  },

  // ── Permissions ──────────────────────────────────────────────────────────
  permissions(projectId: string, signal?: AbortSignal): Promise<PermissionRule[]> {
    return request(
      `/projects/${encodeURIComponent(projectId)}/permissions`,
      PermissionListSchema,
      { signal },
    );
  },

  addPermission(
    projectId: string,
    rule: { action: string; pattern: string; effect: "allow" | "deny" | "ask" },
  ): Promise<PermissionRule> {
    return request(
      `/projects/${encodeURIComponent(projectId)}/permissions`,
      PermissionRuleSchema,
      { method: "POST", body: rule },
    );
  },

  deletePermission(projectId: string, ruleId: string): Promise<void> {
    return request(
      `/projects/${encodeURIComponent(projectId)}/permissions/${encodeURIComponent(ruleId)}`,
      VoidSchema,
      { method: "DELETE" },
    );
  },

  // ── Configuration system (org + project scopes) ──────────────────────────
  config: {
    list<K extends ConfigKind>(
      scope: ConfigScope,
      ownerKey: string,
      kind: K,
      signal?: AbortSignal,
    ): Promise<ConfigKindMap[K]["entity"][]> {
      return request(
        `${configBase(scope, ownerKey)}/${kind}`,
        arrayOf(CONFIG_SCHEMAS[kind]),
        { signal },
      );
    },

    create<K extends ConfigKind>(
      scope: ConfigScope,
      ownerKey: string,
      kind: K,
      body: ConfigKindMap[K]["create"],
    ): Promise<ConfigKindMap[K]["entity"]> {
      return request(`${configBase(scope, ownerKey)}/${kind}`, CONFIG_SCHEMAS[kind], {
        method: "POST",
        body: body as Json,
      });
    },

    update<K extends ConfigKind>(
      scope: ConfigScope,
      ownerKey: string,
      kind: K,
      id: string,
      patch: Partial<ConfigKindMap[K]["create"]> & { enabled?: boolean },
    ): Promise<ConfigKindMap[K]["entity"]> {
      return request(
        `${configBase(scope, ownerKey)}/${kind}/${encodeURIComponent(id)}`,
        CONFIG_SCHEMAS[kind],
        { method: "PATCH", body: patch as Json },
      );
    },

    remove(
      scope: ConfigScope,
      ownerKey: string,
      kind: ConfigKind,
      id: string,
    ): Promise<void> {
      return request(
        `${configBase(scope, ownerKey)}/${kind}/${encodeURIComponent(id)}`,
        VoidSchema,
        { method: "DELETE" },
      );
    },

    getModel(
      scope: ConfigScope,
      ownerKey: string,
      signal?: AbortSignal,
    ): Promise<ModelParams> {
      return request(`${configBase(scope, ownerKey)}/model`, ModelParamsSchema, { signal });
    },

    putModel(
      scope: ConfigScope,
      ownerKey: string,
      params: ModelParams,
    ): Promise<ModelParams> {
      return request(`${configBase(scope, ownerKey)}/model`, ModelParamsSchema, {
        method: "PUT",
        body: params as Json,
      });
    },
  },

  // ── Plugin marketplace (Req 4/5) ─────────────────────────────────────────
  marketplace: {
    /** Browse / search the registry (empty `q` → full listing). */
    search(q?: string, signal?: AbortSignal): Promise<MarketplacePlugin[]> {
      const query = q && q.trim() ? `?q=${encodeURIComponent(q.trim())}` : "";
      return request(`/marketplace/plugins${query}`, MarketplacePluginListSchema, { signal });
    },

    /** Published versions of a plugin (newest first, per the registry). */
    versions(name: string, signal?: AbortSignal): Promise<PluginVersion[]> {
      return request(
        `/marketplace/plugins/${encodeURIComponent(name)}/versions`,
        PluginVersionListSchema,
        { signal },
      );
    },

    /** Resolve a single version's signed manifest + attestation. */
    version(name: string, version: string, signal?: AbortSignal): Promise<PluginVersionDetail> {
      return request(
        `/marketplace/plugins/${encodeURIComponent(name)}/${encodeURIComponent(version)}`,
        PluginVersionDetailSchema,
        { signal },
      );
    },

    // ── Scoped installs (lockfile rows) ────────────────────────────────────
    listInstalls(
      scope: ConfigScope,
      ownerKey: string,
      signal?: AbortSignal,
    ): Promise<PluginInstall[]> {
      return request(pluginInstallBase(scope, ownerKey), PluginInstallListSchema, { signal });
    },

    install(
      scope: ConfigScope,
      ownerKey: string,
      body: InstallPlugin,
    ): Promise<PluginInstall> {
      return request(pluginInstallBase(scope, ownerKey), PluginInstallSchema, {
        method: "POST",
        body: body as Json,
      });
    },

    updateInstall(
      scope: ConfigScope,
      ownerKey: string,
      installId: string,
      patch: { enabled?: boolean; version?: string },
    ): Promise<PluginInstall> {
      return request(
        `${pluginInstallBase(scope, ownerKey)}/${encodeURIComponent(installId)}`,
        PluginInstallSchema,
        { method: "PATCH", body: patch as Json },
      );
    },

    uninstall(scope: ConfigScope, ownerKey: string, installId: string): Promise<void> {
      return request(
        `${pluginInstallBase(scope, ownerKey)}/${encodeURIComponent(installId)}`,
        VoidSchema,
        { method: "DELETE" },
      );
    },
  },
};

/** URL of the session SSE stream (relative; same-origin). The wire carries the
 *  runtime's snake_case event DTO — see src/session/runtime-events.ts. */
export function eventsUrl(sessionId: string): string {
  return `/api/sessions/${encodeURIComponent(sessionId)}/events`;
}
