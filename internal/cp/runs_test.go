package cp

import (
	"context"
	"testing"
)

func strPtr(s string) *string { return &s }

func TestRunCRUD(t *testing.T) {
	forEachDialect(t, func(t *testing.T, db *DB) {
		ctx := context.Background()

		// Create with defaults: status → queued, created_at → Now().
		if err := db.CreateRun(ctx, Run{
			ID: "run-1", ProjectID: "proj-1", TriggerSource: TriggerManual,
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		r, ok, err := db.GetRun(ctx, "run-1")
		if err != nil || !ok {
			t.Fatalf("GetRun = (%v, %v, %v)", r, ok, err)
		}
		if r.Status != RunQueued || r.CreatedAt == "" {
			t.Fatalf("defaults not applied: status=%q created_at=%q", r.Status, r.CreatedAt)
		}
		if r.SessionID != nil || r.StartedAt != nil || r.FinishedAt != nil || r.CostUSD != nil || r.OutcomeJSON != nil {
			t.Fatalf("nullable fields not NULL on fresh run: %+v", r)
		}

		// Create with explicit fields.
		if err := db.CreateRun(ctx, Run{
			ID: "run-2", ProjectID: "proj-1", SessionID: strPtr("sess-2"),
			TriggerSource: TriggerAPI, TriggerRef: strPtr("key-9"),
			Status: RunRunning, CreatedAt: "2026-07-08T00:00:01Z",
		}); err != nil {
			t.Fatalf("CreateRun explicit: %v", err)
		}
		r2, ok, err := db.GetRun(ctx, "run-2")
		if err != nil || !ok {
			t.Fatalf("GetRun run-2 = (%v, %v)", ok, err)
		}
		if r2.SessionID == nil || *r2.SessionID != "sess-2" ||
			r2.TriggerRef == nil || *r2.TriggerRef != "key-9" ||
			r2.TriggerSource != TriggerAPI || r2.Status != RunRunning {
			t.Fatalf("explicit fields lost: %+v", r2)
		}

		// Get of an unknown id → ok=false, no error.
		if _, ok, err := db.GetRun(ctx, "nope"); ok || err != nil {
			t.Fatalf("GetRun(nope) = (%v, %v), want (false, nil)", ok, err)
		}

		// webhook + cron trigger sources are accepted; automation_id round-trips.
		if err := db.CreateRun(ctx, Run{
			ID: "run-wh", ProjectID: "proj-1", TriggerSource: TriggerWebhook,
			AutomationID: strPtr("auto-1"),
		}); err != nil {
			t.Fatalf("CreateRun webhook: %v", err)
		}
		rwh, ok, err := db.GetRun(ctx, "run-wh")
		if err != nil || !ok {
			t.Fatalf("GetRun run-wh = (%v, %v)", ok, err)
		}
		if rwh.TriggerSource != TriggerWebhook || rwh.AutomationID == nil || *rwh.AutomationID != "auto-1" {
			t.Fatalf("webhook run automation_id lost: %+v", rwh)
		}
		if err := db.CreateRun(ctx, Run{ID: "run-cron", ProjectID: "proj-1", TriggerSource: TriggerCron}); err != nil {
			t.Fatalf("CreateRun cron: %v", err)
		}
		if rc, ok, _ := db.GetRun(ctx, "run-cron"); !ok || rc.AutomationID != nil {
			t.Fatalf("cron run: ok=%v automation_id=%v, want ok=true nil", ok, rc.AutomationID)
		}

		// Validation: bad trigger source / status, duplicate id.
		if err := db.CreateRun(ctx, Run{ID: "run-x", ProjectID: "p", TriggerSource: "bogus-source"}); err == nil {
			t.Fatal("CreateRun with invalid trigger_source succeeded")
		}
		if err := db.CreateRun(ctx, Run{ID: "run-x", ProjectID: "p", TriggerSource: TriggerAPI, Status: "bogus"}); err == nil {
			t.Fatal("CreateRun with invalid status succeeded")
		}
		if err := db.CreateRun(ctx, Run{ID: "run-1", ProjectID: "proj-1", TriggerSource: TriggerManual}); err == nil {
			t.Fatal("CreateRun with duplicate id succeeded")
		}
	})
}

func TestListRuns(t *testing.T) {
	forEachDialect(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		seed := []Run{
			{ID: "r-1", ProjectID: "p-1", TriggerSource: TriggerManual, Status: RunSucceeded, CreatedAt: "2026-07-08T00:00:01Z"},
			{ID: "r-2", ProjectID: "p-1", TriggerSource: TriggerAPI, Status: RunQueued, CreatedAt: "2026-07-08T00:00:02Z"},
			{ID: "r-3", ProjectID: "p-1", TriggerSource: TriggerAPI, Status: RunQueued, CreatedAt: "2026-07-08T00:00:03Z"},
			{ID: "r-other", ProjectID: "p-2", TriggerSource: TriggerManual, Status: RunQueued, CreatedAt: "2026-07-08T00:00:04Z"},
		}
		for _, r := range seed {
			if err := db.CreateRun(ctx, r); err != nil {
				t.Fatalf("CreateRun %s: %v", r.ID, err)
			}
		}

		// All runs of p-1, newest first; p-2's run excluded.
		all, err := db.ListRuns(ctx, "p-1", "")
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}
		gotIDs := make([]string, len(all))
		for i, r := range all {
			gotIDs[i] = r.ID
		}
		want := []string{"r-3", "r-2", "r-1"}
		if len(gotIDs) != 3 || gotIDs[0] != want[0] || gotIDs[1] != want[1] || gotIDs[2] != want[2] {
			t.Fatalf("ListRuns order = %v, want %v", gotIDs, want)
		}

		// Status filter.
		queued, err := db.ListRuns(ctx, "p-1", RunQueued)
		if err != nil {
			t.Fatalf("ListRuns(queued): %v", err)
		}
		if len(queued) != 2 || queued[0].ID != "r-3" || queued[1].ID != "r-2" {
			t.Fatalf("ListRuns(queued) = %+v, want [r-3 r-2]", queued)
		}

		// Unknown project → empty, no error.
		none, err := db.ListRuns(ctx, "p-none", "")
		if err != nil || len(none) != 0 {
			t.Fatalf("ListRuns(p-none) = (%v, %v), want empty", none, err)
		}
	})
}

