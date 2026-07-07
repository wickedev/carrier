package api

// The runtime seam: the /api control plane drives the in-process session
// runtime (internal/server) through this narrow interface instead of the
// BFF's HTTP client (web/apps/bff/src/carrier.ts). *server.Server satisfies
// it; tests substitute a fake so no engine is needed.

import (
	"context"
	"net/http"

	"github.com/wickedev/carrier/internal/cp"
	"github.com/wickedev/carrier/internal/server"
)

// Runtime is what the control-plane routes need from the session runtime:
// open (create or resume) a session, deliver input (with optional per-turn
// overrides), interrupt, resolve HITL approvals/questions, stream events, and
// get notified when a session's Flight ends. It is exactly the exported
// in-process surface of internal/server (plan 02 Phase U3 + U6a).
type Runtime interface {
	Open(ctx context.Context, tenant string, opts server.SessionOptions) (string, error)
	SubmitTurn(ctx context.Context, sid, text string, steer bool, turn server.TurnOptions) error
	Interrupt(ctx context.Context, sid string) error
	ResolveApproval(sid, reqID string, allow bool) error
	AnswerQuestion(sid, reqID, answer string) error
	ServeSessionEvents(w http.ResponseWriter, r *http.Request, sid string)
	SetOnSessionEnd(func(sid string))
}

// Compile-time proof that the real runtime satisfies the seam.
var _ Runtime = (*server.Server)(nil)

// AttachRuntime wires the session runtime, the workspace manager, and the
// control-plane tenant into the API, and registers the session-end hook that
// finalizes session/run rows.
//
// tenant is the tenant string used for every runtime call. The unified server
// is single-tenant: cmd/carrier/main.go maps the one CARRIER_TOKEN onto the
// tenant "default" (main.go `server.New(..., map[string]string{token:
// "default"})`), so the control plane opens and resumes sessions as that same
// tenant — /v1 bearer clients and /api browser clients share ownership of the
// Store's sessions.
//
// Until AttachRuntime is called, the org/project routes work (they only need
// the DB) but session create/input/events and project provisioning answer
// 503 runtime_unavailable.
func (a *API) AttachRuntime(rt Runtime, ws *cp.Workspace, tenant string) {
	a.rt = rt
	a.ws = ws
	a.tenant = tenant
	// Run-row finalization (plan 02 Phase U3 step 4): when a session's Flight
	// ends, mark the session row idle and its non-terminal run(s) finished.
	rt.SetOnSessionEnd(a.onSessionEnd)
}
