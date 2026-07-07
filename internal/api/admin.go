package api

// Admin control-plane routes for the trigger layer (plan 03 Phase 4): the
// browser-authed (/api/*) CRUD behind the Automations + Integrations tabs.
// Every route is cookie-authed via authed() (RequireAuth) in api.go; reads
// require org/resource membership (404 on non-member, never leaking existence),
// and mutations additionally require a manager (owner/admin) → 403 — mirroring
// config.go's resolveConfigRequest gate exactly.
//
// Secrets are surfaced ONCE: a webhook source's signing secret and an api key's
// plaintext are returned only in the create/rotate response and are stored
// encrypted (source) or hashed (key) at rest; list/get responses never carry
// them. dry-run is strictly read-only — it replays a candidate trigger against
// already-stored deliveries and creates nothing.

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/wickedev/carrier/internal/cp"
)

// registerAdminRoutes mounts the Phase 4 admin surface. Called from Handler().
func (a *API) registerAdminRoutes(authed func(pattern string, h http.HandlerFunc)) {
	// Automations.
	authed("GET /api/orgs/{org}/automations", a.handleListAutomations)
	authed("POST /api/orgs/{org}/automations", a.handleCreateAutomation)
	authed("GET /api/automations/{id}", a.handleGetAutomation)
	authed("PATCH /api/automations/{id}", a.handlePatchAutomation)
	authed("DELETE /api/automations/{id}", a.handleDeleteAutomation)
	authed("POST /api/automations/{id}/enable", a.handleSetAutomationEnabled(true))
	authed("POST /api/automations/{id}/disable", a.handleSetAutomationEnabled(false))
	authed("POST /api/automations/dry-run", a.handleAutomationDryRun)

	// Webhook sources.
	authed("GET /api/orgs/{org}/sources", a.handleListSources)
	authed("POST /api/orgs/{org}/sources", a.handleCreateSource)
	authed("POST /api/sources/{id}/rotate", a.handleRotateSource)
	authed("DELETE /api/sources/{id}", a.handleDeleteSource)
	authed("GET /api/sources/{id}/deliveries", a.handleListDeliveries)

	// API keys.
	authed("GET /api/orgs/{org}/keys", a.handleListKeys)
	authed("POST /api/orgs/{org}/keys", a.handleCreateKey)
	authed("DELETE /api/keys/{id}", a.handleRevokeKey)
}

// ── shared resource resolvers (membership + manager gate) ─────────────────────

// resolveOrgManager resolves the {org} path param to (orgID, manager) for the
// caller, writing the error response and returning ok=false when it has already
// answered (404 non-member, 403 non-manager when mutation).
func (a *API) resolveOrgManager(w http.ResponseWriter, r *http.Request, mutation bool) (orgID string, ok bool) {
	acct := AccountFrom(r.Context())
	org, role, err := a.resolveOrg(r.Context(), acct.ID, r.PathValue("org"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "org_lookup_failed")
		return "", false
	}
	if org == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return "", false
	}
	if mutation && !isManager(role) {
		writeError(w, http.StatusForbidden, "forbidden")
		return "", false
	}
	return org.ID, true
}

// orgGateByID resolves membership (and, for mutations, the manager gate) for a
// resource that lives in orgID, writing the error response itself.
func (a *API) orgGateByID(w http.ResponseWriter, r *http.Request, orgID string, mutation bool) bool {
	acct := AccountFrom(r.Context())
	role, err := a.membershipRole(r.Context(), acct.ID, orgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "membership_lookup_failed")
		return false
	}
	if role == "" {
		writeError(w, http.StatusNotFound, "not_found")
		return false
	}
	if mutation && !isManager(role) {
		writeError(w, http.StatusForbidden, "forbidden")
		return false
	}
	return true
}

// ── automations ───────────────────────────────────────────────────────────────