func TestSetRunStatusTransitions(t *testing.T) {
	forEachDialect(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		if err := db.CreateRun(ctx, Run{ID: "r-1", ProjectID: "p-1", TriggerSource: TriggerManual}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		get := func() Run {
			t.Helper()
			r, ok, err := db.GetRun(ctx, "r-1")
			if err != nil || !ok {
				t.Fatalf("GetRun = (%v, %v)", ok, err)
			}
			return r
		}

		// queued → running stamps started_at.
		if err := db.SetRunStatus(ctx, "r-1", RunRunning); err != nil {
			t.Fatalf("SetRunStatus(running): %v", err)
		}
		r := get()
		if r.Status != RunRunning || r.StartedAt == nil || r.FinishedAt != nil {
			t.Fatalf("after running: %+v", r)
		}
		started := *r.StartedAt

		// running → awaiting_approval → running keeps the ORIGINAL started_at.
		if err := db.SetRunStatus(ctx, "r-1", RunAwaitingApproval); err != nil {
			t.Fatalf("SetRunStatus(awaiting_approval): %v", err)
		}
		if r = get(); r.Status != RunAwaitingApproval || r.StartedAt == nil || *r.StartedAt != started {
			t.Fatalf("after awaiting_approval: %+v", r)
		}
		if err := db.SetRunStatus(ctx, "r-1", RunRunning); err != nil {
			t.Fatalf("SetRunStatus(running again): %v", err)
		}
		if r = get(); *r.StartedAt != started {
			t.Fatalf("started_at re-stamped on re-entry: %q -> %q", started, *r.StartedAt)
		}

		// running → succeeded stamps finished_at once.
		if err := db.SetRunStatus(ctx, "r-1", RunSucceeded); err != nil {
			t.Fatalf("SetRunStatus(succeeded): %v", err)
		}
		r = get()
		if r.Status != RunSucceeded || r.FinishedAt == nil {
			t.Fatalf("after succeeded: %+v", r)
		}
		finished := *r.FinishedAt
		if err := db.SetRunStatus(ctx, "r-1", RunFailed); err != nil {
			t.Fatalf("SetRunStatus(failed): %v", err)
		}
		if r = get(); r.Status != RunFailed || *r.FinishedAt != finished {
			t.Fatalf("finished_at re-stamped on second terminal: %+v", r)
		}

		// Terminal without ever running: finished_at stamps, started_at stays NULL.
		if err := db.CreateRun(ctx, Run{ID: "r-2", ProjectID: "p-1", TriggerSource: TriggerAPI}); err != nil {
			t.Fatalf("CreateRun r-2: %v", err)
		}
		if err := db.SetRunStatus(ctx, "r-2", RunAborted); err != nil {
			t.Fatalf("SetRunStatus(aborted): %v", err)
		}
		r2, _, err := db.GetRun(ctx, "r-2")
		if err != nil {
			t.Fatalf("GetRun r-2: %v", err)
		}
		if r2.Status != RunAborted || r2.FinishedAt == nil || r2.StartedAt != nil {
			t.Fatalf("aborted-from-queued: %+v", r2)
		}

		// Invalid status and unknown run error out.
		if err := db.SetRunStatus(ctx, "r-1", "bogus"); err == nil {
			t.Fatal("SetRunStatus(bogus) succeeded")
		}
		if err := db.SetRunStatus(ctx, "no-such-run", RunRunning); err == nil {
			t.Fatal("SetRunStatus(no-such-run) succeeded")
		}
	})
}
