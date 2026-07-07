package server

// Exported in-process surface added for the /api control plane (plan 02 U6a):
// SubmitTurn / Interrupt / ResolveApproval / AnswerQuestion must return typed
// errors so /api can map them to HTTP codes with errors.Is — the same contract
// open_test.go pins for Open/SubmitInput.

import (
	"context"
	"errors"
	"testing"
)

func TestSubmitTurnTypedErrors(t *testing.T) {
	srv, st := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ctx := context.Background()

	sid, err := srv.Open(ctx, "tenant-a", SessionOptions{})
	if err != nil {
		t.Fatalf("Open = %v", err)
	}

	// A live session accepts a turn carrying overrides.
	effort := "high"
	plan := true
	if err := srv.SubmitTurn(ctx, sid, "hi", false, TurnOptions{
		Model: "some-model", Effort: &effort, PlanMode: &plan,
	}); err != nil {
		t.Fatalf("SubmitTurn = %v", err)
	}
	waitForRecords(t, st, sid, 2)

	// No live Flight → ErrUnknownSession.
	if err := srv.SubmitTurn(ctx, "no-such-session", "hi", false, TurnOptions{}); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("SubmitTurn(unknown) = %v, want ErrUnknownSession", err)
	}

	// SubmitInput must stay the no-override alias of SubmitTurn.
	if err := srv.SubmitInput(ctx, sid, "again", true); err != nil {
		t.Fatalf("SubmitInput = %v", err)
	}
}

func TestInterruptTypedErrors(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a"})
	ctx := context.Background()

	if err := srv.Interrupt(ctx, "no-such-session"); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("Interrupt(unknown) = %v, want ErrUnknownSession", err)
	}

	sid, err := srv.Open(ctx, "tenant-a", SessionOptions{})
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	if err := srv.Interrupt(ctx, sid); err != nil {
		t.Fatalf("Interrupt(live) = %v", err)
	}
}

func TestResolveApprovalAndAnswerTypedErrors(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{"tok-a": "tenant-a"})

	// No live Flight → ErrUnknownSession (no approver/asker registry).
	if err := srv.ResolveApproval("no-such-session", "req-1", true); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("ResolveApproval(unknown session) = %v, want ErrUnknownSession", err)
	}
	if err := srv.AnswerQuestion("no-such-session", "req-1", "yes"); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("AnswerQuestion(unknown session) = %v, want ErrUnknownSession", err)
	}

	sid, err := srv.Open(context.Background(), "tenant-a", SessionOptions{})
	if err != nil {
		t.Fatalf("Open = %v", err)
	}

	// Live session but no pending request under that id → ErrUnknownRequest.
	if err := srv.ResolveApproval(sid, "no-such-req", true); !errors.Is(err, ErrUnknownRequest) {
		t.Fatalf("ResolveApproval(unknown req) = %v, want ErrUnknownRequest", err)
	}
	if err := srv.AnswerQuestion(sid, "no-such-req", "yes"); !errors.Is(err, ErrUnknownRequest) {
		t.Fatalf("AnswerQuestion(unknown req) = %v, want ErrUnknownRequest", err)
	}
}