type automationDTO struct {
	ID        string          `json:"id"`
	OrgID     string          `json:"orgId"`
	ProjectID string          `json:"projectId"`
	Name      string          `json:"name"`
	Enabled   bool            `json:"enabled"`
	Trigger   json.RawMessage `json:"trigger"`
	Policy    string          `json:"policy"`
	Playbook  json.RawMessage `json:"playbook"`
	CreatedAt string          `json:"createdAt"`
	UpdatedAt string          `json:"updatedAt"`
	Rev       int64           `json:"rev"`
}

func rawOrNull(s string) json.RawMessage {
	if s == "" {
		return json.RawMessage("null")
	}
	return json.RawMessage(s)
}

func toAutomationDTO(au cp.Automation) automationDTO {
	return automationDTO{
		ID: au.ID, OrgID: au.OrgID, ProjectID: au.ProjectID, Name: au.Name,
		Enabled: au.Enabled, Trigger: rawOrNull(au.TriggerJSON), Policy: au.Policy,
		Playbook: rawOrNull(au.PlaybookJSON), CreatedAt: au.CreatedAt,
		UpdatedAt: au.UpdatedAt, Rev: au.Rev,
	}
}

func (a *API) handleListAutomations(w http.ResponseWriter, r *http.Request) {
	orgID, ok := a.resolveOrgManager(w, r, false)
	if !ok {
		return
	}
	autos, err := a.db.ListAutomationsByOrg(r.Context(), orgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "automation_lookup_failed")
		return
	}
	out := make([]automationDTO, 0, len(autos))
	for _, au := range autos {
		out = append(out, toAutomationDTO(au))
	}
	writeJSON(w, http.StatusOK, out)
}

// automationWriteBody is the create/patch shape. trigger/playbook are raw JSON
// objects validated by unmarshalling into triggerSpec/playbookSpec.
type automationWriteBody struct {
	ProjectID string          `json:"projectId"`
	Name      string          `json:"name"`
	Enabled   *bool           `json:"enabled"`
	Trigger   json.RawMessage `json:"trigger"`
	Policy    string          `json:"policy"`
	Playbook  json.RawMessage `json:"playbook"`
}

// validPolicies are the accepted automation.policy values (applyPolicy honors
// "auto"/"" specially and gates everything else).
var validPolicies = map[string]bool{
	"": true, "auto": true, "gate_pr": true, "gate_plan": true,
	"gate_merge": true, "gate_writes": true,
}

// validateTriggerJSON checks the raw trigger blob parses into a triggerSpec.
func validateTriggerJSON(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", true // absent trigger is allowed (matches anything)
	}
	var t triggerSpec
	if err := json.Unmarshal(raw, &t); err != nil {
		return "", false
	}
	return string(raw), true
}

func validatePlaybookJSON(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", true
	}
	var p playbookSpec
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", false
	}
	return string(raw), true
}

func (a *API) handleCreateAutomation(w http.ResponseWriter, r *http.Request) {
	orgID, ok := a.resolveOrgManager(w, r, true)
	if !ok {
		return
	}
	var body automationWriteBody
	if err := readJSON(r, &body); err != nil || body.Name == "" || body.ProjectID == "" {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	trigJSON, ok1 := validateTriggerJSON(body.Trigger)
	pbJSON, ok2 := validatePlaybookJSON(body.Playbook)
	if !ok1 || !ok2 || !validPolicies[body.Policy] {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	// The project must belong to this org (no cross-org automation).
	p, err := a.projectInOrg(r.Context(), body.ProjectID, orgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "project_lookup_failed")
		return
	}
	if p == nil {
		writeError(w, http.StatusBadRequest, "unknown_project")
		return
	}
	enabled := false
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	au := cp.Automation{
		ID: newID(), OrgID: orgID, ProjectID: body.ProjectID, Name: body.Name,
		Enabled: enabled, TriggerJSON: trigJSON, Policy: body.Policy, PlaybookJSON: pbJSON,
	}
	if err := a.db.CreateAutomation(r.Context(), au); err != nil {
		writeError(w, http.StatusInternalServerError, "automation_create_failed")
		return
	}
	created, _, _ := a.db.GetAutomation(r.Context(), au.ID)
	writeJSON(w, http.StatusCreated, toAutomationDTO(created))
}

// resolveAutomation loads the {id} automation and gates it by org membership /
// manager, writing the error response itself; ok=false means already answered.
func (a *API) resolveAutomation(w http.ResponseWriter, r *http.Request, mutation bool) (cp.Automation, bool) {
	au, found, err := a.db.GetAutomation(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "automation_lookup_failed")
		return cp.Automation{}, false
	}
	if !found {
		writeError(w, http.StatusNotFound, "not_found")
		return cp.Automation{}, false
	}
	if !a.orgGateByID(w, r, au.OrgID, mutation) {
		return cp.Automation{}, false
	}
	return au, true
}

