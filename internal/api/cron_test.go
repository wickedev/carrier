package api

// Cron scheduler tests (plan 03 Phase 4): the pure firing decision (cronDue)
// and the scheduler driving createCronRun under an INJECTED clock over the fake
// runtime — a run is created with trigger_source=cron, and the same minute
// never fires twice.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/wickedev/carrier/internal/cp"
)

func TestCronDue(t *testing.T) {
	spec := mustParseCron(t, "0 3 * * *") // 03:00 daily
	since := time.Date(2026, 1, 1, 2, 59, 30, 0, time.UTC)
	// Before 03:00: not due.
	if _, due := cronDue(spec, since, time.Date(2026, 1, 1, 2, 59, 59, 0, time.UTC)); due {
		t.Error("cronDue fired before the scheduled minute")
	}
	// At/after 03:00: due, returning the 03:00 fire instant.
	fire, due := cronDue(spec, since, time.Date(2026, 1, 1, 3, 0, 5, 0, time.UTC))
	if !due {
		t.Fatal("cronDue did not fire at the scheduled minute")
	}
	if want := time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC); !fire.Equal(want) {
		t.Errorf("fire instant = %s, want %s", fire.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

// seedCronAutomation inserts an enabled cron automation bound to org+project.
func seedCronAutomation(t *testing.T, a *API, orgID, projectID, cron string) string {
	t.Helper()
	trig, _ := json.Marshal(triggerSpec{Source: "cron", Cron: cron})
	pb, _ := json.Marshal(playbookSpec{Prompt: "run the nightly job"})
	id := newID()
	if err := a.db.CreateAutomation(context.Background(), cp.Automation{
		ID: id, OrgID: orgID, ProjectID: projectID, Name: "Nightly",
		Enabled: true, TriggerJSON: string(trig), PlaybookJSON: string(pb),
	}); err != nil {
		t.Fatalf("create cron automation: %v", err)
	}
	return id
}

func TestCronSchedulerFires(t *testing.T) {
	a, ts, fake, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	ctx := t.Context()

	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"Web"}`)
	proj := decode[projectDTO](t, b)
	autoID := seedCronAutomation(t, a, orgID, proj.ID, "0 3 * * *")

	cs := a.newCronScheduler()
	clk := time.Date(2026, 1, 1, 2, 59, 30, 0, time.UTC)
	cs.now = func() time.Time { return clk }

	before := fake.openCount()

	// First tick arms the automation (records the baseline); it must NOT fire.
	cs.tick(ctx)
	if got := fake.openCount(); got != before {
		t.Fatalf("arming tick fired a run: opens %d → %d", before, got)
	}

	// Advance past 03:00 → the schedule is due → exactly one run.
	clk = time.Date(2026, 1, 1, 3, 0, 30, 0, time.UTC)
	cs.tick(ctx)
	if got := fake.openCount(); got != before+1 {
		t.Fatalf("scheduled tick opens = %d, want %d (one cron run)", got, before+1)
	}

	// A repeat tick in the same minute must NOT double-fire.
	cs.tick(ctx)
	if got := fake.openCount(); got != before+1 {
		t.Fatalf("same-minute re-tick double-fired: opens = %d, want %d", got, before+1)
	}

	// The run carries trigger_source=cron and the automation id.
	runs, err := a.db.ListRuns(ctx, proj.ID, "")
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	var cronRuns int
	for _, r := range runs {
		if r.TriggerSource == cp.TriggerCron {
			cronRuns++
			if r.AutomationID == nil || *r.AutomationID != autoID {
				t.Errorf("cron run automation_id = %v, want %s", r.AutomationID, autoID)
			}
			if r.Status != cp.RunRunning || r.SessionID == nil {
				t.Errorf("cron run = %+v, want running with a session", r)
			}
		}
	}
	if cronRuns != 1 {
		t.Fatalf("cron runs = %d, want exactly 1", cronRuns)
	}
}

// TestCronSchedulerIgnoresNonCron confirms webhook automations are skipped by
// the cron scan (only Source=="cron" with a Cron expr fires).
func TestCronSchedulerIgnoresNonCron(t *testing.T) {
	a, ts, fake, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	ctx := t.Context()
	_, b := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"Web"}`)
	proj := decode[projectDTO](t, b)
	// A webhook automation (Source=github), not a cron one.
	seedAutomation(t, a, orgID, proj.ID, "agent-fix", "auto")

	cs := a.newCronScheduler()
	clk := time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)
	cs.now = func() time.Time { return clk }
	before := fake.openCount()
	cs.tick(ctx)
	clk = clk.Add(48 * time.Hour)
	cs.tick(ctx)
	if got := fake.openCount(); got != before {
		t.Errorf("cron scheduler fired a non-cron automation: opens %d → %d", before, got)
	}
}
