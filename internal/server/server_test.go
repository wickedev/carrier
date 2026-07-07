package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wickedev/carrier/internal/agent"
	"github.com/wickedev/carrier/internal/flight"
	"github.com/wickedev/carrier/internal/store"
	"github.com/wickedev/carrier/internal/tool"
	"github.com/wickedev/carrier/internal/tower"
)

// fakeEngine is a tiny Engine that emits one text event and returns a Done
// StepResult. It never calls a real provider.
type fakeEngine struct{ reply string }

func (e fakeEngine) Name() string { return "fake" }

func (e fakeEngine) RunStep(ctx context.Context, in agent.StepInput) (agent.StepResult, error) {
	if in.OnEvent != nil {
		in.OnEvent(agent.StreamEvent{Kind: agent.EvText, Text: e.reply})
	}
	return agent.StepResult{Text: e.reply, Done: true}, nil
}

// newTestServer wires a Server over a real FileStore and a fake-engine Factory.
func newTestServer(t *testing.T, tokens map[string]string) (*Server, store.Store) {
	t.Helper()
	return newTestServerAt(t, t.TempDir(), tokens)
}

// newTestServerAt is newTestServer over an existing store root, so a test can
// tear a server down and build a second one over the same durable state.
func newTestServerAt(t *testing.T, root string, tokens map[string]string) (*Server, store.Store) {
	t.Helper()
	st, err := store.NewFileStore(root)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	tw := tower.New(16)
	factory := func(sid, tenant string, opts SessionOptions) (*flight.Flight, func()) {
		f := flight.New(flight.Config{
			ID:     sid,
			System: "test",
			Engine: fakeEngine{reply: "hello from fake"},
			Store:  st,
		})
		return f, nil
	}
	srv := New(tw, factory, st, tokens)
	// Stop every Flight goroutine before the t.TempDir() FileStore is removed, so
	// no late append races with cleanup.
	t.Cleanup(srv.Shutdown)
	return srv, st
}

func createSession(t *testing.T, ts *httptest.Server, token string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sessions", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create status = %d, want 200", resp.StatusCode)
	}
	var cr createResponse
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if cr.SessionID == "" {
		t.Fatal("empty session_id")
	}
	return cr.SessionID
}

func postInput(t *testing.T, ts *httptest.Server, token, sid, text string, steer bool) int {
	t.Helper()
	body, _ := json.Marshal(inputRequest{Text: text, Steer: steer})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sessions/"+sid+"/input", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("input: %v", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// openEvents opens an SSE stream and returns the response. The caller must close
// resp.Body. ctx bounds the read so the test cannot hang.
func openEvents(t *testing.T, ctx context.Context, ts *httptest.Server, token, sid string) *http.Response {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/sessions/"+sid+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	return resp
}

// readUntilText scans SSE data lines until one DTO's text contains want, or the
// stream/context ends. It reports whether want was seen.
func readUntilText(r io.Reader, want string) bool {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var dto eventDTO
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &dto); err != nil {
			continue
		}
		if strings.Contains(dto.Text, want) {
			return true
		}
	}
	return false
}

func TestCreateInputStream(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	sid := createSession(t, ts, "tok-a")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp := openEvents(t, ctx, ts, "tok-a", sid)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events status = %d, want 200", resp.StatusCode)
	}

	if code := postInput(t, ts, "tok-a", sid, "hi", false); code != http.StatusAccepted {
		t.Fatalf("input status = %d, want 202", code)
	}

	if !readUntilText(resp.Body, "hello from fake") {
		t.Fatal("did not observe fake reply text in SSE stream")
	}
}

func TestFanOutTwoSubscribers(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	sid := createSession(t, ts, "tok-a")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r1 := openEvents(t, ctx, ts, "tok-a", sid)
	defer r1.Body.Close()
	r2 := openEvents(t, ctx, ts, "tok-a", sid)
	defer r2.Body.Close()

	if code := postInput(t, ts, "tok-a", sid, "hi", false); code != http.StatusAccepted {
		t.Fatalf("input status = %d, want 202", code)
	}

	got1 := make(chan bool, 1)
	got2 := make(chan bool, 1)
	go func() { got1 <- readUntilText(r1.Body, "hello from fake") }()
	go func() { got2 <- readUntilText(r2.Body, "hello from fake") }()

	for i, ch := range []chan bool{got1, got2} {
		select {
		case ok := <-ch:
			if !ok {
				t.Fatalf("subscriber %d did not receive event", i+1)
			}
		case <-ctx.Done():
			t.Fatalf("subscriber %d timed out", i+1)
		}
	}
}

