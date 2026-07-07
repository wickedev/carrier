import * as React from "react";
import { useParams } from "react-router";
import { useStore } from "zustand";
import { useQueryClient } from "@tanstack/react-query";
import { Files, GitCompareArrows } from "lucide-react";

import { api, eventsUrl } from "../api/client";
import {
  useSession,
  useSessionUsage,
  useSessionModelDefaults,
  useProject,
  qk,
} from "../api/queries";
import {
  useSessionStream,
  connectSessionStream,
} from "../session/stream";
import { IdeLayout } from "../components/ide/IdeLayout";
import { FileTree } from "../components/ide/FileTree";
import { EditorDiff } from "../components/ide/EditorDiff";
import { AgentPanel } from "../components/ide/AgentPanel";
import { TopBar } from "../components/ide/TopBar";
import { ErrorBoundary } from "../components/ErrorBoundary";
import { Toggle } from "../components/primitives";

/** /:org/:project/s/:session — the IDE split-view (Req 8–11). */
export function SessionPage() {
  const { org = "", project = "", session: sessionId = "" } = useParams();
  const qc = useQueryClient();
  const sessionQ = useSession(sessionId);
  // The repo binding lives on the Project (Project.repo), not the Session.
  // When bound, promote OPENS A PR; when unbound, it MERGES directly to base.
  // Tri-state: undefined until the project loads, so the TopBar never presents a
  // definite (destructive) promote action before the binding is known.
  const projectQ = useProject(project);
  const repoBound = projectQ.data ? Boolean(projectQ.data.repo) : undefined;
  // Effective model-param defaults shown (as real values) in the composer. The
  // server resolves them exactly as session creation does (org⊕project⊕plugins,
  // engine default filled in), so the composer never shows the wrong model when
  // the default lives at org scope. A loading fallback keeps the face stable.
  const modelDefaultsQ = useSessionModelDefaults(sessionId, { retry: false });
  const composerDefaults = modelDefaultsQ.data ?? {
    model: "claude-opus-4-8",
    effort: "" as const,
    planMode: sessionQ.data?.planMode ?? false,
  };
  // Per-session usage/cost (Req 20). Poll while the session is running; tolerate
  // the endpoint being unavailable (don't surface a hard error in the IDE).
  const usageQ = useSessionUsage(sessionId, {
    retry: false,
    refetchInterval: 15_000,
  });

  const stream = useSessionStream;
  const events = useStore(stream, (s) => s.events);
  const userMessages = useStore(stream, (s) => s.userMessages);
  const status = useStore(stream, (s) => s.status);
  const approvals = useStore(stream, (s) => s.pendingApprovals);
  const questions = useStore(stream, (s) => s.pendingQuestions);
  const connection = useStore(stream, (s) => s.connection);

  const [selectedPath, setSelectedPath] = React.useState<string | null>(null);
  const [mode, setMode] = React.useState<"file" | "diff">("file");
  const [fileRefreshToken, setFileRefreshToken] = React.useState(0);
  const [treeRefreshToken, setTreeRefreshToken] = React.useState(0);
  const [sending, setSending] = React.useState(false);
  const [deciding, setDeciding] = React.useState<string | null>(null);
  const [answering, setAnswering] = React.useState<string | null>(null);
  const [prUrl, setPrUrl] = React.useState<string | null>(null);
  const [promoting, setPromoting] = React.useState(false);
  const [promoteStatus, setPromoteStatus] = React.useState<string | null>(null);

  // Names of dispatched tool calls, keyed by call id, so a tool_result can tell
  // whether the working copy may have changed (edit/write/bash).
  const toolNames = React.useRef<Map<string, string>>(new Map());
  const lastSeq = React.useRef<number>(-1);

  // Reset + connect the stream when the session changes.
  React.useEffect(() => {
    stream.getState().reset(sessionId);
    lastSeq.current = -1;
    toolNames.current.clear();
    const dispose = connectSessionStream(eventsUrl(sessionId), { store: stream });
    return dispose;
  }, [sessionId, stream]);

  // React to stream events: refresh the working copy when a file may have
  // changed (file_changed, or a mutating tool finishing), and pick up titles.
  const refreshOpenFile = React.useCallback(() => {
    if (!selectedPath) return;
    setFileRefreshToken((t) => t + 1);
    void qc.invalidateQueries({ queryKey: qk.file(sessionId, selectedPath) });
    void qc.invalidateQueries({ queryKey: qk.diff(sessionId, selectedPath) });
  }, [selectedPath, sessionId, qc]);

  React.useEffect(() => {
    for (const e of events) {
      if (e.seq <= lastSeq.current) continue;
      lastSeq.current = e.seq;
      if (e.kind === "tool_call") {
        toolNames.current.set(e.id, e.name);
      } else if (e.kind === "tool_result") {
        const name = toolNames.current.get(e.id);
        // These can mutate the working copy → refresh tree + open file.
        const mutating =
          name === "edit" ||
          name === "multi_edit" ||
          name === "apply_patch" ||
          name === "notebook_edit" ||
          name === "write" ||
          name === "bash";
        if (mutating) {
          setTreeRefreshToken((t) => t + 1);
          refreshOpenFile();
        }
      } else if (e.kind === "file_changed") {
        setTreeRefreshToken((t) => t + 1);
        if (e.path === selectedPath) {
          setFileRefreshToken((t) => t + 1);
          // also invalidate Query cache for that file/diff
          void qc.invalidateQueries({ queryKey: qk.file(sessionId, e.path) });
          void qc.invalidateQueries({ queryKey: qk.diff(sessionId, e.path) });
        }
      } else if (e.kind === "title") {
        // The runtime auto-generated a session title (the control plane has already
        // persisted it). Refresh the session detail (drives the TopBar title)
        // and the project's session list (renders s.title).
        void qc.invalidateQueries({ queryKey: qk.session(sessionId) });
        void qc.invalidateQueries({ queryKey: qk.sessions(project) });
      }
    }
  }, [events, selectedPath, sessionId, project, qc, refreshOpenFile]);

  const onSend = async (
    text: string,
    opts: { steer: boolean; model?: string; effort?: string; planMode?: boolean },
  ) => {
    // Render the prompt immediately (Carrier doesn't echo user input on the stream).
    stream.getState().addUserMessage(text);
    setSending(true);
    try {
      await api.sendInput(sessionId, text, opts);
    } finally {
      setSending(false);
    }
  };

  const onInterrupt = () => void api.interrupt(sessionId);

  const onDecide = async (reqId: string, allow: boolean) => {
    setDeciding(reqId);
    try {
      await api.approve(sessionId, reqId, allow);
      stream.getState().resolveApproval(reqId);
    } finally {
      setDeciding(null);
    }
  };

  const onAnswer = async (reqId: string, answer: string) => {
    setAnswering(reqId);
    try {
      await api.answerQuestion(sessionId, reqId, answer);
      stream.getState().resolveQuestion(reqId);
    } finally {
      setAnswering(null);
    }
  };

  const onPromote = async () => {
    setPromoting(true);
    setPromoteStatus(null);
    try {
      const res = await api.promote(sessionId);
      if (res.prUrl) {
        setPrUrl(res.prUrl);
        setPromoteStatus("PR opened");
      } else if (res.ok) {
        setPromoteStatus("merged");
      } else {
        setPromoteStatus(res.message ?? "promote failed");
      }
      void qc.invalidateQueries({ queryKey: qk.session(sessionId) });
    } catch (e) {
      setPromoteStatus(e instanceof Error ? e.message : "promote failed");
    } finally {
      setPromoting(false);
    }
  };

  // Approval timeout (Req 11.4): an unanswered approval auto-denies. Deliver the
  // timeout-denial to the server (best-effort) and clear it from the pending list.
  const onApprovalExpire = (reqId: string) => {
    void api.approve(sessionId, reqId, false).catch(() => undefined);
    stream.getState().resolveApproval(reqId);
  };

  const onSelect = (path: string) => {
    setSelectedPath(path);
  };

  return (
    <div className="flex h-full flex-col">
      <TopBar
        orgSlug={org}
        projectId={project}
        session={sessionQ.data}
        repoBound={repoBound}
        status={status}
        connection={connection}
        onPromote={onPromote}
        promoting={promoting}
        prUrl={prUrl}
        promoteStatus={promoteStatus}
        usage={usageQ.data}
        usageLoading={usageQ.isLoading}
      />
      <div className="min-h-0 flex-1">
        <ErrorBoundary>
          <IdeLayout
            tree={
              <FileTree
                sessionId={sessionId}
                selectedPath={selectedPath}
                onSelect={onSelect}
                refreshToken={treeRefreshToken}
              />
            }
            editor={
              <div className="flex h-full flex-col">
                <div className="flex h-9 items-center gap-1 border-b border-line px-2">
                  <Toggle
                    variant="subtle"
                    value={mode}
                    onChange={setMode}
                    options={[
                      {
                        value: "file",
                        label: " File",
                        icon: <Files className="h-3.5 w-3.5" aria-hidden />,
                      },
                      {
                        value: "diff",
                        label: " Diff",
                        icon: <GitCompareArrows className="h-3.5 w-3.5" aria-hidden />,
                      },
                    ]}
                  />
                  {selectedPath ? (
                    <span className="ml-auto truncate font-mono text-xs text-fg-muted">
                      {selectedPath}
                    </span>
                  ) : null}
                </div>
                <div className="min-h-0 flex-1">
                  <EditorDiff
                    sessionId={sessionId}
                    path={selectedPath}
                    mode={mode}
                    refreshToken={fileRefreshToken}
                  />
                </div>
              </div>
            }
            agent={
              <AgentPanel
                events={events}
                userMessages={userMessages}
                approvals={approvals}
                questions={questions}
                running={status === "running"}
                sending={sending}
                onSend={onSend}
                onInterrupt={onInterrupt}
                onDecide={onDecide}
                decidingReqId={deciding}
                onApprovalExpire={onApprovalExpire}
                onAnswer={onAnswer}
                answeringReqId={answering}
                defaults={composerDefaults}
              />
            }
          />
        </ErrorBoundary>
      </div>
    </div>
  );
}