func (a *API) handleGetAutomation(w http.ResponseWriter, r *http.Request) {
	au, ok := a.resolveAutomation(w, r, false)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, toAutomationDTO(au))
}

func (a *API) handlePatchAutomation(w http.ResponseWriter, r *http.Request) {
	au, ok := a.resolveAutomation(w, r, true)
	if !ok {
		return
	}
	var body automationWriteBody
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	if body.Name != "" {
		au.Name = body.Name
	}
	if body.Enabled != nil {
		au.Enabled = *body.Enabled
	}
	if len(body.Trigger) > 0 {
		trigJSON, valid := validateTriggerJSON(body.Trigger)
		if !valid {
			writeError(w, http.StatusBadRequest, "invalid_body")
			return
		}
		au.TriggerJSON = trigJSON
	}
	if len(body.Playbook) > 0 {
		pbJSON, valid := validatePlaybookJSON(body.Playbook)
		if !valid {
			writeError(w, http.StatusBadRequest, "invalid_body")
			return
		}
		au.PlaybookJSON = pbJSON
	}
	if body.Policy != "" {
		if !validPolicies[body.Policy] {
			writeError(w, http.StatusBadRequest, "invalid_body")
			return
		}
		au.Policy = body.Policy
	}
	if err := a.db.UpdateAutomation(r.Context(), au); err != nil {
		writeError(w, http.StatusInternalServerError, "automation_update_failed")
		return
	}
	updated, _, _ := a.db.GetAutomation(r.Context(), au.ID)
	writeJSON(w, http.StatusOK, toAutomationDTO(updated))
}

func (a *API) handleDeleteAutomation(w http.ResponseWriter, r *http.Request) {
	au, ok := a.resolveAutomation(w, r, true)
	if !ok {
		return
	}
	if err := a.db.DeleteAutomation(r.Context(), au.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "automation_delete_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *API) handleSetAutomationEnabled(enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		au, ok := a.resolveAutomation(w, r, true)
		if !ok {
			return
		}
		if err := a.db.SetAutomationEnabled(r.Context(), au.ID, enabled); err != nil {
			writeError(w, http.StatusInternalServerError, "automation_toggle_failed")
			return
		}
		updated, _, _ := a.db.GetAutomation(r.Context(), au.ID)
		writeJSON(w, http.StatusOK, toAutomationDTO(updated))
	}
}

// ── webhook sources ─────────────────────────────────────────────────────────

type sourceDTO struct {
	ID             string  `json:"id"`
	OrgID          string  `json:"orgId"`
	ProjectID      *string `json:"projectId"`
	Provider       string  `json:"provider"`
	EndpointURL    string  `json:"endpointUrl"`
	CreatedAt      string  `json:"createdAt"`
	LastDeliveryAt *string `json:"lastDeliveryAt"`
}

func endpointURL(provider, id string) string {
	return "/v1/webhooks/" + provider + "/" + id
}

