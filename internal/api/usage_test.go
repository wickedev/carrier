package api

// Usage recording (session-end hook + SessionMeta.Cost via a fake index) and
// the persisted rollup endpoints — the BFF's usage.test.ts rollup scenarios
// (per-session / per-project / per-org) minus the SSE-relay accumulation the
// unified server no longer has (see usage.go header).

import (
	"context"
	"strings"
	"testing"

	"github.com/wickedev/carrier/internal/store"
)

// fakeUsageIndex returns a fixed cost per sid, standing in for the runtime
// Store's Index.
type fakeUsageIndex struct {
	costs map[string]float64
}

func (f *fakeUsageIndex) Get(_ context.Context, sid store.SessionID) (store.SessionMeta, bool, error) {
	cost, ok := f.costs[string(sid)]
	if !ok {
		return store.SessionMeta{}, false, nil
	}
	return store.SessionMeta{SessionID: sid, Cost: cost}, true, nil
}

func TestUsageRecordedAtSessionEndAndRolledUp(t *testing.T) {
	a, ts, fake, _ := newControlPlane(t)
	idx := &fakeUsageIndex{costs: map[string]float64{}}
	a.SetUsageIndex(idx)
	cookie, orgID := loginDev(t, ts)

	_, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"App"}`)
	proj := decode[projectDTO](t, body)

	_, body = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{"title":"S1"}`)
	s1 := decode[sessionDTO](t, body)
	_, body = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{"title":"S2"}`)
	s2 := decode[sessionDTO](t, body)

	// Nothing recorded before any session ends.
	_, body = request(t, ts, "GET", "/api/orgs/"+orgID+"/usage", cookie, "")
	if u := decode[map[string]any](t, body); u["costUsd"].(float64) != 0 {
		t.Errorf("pre-end usage = %+v, want zeros", u)
	}

	// End both sessions; the hook prices them off the index metadata.
	idx.costs[s1.ID] = 0.5
	idx.costs[s2.ID] = 0.25
	fake.endSession(t, s1.ID)
	fake.endSession(t, s2.ID)

	// Per-session (sessions.ts:274-279 shape).
	code, body := request(t, ts, "GET", "/api/sessions/"+s1.ID+"/usage", cookie, "")
	if code != 200 {
		t.Fatalf("session usage = %d %s", code, body)
	}
	su := decode[usageDTO](t, body)
	if su.CostUSD != 0.5 || su.InputTokens != 0 || su.CacheReadTokens != 0 {
		t.Errorf("session usage = %+v, want cost 0.5 (tokens 0 until U6)", su)
	}

	// Per-project rollup (projects.ts:388-398).
	code, body = request(t, ts, "GET", "/api/projects/"+proj.ID+"/usage", cookie, "")
	if code != 200 {
		t.Fatalf("project usage = %d %s", code, body)
	}
	if pu := decode[usageDTO](t, body); pu.CostUSD != 0.75 {
		t.Errorf("project usage = %+v, want cost 0.75", pu)
	}

	// Org rollup + breakdowns (orgs.ts:42-59 shape, plus byProject/byModel).
	code, body = request(t, ts, "GET", "/api/orgs/"+orgID+"/usage", cookie, "")
	if code != 200 {
		t.Fatalf("org usage = %d %s", code, body)
	}
	ou := decode[struct {
		usageDTO
		ByProject []usageGroupDTO `json:"byProject"`
		ByModel   []usageGroupDTO `json:"byModel"`
	}](t, body)
	if ou.CostUSD != 0.75 {
		t.Errorf("org usage = %+v, want cost 0.75", ou.usageDTO)
	}
	if len(ou.ByProject) != 1 || ou.ByProject[0].Key != proj.ID || ou.ByProject[0].CostUSD != 0.75 {
		t.Errorf("byProject = %+v", ou.ByProject)
	}

	// A resume → second end must REPLACE, not double-count (cumulative
	// metric; usage.go header).
	idx.costs[s1.ID] = 0.9
	fake.endSession(t, s1.ID)
	_, body = request(t, ts, "GET", "/api/projects/"+proj.ID+"/usage", cookie, "")
	if pu := decode[usageDTO](t, body); pu.CostUSD != 1.15 {
		t.Errorf("project usage after re-end = %+v, want 0.9+0.25", pu)
	}

	// Usage endpoints are membership-gated like everything else.
	if _, err := a.provisionLocalAccount("stranger2@example.com", "pw", "S"); err != nil {
		t.Fatal(err)
	}
	stranger := cookieNamed(t, devLogin(t, ts, "stranger2@example.com", "pw"), SessionCookie)
	for _, path := range []string{
		"/api/orgs/" + orgID + "/usage",
		"/api/projects/" + proj.ID + "/usage",
		"/api/sessions/" + s1.ID + "/usage",
	} {
		if code, body := request(t, ts, "GET", path, stranger, ""); code != 404 || !strings.Contains(string(body), "not_found") {
			t.Errorf("stranger %s = %d %s, want 404", path, code, body)
		}
	}
}

// Without a usage index attached (SetUsageIndex never called), the end hook
// still records a zero-cost row instead of failing.
func TestUsageRecordedWithoutIndex(t *testing.T) {
	a, ts, fake, _ := newControlPlane(t)
	cookie, orgID := loginDev(t, ts)
	_, body := request(t, ts, "POST", "/api/orgs/"+orgID+"/projects", cookie, `{"name":"App"}`)
	proj := decode[projectDTO](t, body)
	_, body = request(t, ts, "POST", "/api/projects/"+proj.ID+"/sessions", cookie, `{}`)
	sess := decode[sessionDTO](t, body)
	fake.endSession(t, sess.ID)

	var n int
	if err := a.db.QueryRow(a.db.Rebind(
		`SELECT COUNT(*) FROM usage WHERE session_id = ?`), sess.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("usage rows = %d (err %v), want 1", n, err)
	}
	_, body = request(t, ts, "GET", "/api/sessions/"+sess.ID+"/usage", cookie, "")
	if u := decode[usageDTO](t, body); u.CostUSD != 0 {
		t.Errorf("usage = %+v, want zero cost", u)
	}
}
