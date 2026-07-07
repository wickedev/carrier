package cp

import (
	"context"
	"testing"
)

func TestWebhookSourceCRUD(t *testing.T) {
	forEachDialect(t, func(t *testing.T, db *DB) {
		ctx := context.Background()

		// Create with defaults: created_at → Now(); org-scoped (nil project).
		if err := db.CreateWebhookSource(ctx, WebhookSource{
			ID: "src-1", OrgID: "org-1", Provider: "github", SigningSecretEnc: "enc-aaa",
		}); err != nil {
			t.Fatalf("CreateWebhookSource: %v", err)
		}
		s, ok, err := db.GetWebhookSource(ctx, "src-1")
		if err != nil || !ok {
			t.Fatalf("GetWebhookSource = (%v, %v, %v)", s, ok, err)
		}
		if s.CreatedAt == "" || s.ProjectID != nil || s.LastDeliveryAt != nil {
			t.Fatalf("defaults/nullables wrong: %+v", s)
		}
		if s.SigningSecretEnc != "enc-aaa" {
			t.Fatalf("secret lost: %q", s.SigningSecretEnc)
		}

		// Project-scoped source.
		if err := db.CreateWebhookSource(ctx, WebhookSource{
			ID: "src-2", OrgID: "org-1", ProjectID: strPtr("proj-1"),
			Provider: "sentry", SigningSecretEnc: "enc-bbb",
		}); err != nil {
			t.Fatalf("CreateWebhookSource project-scoped: %v", err)
		}

		// ListByOrg returns both; project filter narrows to src-2 only.
		all, err := db.ListWebhookSources(ctx, "org-1", "")
		if err != nil || len(all) != 2 {
			t.Fatalf("ListWebhookSources(org) = (%d, %v), want 2", len(all), err)
		}
		scoped, err := db.ListWebhookSources(ctx, "org-1", "proj-1")
		if err != nil || len(scoped) != 1 || scoped[0].ID != "src-2" {
			t.Fatalf("ListWebhookSources(project) = %+v, %v", scoped, err)
		}

		// UpdateSecret rotates; TouchLastDelivery stamps.
		if err := db.UpdateWebhookSecret(ctx, "src-1", "enc-rotated"); err != nil {
			t.Fatalf("UpdateWebhookSecret: %v", err)
		}
		if err := db.TouchWebhookLastDelivery(ctx, "src-1", ""); err != nil {
			t.Fatalf("TouchWebhookLastDelivery: %v", err)
		}
		s, _, _ = db.GetWebhookSource(ctx, "src-1")
		if s.SigningSecretEnc != "enc-rotated" || s.LastDeliveryAt == nil {
			t.Fatalf("after rotate/touch: %+v", s)
		}

		// Missing source errors; unknown get → ok=false.
		if err := db.UpdateWebhookSecret(ctx, "nope", "x"); err == nil {
			t.Fatal("UpdateWebhookSecret(nope) succeeded")
		}
		if _, ok, err := db.GetWebhookSource(ctx, "nope"); ok || err != nil {
			t.Fatalf("GetWebhookSource(nope) = (%v, %v)", ok, err)
		}
	})
}