func toSourceDTO(s cp.WebhookSource) sourceDTO {
	return sourceDTO{
		ID: s.ID, OrgID: s.OrgID, ProjectID: s.ProjectID, Provider: s.Provider,
		EndpointURL: endpointURL(s.Provider, s.ID), CreatedAt: s.CreatedAt,
		LastDeliveryAt: s.LastDeliveryAt,
	}
}

func (a *API) handleListSources(w http.ResponseWriter, r *http.Request) {
	orgID, ok := a.resolveOrgManager(w, r, false)
	if !ok {
		return
	}
	srcs, err := a.db.ListWebhookSources(r.Context(), orgID, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "source_lookup_failed")
		return
	}
	out := make([]sourceDTO, 0, len(srcs))
	for _, s := range srcs {
		out = append(out, toSourceDTO(s))
	}
	writeJSON(w, http.StatusOK, out)
}

var validProviders = map[string]bool{"github": true, "sentry": true, "generic": true}

func (a *API) handleCreateSource(w http.ResponseWriter, r *http.Request) {
	orgID, ok := a.resolveOrgManager(w, r, true)
	if !ok {
		return
	}
	var body struct {
		Provider  string  `json:"provider"`
		ProjectID *string `json:"projectId"`
	}
	if err := readJSON(r, &body); err != nil || !validProviders[body.Provider] {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	if body.ProjectID != nil && *body.ProjectID != "" {
		p, err := a.projectInOrg(r.Context(), *body.ProjectID, orgID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "project_lookup_failed")
			return
		}
		if p == nil {
			writeError(w, http.StatusBadRequest, "unknown_project")
			return
		}
	} else {
		body.ProjectID = nil
	}
	// Mint the signing secret ONCE, store it encrypted, return it in the clear
	// this one time so the caller can configure the provider.
	secret := newSigningSecret()
	enc, err := a.crypto.Encrypt(secret)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "encrypt_failed")
		return
	}
	src := cp.WebhookSource{
		ID: newID(), OrgID: orgID, ProjectID: body.ProjectID,
		Provider: body.Provider, SigningSecretEnc: enc,
	}
	if err := a.db.CreateWebhookSource(r.Context(), src); err != nil {
		writeError(w, http.StatusInternalServerError, "source_create_failed")
		return
	}
	created, _, _ := a.db.GetWebhookSource(r.Context(), src.ID)
	dto := toSourceDTO(created)
	writeJSON(w, http.StatusCreated, struct {
		sourceDTO
		Secret string `json:"secret"`
	}{sourceDTO: dto, Secret: secret})
}

// resolveSource loads the {id} source and gates it by org membership / manager.
func (a *API) resolveSource(w http.ResponseWriter, r *http.Request, mutation bool) (cp.WebhookSource, bool) {
	src, found, err := a.db.GetWebhookSource(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "source_lookup_failed")
		return cp.WebhookSource{}, false
	}
	if !found {
		writeError(w, http.StatusNotFound, "not_found")
		return cp.WebhookSource{}, false
	}
	if !a.orgGateByID(w, r, src.OrgID, mutation) {
		return cp.WebhookSource{}, false
	}
	return src, true
}

func (a *API) handleRotateSource(w http.ResponseWriter, r *http.Request) {
	src, ok := a.resolveSource(w, r, true)
	if !ok {
		return
	}
	secret := newSigningSecret()
	enc, err := a.crypto.Encrypt(secret)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "encrypt_failed")
		return
	}
	if err := a.db.UpdateWebhookSecret(r.Context(), src.ID, enc); err != nil {
		writeError(w, http.StatusInternalServerError, "rotate_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": src.ID, "secret": secret})
}

