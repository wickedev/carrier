package server

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The exported in-process surface (Open / SubmitInput) must return typed
// errors so the /api control plane can map them to HTTP codes with errors.Is
// instead of string matching.
func TestOpenTypedErrors(t *testing.T) {
	srv, st := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ctx := context.Background()

	// Resume of a session the Store has never seen → ErrUnknownSession.
	if _, err := srv.Open(ctx, "tenant-a", SessionOptions{Resume: "no-such-session"}); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("Open(resume unknown) = %v, want ErrUnknownSession", err)
	}

	// A fresh open succeeds and the session accepts in-process input.
	sid, err := srv.Open(ctx, "tenant-a", SessionOptions{})
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	if err := srv.SubmitInput(ctx, sid, "hi", false); err != nil {
		t.Fatalf("SubmitInput = %v", err)
	}
	waitForRecords(t, st, sid, 2)

	// Resuming while the Flight is still live → ErrSessionLive.
	if _, err := srv.Open(ctx, "tenant-a", SessionOptions{Resume: sid}); !errors.Is(err, ErrSessionLive) {
		t.Fatalf("Open(resume live) = %v, want ErrSessionLive", err)
	}

	// Input to a session with no live Flight → ErrUnknownSession.
	if err := srv.SubmitInput(ctx, "no-such-session", "hi", false); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("SubmitInput(unknown) = %v, want ErrUnknownSession", err)
	}
}

// Cross-tenant resume through the in-process surface → ErrWrongTenant.
func TestOpenWrongTenant(t *testing.T) {
	srv, st := newTestServer(t, map[string]string{"tok-a": "tenant-a", "tok-b": "tenant-b"})
	ctx := context.Background()

	sid, err := srv.Open(ctx, "tenant-a", SessionOptions{})
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	if err := srv.SubmitInput(ctx, sid, "hi", false); err != nil {
		t.Fatalf("SubmitInput = %v", err)
	}
	waitForRecords(t, st, sid, 2)

	if _, err := srv.Open(ctx, "tenant-b", SessionOptions{Resume: sid}); !errors.Is(err, ErrWrongTenant) {
		t.Fatalf("Open(cross-tenant resume) = %v, want ErrWrongTenant", err)
	}
}

// SetOnSessionEnd must fire once per session after the Flight ends and the
// per-session registries are cleaned up.
func TestSetOnSessionEnd(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a"})

	ended := make(chan string, 1)
	srv.SetOnSessionEnd(func(sid string) { ended <- sid })

	sid, err := srv.Open(context.Background(), "tenant-a", SessionOptions{})
	if err != nil {
		t.Fatalf("Open = %v", err)
	}

	// Shutdown ends every Flight; the drain goroutine must then invoke the
	// callback with the session ID.
	srv.Shutdown()
	select {
	case got := <-ended:
		if got != sid {
			t.Fatalf("onSessionEnd sid = %q, want %q", got, sid)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("onSessionEnd never fired after Shutdown")
	}

	// The registries must no longer list the session.
	srv.mu.RLock()
	_, owned := srv.owners[sid]
	_, hubbed := srv.hubs[sid]
	srv.mu.RUnlock()
	if owned || hubbed {
		t.Fatalf("session %s still registered after end (owner=%v hub=%v)", sid, owned, hubbed)
	}
}
