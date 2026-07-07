import { describe, it, expect } from "vitest";
import { normalizeEvent } from "./runtime-events";

// Port of the retired TS BFF's normalizer scenarios (its sse.test.ts covered
// the adapter this module replaces), plus the malformed-frame guards the web
// client needs now that it parses the wire itself.
describe("normalizeEvent: snake→camel mapping", () => {
  it("maps tool_result.is_error → isError and tool_call_id → id", () => {
    expect(
      normalizeEvent({
        seq: 1,
        kind: "tool_result",
        tool_call_id: "t1",
        content: "out",
        is_error: true,
      }),
    ).toEqual({ seq: 1, kind: "tool_result", id: "t1", content: "out", isError: true });
  });

  it("maps approval_request.req_id → reqId", () => {
    expect(
      normalizeEvent({
        seq: 2,
        kind: "approval_request",
        req_id: "r9",
        tool: "bash",
        resource: "rm -rf",
        reason: "danger",
      }),
    ).toEqual({
      seq: 2,
      kind: "approval_request",
      reqId: "r9",
      tool: "bash",
      resource: "rm -rf",
      reason: "danger",
    });
  });

  it("maps a question event with prompt + choices", () => {
    expect(
      normalizeEvent({
        seq: 4,
        kind: "question",
        req_id: "q7",
        prompt: "which file?",
        choices: ["a.ts", "b.ts"],
      }),
    ).toEqual({
      seq: 4,
      kind: "question",
      reqId: "q7",
      prompt: "which file?",
      choices: ["a.ts", "b.ts"],
    });
  });

  it("parses tool_call input from JSON text and keeps tool_call_id", () => {
    const ev = normalizeEvent({
      seq: 3,
      kind: "tool_call",
      name: "read_file",
      tool_call_id: "c1",
      text: JSON.stringify({ path: "a.ts" }),
    });
    expect(ev).toMatchObject({ kind: "tool_call", id: "c1", input: { path: "a.ts" } });
  });

  it("maps title_suggested → title", () => {
    expect(normalizeEvent({ seq: 5, kind: "title_suggested", title: "Fix login" })).toEqual({
      seq: 5,
      kind: "title",
      title: "Fix login",
    });
  });

  it("coerces unknown git statuses and session states", () => {
    expect(normalizeEvent({ seq: 6, kind: "file_changed", path: "a.ts", status: "??" }))
      .toEqual({ seq: 6, kind: "file_changed", path: "a.ts", status: "M" });
    expect(normalizeEvent({ seq: 7, kind: "status", state: "warp" }))
      .toEqual({ seq: 7, kind: "status", state: "running" });
  });

  it("drops unknown kinds (usage/step_finish stay off the transcript)", () => {
    expect(normalizeEvent({ seq: 8, kind: "usage", input_tokens: 10 })).toBeNull();
    expect(normalizeEvent({ seq: 9, kind: "step_finish" })).toBeNull();
  });

  it("drops malformed frames", () => {
    expect(normalizeEvent(null)).toBeNull();
    expect(normalizeEvent("data")).toBeNull();
    expect(normalizeEvent({ kind: "text", text: "no seq" })).toBeNull();
  });
});
