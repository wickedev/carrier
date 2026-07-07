import {
  SessionEventSchema,
  type SessionEvent,
  type GitStatus,
  type SessionStatus,
} from "@carrier/contract";

/**
 * runtime-events — the ONE place the runtime's snake_case SSE wire format is
 * adapted to the camelCase contract `SessionEvent` the components consume.
 *
 * Since plan 02 (unified server), `/api/sessions/:id/events` streams the
 * runtime's `/v1` event DTO directly (internal/server/server.go `eventDTO`,
 * json tags: seq, kind, text, tool_call_id, name, is_error, req_id, tool,
 * resource, reason, prompt, choices, title, …). The mapping below is a
 * field-for-field port of the BFF normalizer this replaces
 * (web/apps/bff/src/carrier.ts `normalizeEvent`).
 */

/** The raw runtime SSE frame (mirror of internal/server eventDTO json tags). */
export interface RawRuntimeEvent {
  seq: number;
  kind: string;
  text?: string;
  name?: string;
  /** Correlates a tool_result back to its tool_call. */
  tool_call_id?: string;
  content?: string;
  is_error?: boolean;
  path?: string;
  status?: string;
  state?: string;
  message?: string;
  req_id?: string;
  tool?: string;
  resource?: string;
  reason?: string;
  prompt?: string;
  choices?: string[];
  title?: string;
}

const GIT_STATUSES: ReadonlySet<string> = new Set(["A", "M", "D", "U", "clean"]);
const SESSION_STATES: ReadonlySet<string> = new Set([
  "idle",
  "running",
  "terminated",
]);

/**
 * normalizeEvent maps a raw runtime frame to a contract SessionEvent. Returns
 * null for unknown/unmappable kinds (e.g. usage, step_finish) so the stream
 * skips them rather than poisoning the log. The result is validated against
 * the contract schema before it is returned.
 */
export function normalizeEvent(input: unknown): SessionEvent | null {
  if (typeof input !== "object" || input === null) return null;
  const raw = input as RawRuntimeEvent;
  if (typeof raw.seq !== "number" || typeof raw.kind !== "string") return null;

  const seq = raw.seq;
  let candidate: unknown;

  switch (raw.kind) {
    case "text":
    case "reasoning":
      candidate = { seq, kind: raw.kind, text: raw.text ?? "" };
      break;
    case "tool_call":
      candidate = {
        seq,
        kind: "tool_call",
        id: raw.tool_call_id ?? "",
        name: raw.name ?? "",
        input: parseMaybeJson(raw.text),
      };
      break;
    case "tool_result":
      candidate = {
        seq,
        kind: "tool_result",
        id: raw.tool_call_id ?? "",
        content: raw.content ?? "",
        isError: raw.is_error ?? false,
      };
      break;
    case "file_changed":
      candidate = {
        seq,
        kind: "file_changed",
        path: raw.path ?? "",
        status: coerceGitStatus(raw.status),
      };
      break;
    case "approval_request":
      candidate = {
        seq,
        kind: "approval_request",
        reqId: raw.req_id ?? "",
        tool: raw.tool ?? "",
        resource: raw.resource ?? "",
        reason: raw.reason ?? "",
      };
      break;
    case "question":
      candidate = {
        seq,
        kind: "question",
        reqId: raw.req_id ?? "",
        prompt: raw.prompt ?? "",
        choices: raw.choices,
      };
      break;
    case "status":
      candidate = {
        seq,
        kind: "status",
        state: coerceSessionState(raw.state),
      };
      break;
    case "error":
      candidate = { seq, kind: "error", message: raw.message ?? "" };
      break;
    case "title_suggested":
      candidate = { seq, kind: "title", title: raw.title ?? "" };
      break;
    default:
      return null;
  }

  const parsed = SessionEventSchema.safeParse(candidate);
  return parsed.success ? parsed.data : null;
}

function parseMaybeJson(text: string | undefined): unknown {
  if (text === undefined) return {};
  try {
    return JSON.parse(text);
  } catch {
    return text;
  }
}

function coerceGitStatus(s: string | undefined): GitStatus {
  return s !== undefined && GIT_STATUSES.has(s) ? (s as GitStatus) : "M";
}

function coerceSessionState(s: string | undefined): SessionStatus {
  return s !== undefined && SESSION_STATES.has(s)
    ? (s as SessionStatus)
    : "running";
}