func TestAutomationCRUD(t *testing.T) {
	forEachDialect(t, func(t *testing.T, db *DB) {
		ctx := context.Background()

		if err := db.CreateAutomation(ctx, Automation{
			ID: "auto-1", OrgID: "org-1", ProjectID: "proj-1", Name: "fix-sentry",
			Enabled: true, TriggerJSON: `{"source":"sentry"}`, Policy: "gate_pr",
			PlaybookJSON: `{"model":"opus"}`,
		}); err != nil {
			t.Fatalf("CreateAutomation: %v", err)
		}
		a, ok, err := db.GetAutomation(ctx, "auto-1")
		if err != nil || !ok {
			t.Fatalf("GetAutomation = (%v, %v, %v)", a, ok, err)
		}
		if !a.Enabled || a.Rev != 1 || a.CreatedAt == "" || a.UpdatedAt == "" {
			t.Fatalf("defaults wrong: %+v", a)
		}
		if a.TriggerJSON != `{"source":"sentry"}` || a.Policy != "gate_pr" {
			t.Fatalf("blobs lost: %+v", a)
		}

		// Disabled automation for ListEnabled coverage.
		if err := db.CreateAutomation(ctx, Automation{
			ID: "auto-2", OrgID: "org-1", ProjectID: "proj-1", Name: "off",
			Enabled: false, TriggerJSON: "{}", Policy: "auto", PlaybookJSON: "{}",
		}); err != nil {
			t.Fatalf("CreateAutomation auto-2: %v", err)
		}

		byOrg, err := db.ListAutomationsByOrg(ctx, "org-1")
		if err != nil || len(byOrg) != 2 {
			t.Fatalf("ListAutomationsByOrg = (%d, %v), want 2", len(byOrg), err)
		}
		enabled, err := db.ListEnabledAutomations(ctx)
		if err != nil || len(enabled) != 1 || enabled[0].ID != "auto-1" {
			t.Fatalf("ListEnabledAutomations = %+v, %v", enabled, err)
		}

		// Update bumps rev and mutates fields.
		if err := db.UpdateAutomation(ctx, Automation{
			ID: "auto-1", Name: "renamed", Enabled: true,
			TriggerJSON: `{"source":"github"}`, Policy: "auto", PlaybookJSON: `{"model":"sonnet"}`,
		}); err != nil {
			t.Fatalf("UpdateAutomation: %v", err)
		}
		a, _, _ = db.GetAutomation(ctx, "auto-1")
		if a.Name != "renamed" || a.Policy != "auto" || a.Rev != 2 {
			t.Fatalf("after update: %+v", a)
		}

		// SetEnabled toggles + bumps rev.
		if err := db.SetAutomationEnabled(ctx, "auto-1", false); err != nil {
			t.Fatalf("SetAutomationEnabled: %v", err)
		}
		a, _, _ = db.GetAutomation(ctx, "auto-1")
		if a.Enabled || a.Rev != 3 {
			t.Fatalf("after set-enabled: %+v", a)
		}

		// Delete.
		if err := db.DeleteAutomation(ctx, "auto-1"); err != nil {
			t.Fatalf("DeleteAutomation: %v", err)
		}
		if _, ok, _ := db.GetAutomation(ctx, "auto-1"); ok {
			t.Fatal("automation still present after delete")
		}

		// Missing-row errors.
		if err := db.UpdateAutomation(ctx, Automation{ID: "nope"}); err == nil {
			t.Fatal("UpdateAutomation(nope) succeeded")
		}
		if err := db.DeleteAutomation(ctx, "nope"); err == nil {
			t.Fatal("DeleteAutomation(nope) succeeded")
		}
	})
}

func TestDeliveryCRUDAndDedup(t *testing.T) {
	forEachDialect(t, func(t *testing.T, db *DB) {
		ctx := context.Background()

		// In-window delivery (dedup should find it).
		if err := db.CreateDelivery(ctx, Delivery{
			ID: "dl-1", SourceID: "src-1", Provider: "github",
			ReceivedAt: "2026-07-08T12:00:00Z", SignatureOK: true,
			EventType: "issues", ExternalID: strPtr("guid-A"), PayloadJSON: "{}",
		}); err != nil {
			t.Fatalf("CreateDelivery dl-1: %v", err)
		}
		// Out-of-window delivery, same external_id (dedup should miss it).
		if err := db.CreateDelivery(ctx, Delivery{
			ID: "dl-old", SourceID: "src-1", Provider: "github",
			ReceivedAt: "2026-07-01T00:00:00Z", SignatureOK: true,
			EventType: "issues", ExternalID: strPtr("guid-A"), PayloadJSON: "{}",
		}); err != nil {
			t.Fatalf("CreateDelivery dl-old: %v", err)
		}
		// Unprocessed delivery (outcome NULL) with a different id.
		if err := db.CreateDelivery(ctx, Delivery{
			ID: "dl-2", SourceID: "src-1", Provider: "github",
			ReceivedAt: "2026-07-08T13:00:00Z", SignatureOK: false,
			EventType: "push", PayloadJSON: "{}",
		}); err != nil {
			t.Fatalf("CreateDelivery dl-2: %v", err)
		}

		// Defaults + nullable round-trip.
		bySrc, err := db.ListDeliveriesBySource(ctx, "src-1")
		if err != nil || len(bySrc) != 3 {
			t.Fatalf("ListDeliveriesBySource = (%d, %v), want 3", len(bySrc), err)
		}
		if bySrc[0].ID != "dl-2" {
			t.Fatalf("newest-first order wrong: %+v", bySrc)
		}
		if bySrc[0].ExternalID != nil || bySrc[0].Outcome != nil || bySrc[0].SignatureOK {
			t.Fatalf("nullables/bool wrong on dl-2: %+v", bySrc[0])
		}

		// Dedup: window start after dl-old but before dl-1 → only dl-1 matches.
		since := "2026-07-08T00:00:00Z"
		hits, err := db.RecentDeliveriesByExternalID(ctx, "src-1", "guid-A", since)
		if err != nil {
			t.Fatalf("RecentDeliveriesByExternalID: %v", err)
		}
		if len(hits) != 1 || hits[0].ID != "dl-1" {
			t.Fatalf("dedup in-window = %+v, want [dl-1]", hits)
		}
		// Wider window catches both.
		if hits, _ := db.RecentDeliveriesByExternalID(ctx, "src-1", "guid-A", "2026-06-01T00:00:00Z"); len(hits) != 2 {
			t.Fatalf("dedup wide window = %d, want 2", len(hits))
		}
		// Unknown external_id → empty.
		if hits, _ := db.RecentDeliveriesByExternalID(ctx, "src-1", "guid-Z", since); len(hits) != 0 {
			t.Fatalf("dedup unknown = %d, want 0", len(hits))
		}

		// ListUnprocessed returns only outcome-NULL rows (all 3 so far).
		if un, err := db.ListUnprocessedDeliveries(ctx); err != nil || len(un) != 3 {
			t.Fatalf("ListUnprocessedDeliveries = (%d, %v), want 3", len(un), err)
		}

		// SetOutcome classifies dl-1 → it drops out of the unprocessed set.
		if err := db.SetDeliveryOutcome(ctx, "dl-1", "run:run-9", strPtr("auto-1")); err != nil {
			t.Fatalf("SetDeliveryOutcome: %v", err)
		}
		un, err := db.ListUnprocessedDeliveries(ctx)
		if err != nil || len(un) != 2 {
			t.Fatalf("ListUnprocessedDeliveries after outcome = (%d, %v), want 2", len(un), err)
		}
		for _, dl := range un {
			if dl.ID == "dl-1" {
				t.Fatal("dl-1 still unprocessed after SetOutcome")
			}
		}
		bySrc, _ = db.ListDeliveriesBySource(ctx, "src-1")
		var dl1 Delivery
		for _, dl := range bySrc {
			if dl.ID == "dl-1" {
				dl1 = dl
			}
		}
		if dl1.Outcome == nil || *dl1.Outcome != "run:run-9" || dl1.AutomationID == nil || *dl1.AutomationID != "auto-1" {
			t.Fatalf("outcome not persisted: %+v", dl1)
		}

		// Missing delivery errors.
		if err := db.SetDeliveryOutcome(ctx, "nope", "x", nil); err == nil {
			t.Fatal("SetDeliveryOutcome(nope) succeeded")
		}
	})
}