func TestUnknownTokenUnauthorized(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sessions", nil)
	req.Header.Set("Authorization", "Bearer nope")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestNoAuthHeaderUnauthorized(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/sessions", "application/json", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestCrossTenantForbidden(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a", "tok-b": "tenant-b"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// tenant-a creates the session.
	sid := createSession(t, ts, "tok-a")

	// tenant-b tries to send input → 403.
	if code := postInput(t, ts, "tok-b", sid, "hi", false); code != http.StatusForbidden {
		t.Fatalf("cross-tenant input status = %d, want 403", code)
	}

	// tenant-b tries to stream events → 403.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp := openEvents(t, ctx, ts, "tok-b", sid)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-tenant events status = %d, want 403", resp.StatusCode)
	}
}

// readUntilQuestion scans SSE data lines until a `question` DTO whose prompt
// contains want, returning that DTO. ok is false if the stream/context ends
// first.
func readUntilQuestion(r io.Reader, want string) (eventDTO, bool) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var dto eventDTO
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &dto); err != nil {
			continue
		}
		if dto.Kind == "question" && strings.Contains(dto.Prompt, want) {
			return dto, true
		}
	}
	return eventDTO{}, false
}

// A pending ask_user question is not persisted to the Store and the hub does not
// buffer, so a question emitted before a connection would be lost on reconnect —
// blocking the tool. A fresh subscriber must have it re-surfaced.
func TestReconnectResurfacesPendingQuestion(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	sid := createSession(t, ts, "tok-a")

	// Grab the session's asker and register a pending question, as the ask_user
	// tool would. Ask blocks until answered, so run it in a goroutine.
	srv.mu.RLock()
	asker := srv.askers[sid]
	srv.mu.RUnlock()
	if asker == nil {
		t.Fatal("session has no asker")
	}
	answered := make(chan string, 1)
	go func() {
		ans, _ := asker.Ask(context.Background(), tool.AskRequest{
			Prompt:  "which file?",
			Choices: []string{"a.ts", "b.ts"},
		})
		answered <- ans
	}()

	// Wait until the question is registered as pending.
	deadline := time.Now().Add(5 * time.Second)
	for asker.Pending() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("question never became pending")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A fresh connection (simulating a reload) must re-surface the question.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp := openEvents(t, ctx, ts, "tok-a", sid)
	defer resp.Body.Close()
	dto, ok := readUntilQuestion(resp.Body, "which file?")
	if !ok {
		t.Fatal("reconnect did not re-surface the pending question")
	}
	if dto.ReqID == "" || len(dto.Choices) != 2 {
		t.Fatalf("re-surfaced question missing fields: %+v", dto)
	}
	// The seq must sit in the gap between history and the live range: a value at
	// or above liveSeqBase would advance a downstream monotonic forwarding guard
	// past every future live event and suppress the rest of the stream.
	if dto.Seq < resurfaceSeqBase || dto.Seq >= liveSeqBase {
		t.Fatalf("re-surfaced seq %d outside [%d, %d)", dto.Seq, resurfaceSeqBase, liveSeqBase)
	}

	// Answering via the asker unblocks the tool — proving the re-surfaced reqId
	// still correlates to the live pending question.
	if !asker.Resolve(dto.ReqID, "a.ts") {
		t.Fatalf("resolve of re-surfaced reqId %q failed", dto.ReqID)
	}
	select {
	case ans := <-answered:
		if ans != "a.ts" {
			t.Fatalf("answer = %q, want a.ts", ans)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tool did not unblock after answering re-surfaced question")
	}
}

func TestReconnectReplaysHistory(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	sid := createSession(t, ts, "tok-a")

	// Drive a turn to completion so history accumulates.
	if code := postInput(t, ts, "tok-a", sid, "hi", false); code != http.StatusAccepted {
		t.Fatalf("input status = %d, want 202", code)
	}

	// Poll the store until the assistant turn lands (the Flight runs async).
	deadline := time.Now().Add(5 * time.Second)
	for {
		recs, err := srv.store.History(context.Background(), store.SessionID(sid))
		if err == nil {
			for _, r := range recs {
				if strings.Contains(r.Text, "hello from fake") {
					goto connected
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("assistant turn never persisted")
		}
		time.Sleep(20 * time.Millisecond)
	}

connected:
	// A fresh (reconnecting) subscriber must see the prior text from history
	// replay even though no new live event is emitted for it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp := openEvents(t, ctx, ts, "tok-a", sid)
	defer resp.Body.Close()
	if !readUntilText(resp.Body, "hello from fake") {
		t.Fatal("reconnect did not replay history text")
	}
}

// postResume posts POST /v1/sessions with {"resume": sid} and returns the
// status code plus the session_id from the body (empty on error responses).
func postResume(t *testing.T, ts *httptest.Server, token, resume string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"resume": resume})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sessions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	defer resp.Body.Close()
	var cr createResponse
	_ = json.NewDecoder(resp.Body).Decode(&cr)
	return resp.StatusCode, cr.SessionID
}

// waitForRecords polls the store until the session's history holds at least n
// records (the Flight persists async), returning them.
func waitForRecords(t *testing.T, st store.Store, sid string, n int) []store.Record {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		recs, err := st.History(context.Background(), store.SessionID(sid))
		if err == nil && len(recs) >= n {
			return recs
		}
		if time.Now().After(deadline) {
			t.Fatalf("history never reached %d records (have %d)", n, len(recs))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A runtime restart must not lose a session: a second server over the SAME
// store root resumes the sid, replays the pre-restart history to a fresh
// subscriber, and continues Seq from disk with no duplicates.
func TestResumeAfterRestart(t *testing.T) {
	root := t.TempDir()
	tokens := map[string]string{"tok-a": "tenant-a"}

	// First life: create a session and drive one full turn.
	srv1, st1 := newTestServerAt(t, root, tokens)
	ts1 := httptest.NewServer(srv1.Handler())
	sid := createSession(t, ts1, "tok-a")
	if code := postInput(t, ts1, "tok-a", sid, "hi before restart", false); code != http.StatusAccepted {
		t.Fatalf("input status = %d, want 202", code)
	}
	pre := waitForRecords(t, st1, sid, 2) // user + assistant
	preLast := pre[len(pre)-1].Seq

	// "Restart": tear the server down but KEEP the store root.
	ts1.Close()
	srv1.Shutdown()

	// Second life over the same root.
	srv2, st2 := newTestServerAt(t, root, tokens)
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()

	code, got := postResume(t, ts2, "tok-a", sid)
	if code != http.StatusOK {
		t.Fatalf("resume status = %d, want 200", code)
	}
	if got != sid {
		t.Fatalf("resume returned session_id %q, want the original %q", got, sid)
	}

	// A fresh subscriber must see the pre-restart records via history replay.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp := openEvents(t, ctx, ts2, "tok-a", sid)
	defer resp.Body.Close()
	if !readUntilText(resp.Body, "hello from fake") {
		t.Fatal("resume did not replay pre-restart history")
	}

	// Drive another turn on the resumed session; Seq must continue from disk,
	// strictly monotonic, with no duplicates.
	if code := postInput(t, ts2, "tok-a", sid, "hi after restart", false); code != http.StatusAccepted {
		t.Fatalf("post-resume input status = %d, want 202", code)
	}
	recs := waitForRecords(t, st2, sid, 4) // + user + assistant
	seen := make(map[int]bool)
	last := 0
	for _, r := range recs {
		if seen[r.Seq] {
			t.Fatalf("duplicate seq %d after resume", r.Seq)
		}
		seen[r.Seq] = true
		if r.Seq <= last {
			t.Fatalf("seq not monotonic: %d after %d", r.Seq, last)
		}
		last = r.Seq
	}
	if last <= preLast {
		t.Fatalf("seq did not continue past pre-restart max: last %d, pre %d", last, preLast)
	}
	var afterUser bool
	for _, r := range recs {
		if strings.Contains(r.Text, "hi after restart") {
			afterUser = true
		}
	}
	if !afterUser {
		t.Fatal("post-resume turn not persisted to the same session log")
	}
}

// Resuming a session whose Flight is still live must be rejected with 409.
func TestResumeConflict(t *testing.T) {
	srv, st := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	sid := createSession(t, ts, "tok-a")
	// Drive a turn so the session exists in the Store index (the index is
	// touched on first append), then attempt to resume it while still live.
	if code := postInput(t, ts, "tok-a", sid, "hi", false); code != http.StatusAccepted {
		t.Fatalf("input status = %d, want 202", code)
	}
	waitForRecords(t, st, sid, 2)

	if code, _ := postResume(t, ts, "tok-a", sid); code != http.StatusConflict {
		t.Fatalf("resume of live session status = %d, want 409", code)
	}
}

// Resuming a session ID the Store has never seen must be a 404.
func TestResumeUnknown(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	if code, _ := postResume(t, ts, "tok-a", "no-such-session"); code != http.StatusNotFound {
		t.Fatalf("resume of unknown session status = %d, want 404", code)
	}
}

// GET /v1/sessions returns the Store's index so a control plane can discover
// what is resumable after a restart.
func TestListSessions(t *testing.T) {
	srv, st := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	sids := []string{createSession(t, ts, "tok-a"), createSession(t, ts, "tok-a")}
	for _, sid := range sids {
		if code := postInput(t, ts, "tok-a", sid, "hi "+sid, false); code != http.StatusAccepted {
			t.Fatalf("input status = %d, want 202", code)
		}
	}
	// Poll the index (not the log): Append writes the log line before touching
	// the index, so LastSeq can trail the visible history for an instant.
	for _, sid := range sids {
		deadline := time.Now().Add(5 * time.Second)
		for {
			m, ok, err := st.Index().Get(context.Background(), store.SessionID(sid))
			if err == nil && ok && m.LastSeq >= 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("index never reached last_seq 2 for %s (meta %+v)", sid, m)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/sessions", nil)
	req.Header.Set("Authorization", "Bearer tok-a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d, want 200", resp.StatusCode)
	}
	var out []sessionDTO
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	got := make(map[string]sessionDTO, len(out))
	for _, d := range out {
		got[d.SessionID] = d
	}
	for _, sid := range sids {
		d, ok := got[sid]
		if !ok {
			t.Fatalf("list missing session %s (got %+v)", sid, out)
		}
		if d.LastSeq < 2 {
			t.Fatalf("session %s last_seq = %d, want >= 2", sid, d.LastSeq)
		}
		if d.Status == "" || d.CreatedAt.IsZero() {
			t.Fatalf("session %s DTO missing metadata: %+v", sid, d)
		}
	}

	// The list endpoint still requires a valid token.
	reqBad, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/sessions", nil)
	reqBad.Header.Set("Authorization", "Bearer nope")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatalf("list unauth: %v", err)
	}
	defer respBad.Body.Close()
	if respBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth list status = %d, want 401", respBad.StatusCode)
	}
}

// Cross-tenant resume must be refused even after a restart wipes the
// in-memory owners map — ownership is durable in the store index.
func TestResumeCrossTenant(t *testing.T) {
	root := t.TempDir()
	tokens := map[string]string{"tok-a": "tenant-a", "tok-b": "tenant-b"}

	srv1, st := newTestServerAt(t, root, tokens)
	ts1 := httptest.NewServer(srv1.Handler())
	sid := createSession(t, ts1, "tok-a")
	if code := postInput(t, ts1, "tok-a", sid, "hello", false); code != http.StatusAccepted {
		t.Fatalf("input = %d, want 202", code)
	}
	waitForRecords(t, st, sid, 2)
	ts1.Close()
	srv1.Shutdown()

	srv2, _ := newTestServerAt(t, root, tokens)
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()

	if code, _ := postResume(t, ts2, "tok-b", sid); code != http.StatusForbidden {
		t.Fatalf("cross-tenant resume = %d, want 403", code)
	}
	code, got := postResume(t, ts2, "tok-a", sid)
	if code != http.StatusOK || got != sid {
		t.Fatalf("owner resume = %d sid=%q, want 200 %q", code, got, sid)
	}
}

// Ownerless (legacy) sessions are resumable only on single-tenant servers,
// where no cross-tenant claim is possible.
func TestResumeUnownedSession(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	legacy, err := store.NewFileStore(root)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	sid := "legacy-session"
	if err := legacy.Append(ctx, store.SessionID(sid), store.Record{
		Kind: store.KindTurn, Role: agent.RoleUser, Text: "old",
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}

	multi, _ := newTestServerAt(t, root, map[string]string{"tok-a": "tenant-a", "tok-b": "tenant-b"})
	tsM := httptest.NewServer(multi.Handler())
	if code, _ := postResume(t, tsM, "tok-a", sid); code != http.StatusForbidden {
		t.Fatalf("multi-tenant unowned resume = %d, want 403", code)
	}
	tsM.Close()
	multi.Shutdown()

	single, _ := newTestServerAt(t, root, map[string]string{"tok-a": "tenant-a"})
	tsS := httptest.NewServer(single.Handler())
	defer tsS.Close()
	code, got := postResume(t, tsS, "tok-a", sid)
	if code != http.StatusOK || got != sid {
		t.Fatalf("single-tenant unowned resume = %d sid=%q, want 200 %q", code, got, sid)
	}
}

// GET /v1/sessions returns only the caller's sessions.
func TestListSessionsTenantIsolation(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a", "tok-b": "tenant-b"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	sidA := createSession(t, ts, "tok-a")
	sidB := createSession(t, ts, "tok-b")

	fetch := func(token string) map[string]bool {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/sessions", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list status = %d, want 200", resp.StatusCode)
		}
		var dtos []sessionDTO
		if err := json.NewDecoder(resp.Body).Decode(&dtos); err != nil {
			t.Fatalf("decode list: %v", err)
		}
		got := make(map[string]bool, len(dtos))
		for _, d := range dtos {
			got[d.SessionID] = true
		}
		return got
	}

	a := fetch("tok-a")
	if !a[sidA] || a[sidB] {
		t.Fatalf("tenant-a list = %v, want only %s", a, sidA)
	}
	b := fetch("tok-b")
	if !b[sidB] || b[sidA] {
		t.Fatalf("tenant-b list = %v, want only %s", b, sidB)
	}
}
