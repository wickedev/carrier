package api

// Real-runtime integration: a genuine *server.Server (FileStore + fake-engine
// Factory, the internal/server/server_test.go newTestServerAt pattern) behind
// the Runtime seam, proving the full in-process path — cookie login → project
// → session (real Flight) → input → SSE → session end finalizes the rows.

import (
	"bufio"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wickedev/carrier/internal/agent"
	"github.com/wickedev/carrier/internal/cp"
	"github.com/wickedev/carrier/internal/flight"
	"github.com/wickedev/carrier/internal/server"
	"github.com/wickedev/carrier/internal/store"
	"github.com/wickedev/carrier/internal/tower"
)

// fakeEngine emits one text event and finishes the step (copied from
// internal/server/server_test.go — it is unexported there).
type fakeEngine struct{ reply string }

func (e fakeEngine) Name() string { return "fake" }

func (e fakeEngine) RunStep(_ context.Context, in agent.StepInput) (agent.StepResult, error) {
	if in.OnEvent != nil {
		in.OnEvent(agent.StreamEvent{Kind: agent.EvText, Text: e.reply})
	}
	return agent.StepResult{Text: e.reply, Done: true}, nil
}

func TestControlPlaneWithRealServer(t *testing.T) {
	st, err := store.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	tw := tower.New(16)
	factory := func(sid, tenant string, opts server.SessionOptions) (*flight.Flight, func()) {
		f := flight.New(flight.Config{
			ID:     sid,
			System: "test",
			Engine: fakeEngine{reply: "hello from real runtime"},
			Store:  st,
		})
		return f, nil
	}
	srv := server.New(tw, factory, st, map[string]string{"tok": "default"})
	t.Cleanup(srv.Shutdown)

	a, ts := newTestAPI(t, devConfig())
	a.AttachRuntime(srv, &cp.Workspace{Root: t.TempDir()}, "default")

	cookie, orgID := loginDev(t, ts)
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"Real"}`)
	proj := decode[projectDTO](t, b)

	code, b := request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{"title":"Live"}`)
	if code != 201 {
		t.Fatalf("create session = %d %s", code, b)
	}
	sess := decode[sessionDTO](t, b)
	if sess.ID == "" || sess.Status != "running" {
		t.Fatalf("session = %+v", sess)
	}

	// Subscribe to events BEFORE input so the live text event can't be missed
	// (history replay covers reconnects, but this keeps the test simple).
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	evReq, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/sessions/"+sess.ID+"/events", nil)
	evReq.AddCookie(cookie)
	evResp, err := http.DefaultClient.Do(evReq)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	defer evResp.Body.Close()
	if evResp.StatusCode != http.StatusOK {
		t.Fatalf("events status = %d, want 200", evResp.StatusCode)
	}

	if code, b := request(t, ts, "POST", "/api/sessions/"+sess.ID+"/input", cookie, `{"text":"hi"}`); code != 200 {
		t.Fatalf("input = %d %s", code, b)
	}

	// One text event through the real hub/store is enough (SSE content
	// assertions beyond that live in internal/server's own tests).
	found := false
	sc := bufio.NewScanner(evResp.Body)
	for sc.Scan() {
		if strings.Contains(sc.Text(), "hello from real runtime") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("did not observe the engine reply on the /api SSE stream")
	}
	cancel() // detach the SSE client before shutting the runtime down

	// Shutdown ends the Flight → the session-end hook must settle the rows.
	srv.Shutdown()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var status string
		if err := a.db.QueryRow(a.db.Rebind(
			`SELECT status FROM session WHERE id = ?`), sess.ID).Scan(&status); err != nil {
			t.Fatalf("session row: %v", err)
		}
		if status == "idle" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session status = %q, want idle after shutdown", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, b = request(t, ts, "GET", "/api/projects/"+proj.ID+"/runs", cookie, "")
	runs := decode[[]runDTO](t, b)
	if len(runs) != 1 || runs[0].Status != "succeeded" || runs[0].FinishedAt == nil {
		t.Fatalf("runs after shutdown = %+v, want one succeeded run", runs)
	}
}