func (a *API) handleDeleteSource(w http.ResponseWriter, r *http.Request) {
	src, ok := a.resolveSource(w, r, true)
	if !ok {
		return
	}
	// cp has no DeleteWebhookSource; a raw DELETE in the api layer is allowed
	// (the loadDelivery precedent — cp is out of Phase 4 scope).
	if _, err := a.db.ExecContext(r.Context(), a.db.Rebind(
		`DELETE FROM webhook_source WHERE id = ?`), src.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "source_delete_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ── deliveries log ──────────────────────────────────────────────────────────

type deliveryDTO struct {
	ID          string  `json:"id"`
	Provider    string  `json:"provider"`
	ReceivedAt  string  `json:"receivedAt"`
	SignatureOK bool    `json:"signatureOk"`
	EventType   string  `json:"eventType"`
	ExternalID  *string `json:"externalId"`
	Outcome     *string `json:"outcome"`
}

func toDeliveryDTO(dl cp.Delivery) deliveryDTO {
	return deliveryDTO{
		ID: dl.ID, Provider: dl.Provider, ReceivedAt: dl.ReceivedAt,
		SignatureOK: dl.SignatureOK, EventType: dl.EventType,
		ExternalID: dl.ExternalID, Outcome: dl.Outcome,
	}
}

// handleListDeliveries is GET /api/sources/{id}/deliveries?limit=N (newest
// first; the log columns the Integrations tab renders: received_at, event_type,
// signature_ok, outcome).
func (a *API) handleListDeliveries(w http.ResponseWriter, r *http.Request) {
	src, ok := a.resolveSource(w, r, false)
	if !ok {
		return
	}
	dls, err := a.db.ListDeliveriesBySource(r.Context(), src.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "delivery_lookup_failed")
		return
	}
	limit := parseLimit(r, 100)
	if limit < len(dls) {
		dls = dls[:limit]
	}
	out := make([]deliveryDTO, 0, len(dls))
	for _, dl := range dls {
		out = append(out, toDeliveryDTO(dl))
	}
	writeJSON(w, http.StatusOK, out)
}

func parseLimit(r *http.Request, def int) int {
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// ── dry-run (read-only trigger replay) ──────────────────────────────────────

type dryRunRequest struct {
	SourceID string          `json:"sourceId"`
	Trigger  json.RawMessage `json:"trigger"`
	Limit    int             `json:"limit"`
}

type dryRunResponse struct {
	Received      int          `json:"received"`
	FilterDropped int          `json:"filterDropped"`
	WouldFire     int          `json:"wouldFire"`
	LatestMatch   *deliveryDTO `json:"latestMatch"`
}

// handleAutomationDryRun replays a candidate trigger against a source's stored
// deliveries and reports the counts the Integrations-tab dry-run panel shows. It
// creates nothing (read-only): membership of the source's org is required.
func (a *API) handleAutomationDryRun(w http.ResponseWriter, r *http.Request) {
	var body dryRunRequest
	if err := readJSON(r, &body); err != nil || body.SourceID == "" {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	src, found, err := a.db.GetWebhookSource(r.Context(), body.SourceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "source_lookup_failed")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if !a.orgGateByID(w, r, src.OrgID, false) {
		return
	}
	var trig triggerSpec
	if len(body.Trigger) > 0 && string(body.Trigger) != "null" {
		if err := json.Unmarshal(body.Trigger, &trig); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_trigger")
			return
		}
	}
	dls, err := a.db.ListDeliveriesBySource(r.Context(), src.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "delivery_lookup_failed")
		return
	}
	limit := body.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit < len(dls) {
		dls = dls[:limit]
	}

	var resp dryRunResponse
	// dls is newest-first, so the FIRST would-fire is the latest match.
	for i := range dls {
		dl := dls[i]
		resp.Received++
		// Mirror the real router: an unsigned delivery is never routed, so it can
		// never fire. Count it as received but not as a fire/filter candidate.
		if !dl.SignatureOK {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(dl.PayloadJSON), &payload); err != nil || payload == nil {
			payload = map[string]any{}
		}
		if trig.Source != "" && !equalFoldASCII(trig.Source, dl.Provider) {
			continue // out of scope for this trigger; not a filter drop
		}
		if !eventMatches(trig.Event, dl.EventType, payload) {
			continue
		}
		if !evalFilters(trig.Filters, payload) {
			resp.FilterDropped++
			continue
		}
		resp.WouldFire++
		if resp.LatestMatch == nil {
			d := toDeliveryDTO(dl)
			resp.LatestMatch = &d
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// equalFoldASCII is a tiny case-insensitive compare (avoids importing strings
// just for one call; provider names are ASCII).
func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// ── api keys ────────────────────────────────────────────────────────────────

type apiKeyDTO struct {
	ID         string   `json:"id"`
	OrgID      string   `json:"orgId"`
	Name       string   `json:"name"`
	Scopes     []string `json:"scopes"`
	CreatedAt  string   `json:"createdAt"`
	LastUsedAt *string  `json:"lastUsedAt"`
	RevokedAt  *string  `json:"revokedAt"`
}

func toAPIKeyDTO(k cp.APIKey) apiKeyDTO {
	scopes := []string{}
	if k.ScopesJSON != "" {
		_ = json.Unmarshal([]byte(k.ScopesJSON), &scopes)
	}
	return apiKeyDTO{
		ID: k.ID, OrgID: k.OrgID, Name: k.Name, Scopes: scopes,
		CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt, RevokedAt: k.RevokedAt,
	}
}

func (a *API) handleListKeys(w http.ResponseWriter, r *http.Request) {
	orgID, ok := a.resolveOrgManager(w, r, false)
	if !ok {
		return
	}
	keys, err := a.db.ListAPIKeysByOrg(r.Context(), orgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "key_lookup_failed")
		return
	}
	out := make([]apiKeyDTO, 0, len(keys))
	for _, k := range keys {
		out = append(out, toAPIKeyDTO(k)) // never carries key_hash
	}
	writeJSON(w, http.StatusOK, out)
}

var validScopes = map[string]bool{"runs:write": true, "runs:read": true, "usage:read": true}

func (a *API) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	orgID, ok := a.resolveOrgManager(w, r, true)
	if !ok {
		return
	}
	var body struct {
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
	}
	if err := readJSON(r, &body); err != nil || body.Name == "" || len(body.Scopes) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	for _, s := range body.Scopes {
		if !validScopes[s] {
			writeError(w, http.StatusBadRequest, "invalid_scope")
			return
		}
	}
	scopesJSON, _ := json.Marshal(body.Scopes)
	raw := newRawKey()
	k := cp.APIKey{
		ID: newID(), OrgID: orgID, Name: body.Name,
		KeyHash: hashAPIKey(raw), ScopesJSON: string(scopesJSON),
	}
	if err := a.db.CreateAPIKey(r.Context(), k); err != nil {
		writeError(w, http.StatusInternalServerError, "key_create_failed")
		return
	}
	created, _, _ := a.db.GetAPIKeyByHash(r.Context(), k.KeyHash)
	// The plaintext key is returned ONCE here and never again.
	writeJSON(w, http.StatusCreated, struct {
		apiKeyDTO
		Key string `json:"key"`
	}{apiKeyDTO: toAPIKeyDTO(created), Key: raw})
}

func (a *API) handleRevokeKey(w http.ResponseWriter, r *http.Request) {
	// Resolve the key's org for the manager gate — cp has no GetAPIKey(id), so
	// read org_id directly (the loadDelivery raw-query precedent).
	id := r.PathValue("id")
	var orgID string
	err := a.db.QueryRowContext(r.Context(), a.db.Rebind(
		`SELECT org_id FROM api_key WHERE id = ?`), id).Scan(&orgID)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if !a.orgGateByID(w, r, orgID, true) {
		return
	}
	if err := a.db.RevokeAPIKey(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, "key_revoke_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
