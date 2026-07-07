package cp

import (
	"context"
	"math"
	"testing"
)

func recordOK(t *testing.T, db *DB, r UsageRecord) {
	t.Helper()
	if err := db.RecordSessionUsage(context.Background(), r); err != nil {
		t.Fatalf("RecordSessionUsage(%+v): %v", r, err)
	}
}

func TestUsageRecordAndAggregate(t *testing.T) {
	forEachDialect(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		recordOK(t, db, UsageRecord{
			ID: "u1", OrgID: "o1", ProjectID: "p1", SessionID: "s1",
			Model: "claude-x", InputTokens: 100, OutputTokens: 40, CostUSD: 0.5,
		})
		recordOK(t, db, UsageRecord{
			ID: "u2", OrgID: "o1", ProjectID: "p1", SessionID: "s2",
			Model: "claude-y", InputTokens: 10, OutputTokens: 2, CostUSD: 0.1,
		})
		recordOK(t, db, UsageRecord{
			ID: "u3", OrgID: "o1", ProjectID: "p2", SessionID: "s3",
			Model: "claude-x", InputTokens: 1, OutputTokens: 1, CostUSD: 0.01,
		})
		// A different org must not leak into o1's aggregates.
		recordOK(t, db, UsageRecord{
			ID: "u4", OrgID: "other", ProjectID: "px", SessionID: "sx",
			InputTokens: 999, OutputTokens: 999, CostUSD: 9,
		})

		totals, byProject, byModel, err := db.OrgUsage(ctx, "o1")
		if err != nil {
			t.Fatalf("OrgUsage: %v", err)
		}
		if totals.InputTokens != 111 || totals.OutputTokens != 43 || math.Abs(totals.CostUSD-0.61) > 1e-9 {
			t.Errorf("org totals = %+v, want 111/43/0.61", totals)
		}
		if len(byProject) != 2 || byProject[0].Key != "p1" || byProject[0].InputTokens != 110 ||
			byProject[1].Key != "p2" || byProject[1].InputTokens != 1 {
			t.Errorf("byProject = %+v", byProject)
		}
		if len(byModel) != 2 || byModel[0].Key != "claude-x" || byModel[0].InputTokens != 101 ||
			byModel[1].Key != "claude-y" || byModel[1].InputTokens != 10 {
			t.Errorf("byModel = %+v", byModel)
		}

		proj, err := db.ProjectUsage(ctx, "p1")
		if err != nil {
			t.Fatalf("ProjectUsage: %v", err)
		}
		if proj.InputTokens != 110 || proj.OutputTokens != 42 {
			t.Errorf("project usage = %+v, want 110/42", proj)
		}
		sess, err := db.SessionUsage(ctx, "s1")
		if err != nil {
			t.Fatalf("SessionUsage: %v", err)
		}
		if sess.InputTokens != 100 || sess.OutputTokens != 40 {
			t.Errorf("session usage = %+v, want 100/40", sess)
		}
		// Unknown ids aggregate to zeros, not errors (usage.ts rollup(["nope"])).
		if z, err := db.SessionUsage(ctx, "nope"); err != nil || z != (UsageTotals{}) {
			t.Errorf("unknown session usage = %+v (err %v), want zeros", z, err)
		}
	})
}

// A session can end more than once (resume revives the same sid) and the
// source metric is cumulative — re-recording must REPLACE the session's row,
// never double-count it.
func TestUsageRecordIsUpsertPerSession(t *testing.T) {
	forEachDialect(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		recordOK(t, db, UsageRecord{
			ID: "u1", OrgID: "o1", ProjectID: "p1", SessionID: "s1",
			InputTokens: 100, OutputTokens: 40, CostUSD: 0.5,
		})
		// Second end with a larger cumulative total: replaces, id optional.
		recordOK(t, db, UsageRecord{
			OrgID: "o1", ProjectID: "p1", SessionID: "s1",
			Model: "claude-x", InputTokens: 150, OutputTokens: 60, CostUSD: 0.7,
		})
		totals, _, byModel, err := db.OrgUsage(ctx, "o1")
		if err != nil {
			t.Fatalf("OrgUsage: %v", err)
		}
		if totals.InputTokens != 150 || totals.OutputTokens != 60 || math.Abs(totals.CostUSD-0.7) > 1e-9 {
			t.Errorf("totals after re-record = %+v, want the replaced 150/60/0.7", totals)
		}
		if len(byModel) != 1 || byModel[0].Key != "claude-x" {
			t.Errorf("byModel after re-record = %+v, want the updated model only", byModel)
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM usage`).Scan(&n); err != nil || n != 1 {
			t.Errorf("usage rows = %d (err %v), want exactly 1", n, err)
		}
	})
}

func TestUsageRecordValidation(t *testing.T) {
	forEachDialect(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		if err := db.RecordSessionUsage(ctx, UsageRecord{ID: "x", SessionID: "s"}); err == nil {
			t.Error("missing org/project accepted")
		}
		// A brand-new session row without an id cannot be inserted.
		if err := db.RecordSessionUsage(ctx, UsageRecord{OrgID: "o", ProjectID: "p", SessionID: "new"}); err == nil {
			t.Error("insert without id accepted")
		}
	})
}