func TestAPIKeyCRUD(t *testing.T) {
	forEachDialect(t, func(t *testing.T, db *DB) {
		ctx := context.Background()

		if err := db.CreateAPIKey(ctx, APIKey{
			ID: "key-1", OrgID: "org-1", Name: "ci", KeyHash: "hash-abc",
			ScopesJSON: `["runs:write"]`,
		}); err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		if err := db.CreateAPIKey(ctx, APIKey{
			ID: "key-2", OrgID: "org-1", Name: "readonly", KeyHash: "hash-def",
			ScopesJSON: `["runs:read"]`,
		}); err != nil {
			t.Fatalf("CreateAPIKey key-2: %v", err)
		}

		// GetByHash: bearer lookup.
		k, ok, err := db.GetAPIKeyByHash(ctx, "hash-abc")
		if err != nil || !ok {
			t.Fatalf("GetAPIKeyByHash = (%v, %v, %v)", k, ok, err)
		}
		if k.ID != "key-1" || k.CreatedAt == "" || k.LastUsedAt != nil || k.RevokedAt != nil {
			t.Fatalf("key-1 fields wrong: %+v", k)
		}
		if _, ok, err := db.GetAPIKeyByHash(ctx, "hash-missing"); ok || err != nil {
			t.Fatalf("GetAPIKeyByHash(missing) = (%v, %v)", ok, err)
		}

		byOrg, err := db.ListAPIKeysByOrg(ctx, "org-1")
		if err != nil || len(byOrg) != 2 {
			t.Fatalf("ListAPIKeysByOrg = (%d, %v), want 2", len(byOrg), err)
		}

		// Touch + revoke.
		if err := db.TouchAPIKeyLastUsed(ctx, "key-1"); err != nil {
			t.Fatalf("TouchAPIKeyLastUsed: %v", err)
		}
		if err := db.RevokeAPIKey(ctx, "key-1"); err != nil {
			t.Fatalf("RevokeAPIKey: %v", err)
		}
		k, _, _ = db.GetAPIKeyByHash(ctx, "hash-abc")
		if k.LastUsedAt == nil || k.RevokedAt == nil {
			t.Fatalf("after touch/revoke: %+v", k)
		}
		firstRevoke := *k.RevokedAt
		if err := db.RevokeAPIKey(ctx, "key-1"); err != nil {
			t.Fatalf("RevokeAPIKey (idempotent): %v", err)
		}
		k, _, _ = db.GetAPIKeyByHash(ctx, "hash-abc")
		if *k.RevokedAt != firstRevoke {
			t.Fatalf("revoked_at re-stamped: %q -> %q", firstRevoke, *k.RevokedAt)
		}

		// Missing-row errors.
		if err := db.RevokeAPIKey(ctx, "nope"); err == nil {
			t.Fatal("RevokeAPIKey(nope) succeeded")
		}
		if err := db.TouchAPIKeyLastUsed(ctx, "nope"); err == nil {
			t.Fatal("TouchAPIKeyLastUsed(nope) succeeded")
		}
	})
}
