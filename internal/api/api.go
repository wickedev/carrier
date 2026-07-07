// Package api is the browser-facing control-plane HTTP surface (/api/*),
// ported from the TS BFF (web/apps/bff/src). Plan 02's API surface rule:
// /v1/* = machine API (bearer token, internal/server, untouched), /api/* =
// browser API (signed-cookie auth, this package).
//
// Phase U2 scope: signed cookie sessions, GitHub OAuth, dev login, /api/me,
// and the reusable cookie-auth middleware — backed by the internal/cp store.
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

	"golang.org/x/sync/singleflight"

	"github.com/wickedev/carrier/internal/cp"
)

// nowFn supplies the canonical TEXT timestamp for inserts (cp.Now: UTC RFC
// 3339). A var so tests could pin time if ever needed.
var nowFn = cp.Now

// Config carries the auth configuration. Env names are kept identical to the
// BFF (web/apps/bff/src/config.ts:42-43,67-68): GITHUB_CLIENT_ID,
// GITHUB_CLIENT_SECRET, DEV_USER_EMAIL, DEV_USER_PASSWORD — plus the Go
// server's CARRIER_COOKIE_SECRET (plan 02 Phase U2).
type Config struct {
	// CookieSecret signs session cookies (HMAC-SHA256). When empty, New
	// generates a random one and logs a warning: dev convenience only —
	// sessions won't survive a restart without a fixed secret.
	CookieSecret string
	// SecureCookies forces the cookie Secure attribute on. Independent of
	// this, cookies are marked Secure per request whenever the transport is
	// https (direct TLS or X-Forwarded-Proto) — see (*API).secureCookie. The
	// BFF derived the equivalent from NODE_ENV==production (config.ts:52).
	SecureCookies bool

	GithubClientID     string
	GithubClientSecret string

	// DevUserEmail/DevUserPassword enable POST /api/auth/dev-login and boot
	// seeding. Dev login is disabled entirely when DevUserEmail is unset.
	DevUserEmail    string
	DevUserPassword string

	// ConfigSecretKey derives the AES-256-GCM key encrypting secret config
	// env values at rest (crypto.go). Env name kept from the BFF:
	// CONFIG_SECRET_KEY (config.ts:54-57), including its fixed dev default
	// when unset — production must override it.
	ConfigSecretKey string
	// PluginArtifactsRoot is the content-addressed plugin artifact store
	// directory (artifacts.go). Env name kept from the BFF:
	// PLUGIN_ARTIFACTS_ROOT (config.ts:58-61); main defaults it to
	// dataDir()/plugins per plan 02 U4.
	PluginArtifactsRoot string

	// Github overrides the OAuth provider (tests inject a stub). Nil → the
	// real GitHub endpoints via golang.org/x/oauth2.
	Github GithubProvider

	// GithubApp overrides the GitHub App provider (installations, repos,
	// clone tokens, PRs — tests inject a fake). Nil → the unconfigured
	// provider, which mirrors the BFF's missing-GITHUB_APP behavior (see
	// githubapp.go).
	GithubApp GithubApp
}

// devConfigSecretKey is the BFF's fixed dev-only fallback for
// CONFIG_SECRET_KEY (config.ts:54-57).
const devConfigSecretKey = "carrier-dev-config-secret-key!!32"

// ConfigFromEnv reads the auth configuration from the environment, keeping
// the BFF's env names for the GitHub app and dev user.
func ConfigFromEnv() Config {
	return Config{
		CookieSecret:        os.Getenv("CARRIER_COOKIE_SECRET"),
		SecureCookies:       os.Getenv("CARRIER_COOKIE_SECURE") == "true",
		GithubClientID:      os.Getenv("GITHUB_CLIENT_ID"),
		GithubClientSecret:  os.Getenv("GITHUB_CLIENT_SECRET"),
		DevUserEmail:        os.Getenv("DEV_USER_EMAIL"),
		DevUserPassword:     os.Getenv("DEV_USER_PASSWORD"),
		ConfigSecretKey:     os.Getenv("CONFIG_SECRET_KEY"),
		PluginArtifactsRoot: os.Getenv("PLUGIN_ARTIFACTS_ROOT"),
	}
}

// API is the browser-facing control-plane handler set.
type API struct {
	db        *cp.DB
	cfg       Config
	secret    []byte
	github    GithubProvider
	githubApp GithubApp

	// crypto encrypts secret config env values at rest (plan 02 Phase U4);
	// artifacts is the content-addressed plugin WASM store; usageIdx (optional,
	// SetUsageIndex) prices sessions at end time from the Store's metadata.
	crypto    *configCrypto
	artifacts *artifactStore
	usageIdx  UsageIndex

	// Runtime wiring (plan 02 Phase U3), set by AttachRuntime: the in-process
	// session runtime, the workspace manager, and the tenant string used for
	// every runtime call (see AttachRuntime for why it is main's "default").
	rt     Runtime
	ws     *cp.Workspace
	tenant string
	// resume coalesces concurrent resume-on-demand opens per session id —
	// the singleflight port of the BFF's ensuringCarrier map
	// (routes/projects.ts:92).
	resume singleflight.Group

	// Webhook ingress (plan 03 Phase 2): webhookQueue buffers persisted
	// delivery ids for the async worker (StartWebhookWorker); the handler
	// enqueues without blocking the request path. processDelivery is the
	// Phase 3 SEAM — defaulted to stubProcessDelivery here, overridable in
	// tests to count invocations. See webhooks.go.
	webhookQueue    chan string
	processDelivery func(ctx context.Context, id string)
}

// New builds the API from an open control-plane DB and configuration. When
// cfg.CookieSecret is empty a random secret is generated and a warning logged
// (sessions will not survive a restart).
func New(db *cp.DB, cfg Config) *API {
	secret := []byte(cfg.CookieSecret)
	if len(secret) == 0 {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			panic(fmt.Sprintf("api: cannot generate cookie secret: %v", err))
		}
		secret = []byte(hex.EncodeToString(buf))
		fmt.Fprintln(os.Stderr, "carrier: CARRIER_COOKIE_SECRET not set; generated a random cookie secret — sessions will NOT survive a restart")
	}
	gh := cfg.Github
	if gh == nil {
		gh = NewGithubOAuth(cfg.GithubClientID, cfg.GithubClientSecret)
	}
	app := cfg.GithubApp
	if app == nil {
		// No live App implementation is ported yet; the unconfigured provider
		// reproduces the BFF's missing-GITHUB_APP behavior (githubapp.go).
		app = unconfiguredGithubApp{}
	}
	configSecret := cfg.ConfigSecretKey
	if configSecret == "" {
		// The BFF's dev default (config.ts:54-57): boots without env, but
		// production must set CONFIG_SECRET_KEY.
		configSecret = devConfigSecretKey
		fmt.Fprintln(os.Stderr, "carrier: CONFIG_SECRET_KEY not set; using the fixed dev default — set it for production deployments")
	}
	a := &API{
		db: db, cfg: cfg, secret: secret, github: gh, githubApp: app,
		crypto:       newConfigCrypto(configSecret),
		artifacts:    &artifactStore{root: cfg.PluginArtifactsRoot},
		webhookQueue: make(chan string, 1024),
	}
	// Wire the webhook delivery seam to the Phase 3 router (routeDelivery in
	// automations.go): verified delivery → source scope → automation match →
	// dedup → headless run. Tests override the field to observe enqueues.
	a.processDelivery = a.routeDelivery
	return a
}

// Handler returns the /api/* mux. Routes mirror the BFF's auth surface
// (web/apps/bff/src/auth/index.ts) with the dev-login variation from plan 02
// Phase U2 (dev-login replaces the BFF's public register/login pair), plus
// the U3 control-plane routes ported from routes/orgs.ts, routes/projects.ts,
// and routes/sessions.ts. Everything below /api except the auth endpoints is
// cookie-gated by RequireAuth.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/auth/github", a.handleGithubStart)
	mux.HandleFunc("GET /api/auth/github/callback", a.handleGithubCallback)
	mux.HandleFunc("POST /api/auth/dev-login", a.handleDevLogin)
	mux.HandleFunc("POST /api/auth/logout", a.handleLogout)

	authed := func(pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, a.RequireAuth(h))
	}
	authed("GET /api/me", a.handleMe)

	// Orgs (routes/orgs.ts), incl. member management (U6a).
	authed("GET /api/orgs", a.handleListOrgs)
	authed("GET /api/orgs/{org}", a.handleGetOrg)
	authed("GET /api/orgs/{org}/members", a.handleOrgMembers)
	authed("POST /api/orgs/{org}/members", a.handleAddMember)
	authed("DELETE /api/orgs/{org}/members/{accountId}", a.handleRemoveMember)

	// GitHub App installations, scoped to the caller's org (routes/github.ts;
	// U6a — empty until a live App provider is configured, see githubapp.go).
	authed("GET /api/github/orgs/{org}/installations", a.handleOrgInstallations)

	// Projects (routes/projects.ts), incl. archive + repo bind/unbind (U6a).
	authed("GET /api/orgs/{org}/projects", a.handleListProjects)
	authed("POST /api/orgs/{org}/projects", a.handleCreateProject)
	authed("GET /api/projects/{id}", a.handleGetProject)
	authed("POST /api/projects/{id}/archive", a.handleArchiveProject)
	authed("POST /api/projects/{id}/bind", a.handleBindRepo)
	authed("DELETE /api/projects/{id}/bind", a.handleUnbindRepo)

	// Sessions (routes/projects.ts sessions + routes/sessions.ts, unified
	// onto the in-process runtime) and runs (plan 02 U3 step 4). U6a adds
	// detail, model-params, the working-copy read routes, interrupt, the HITL
	// resolution routes, and promote.
	authed("GET /api/projects/{id}/sessions", a.handleListSessions)
	authed("POST /api/projects/{id}/sessions", a.handleCreateSession)
	authed("GET /api/sessions/{id}", a.handleGetSession)
	authed("GET /api/sessions/{id}/model-params", a.handleSessionModelParams)
	authed("GET /api/sessions/{id}/tree", a.handleSessionTree)
	authed("GET /api/sessions/{id}/file", a.handleSessionFile)
	authed("GET /api/sessions/{id}/diff", a.handleSessionDiff)
	authed("POST /api/sessions/{id}/input", a.handleSessionInput)
	authed("POST /api/sessions/{id}/interrupt", a.handleSessionInterrupt)
	authed("POST /api/sessions/{id}/approvals/{reqId}", a.handleSessionApproval)
	authed("POST /api/sessions/{id}/questions/{reqId}", a.handleSessionQuestion)
	authed("POST /api/sessions/{id}/promote", a.handleSessionPromote)
	authed("GET /api/sessions/{id}/events", a.handleSessionEvents)
	authed("GET /api/projects/{id}/runs", a.handleListRuns)
	authed("GET /api/runs/{id}", a.handleGetRun)

	// Marketplace registry (routes/marketplace.ts) + the publisher registry
	// (plan 02 U4 — the BFF seeded publishers directly, no HTTP surface).
	authed("GET /api/marketplace/publishers", a.handleListPublishers)
	authed("POST /api/marketplace/publishers", a.handleCreatePublisher)
	authed("GET /api/marketplace/plugins", a.handleMarketplaceSearch)
	authed("POST /api/marketplace/plugins", a.handleMarketplacePublish)
	authed("GET /api/marketplace/plugins/{name}/versions", a.handleMarketplaceVersions)
	authed("GET /api/marketplace/plugins/{name}/{version}", a.handleMarketplaceVersion)

	// Plugin installs at both scopes (routes/plugin-install.ts).
	for _, sc := range []struct{ base, scope, param string }{
		{"/api/orgs/{org}", "org", "org"},
		{"/api/projects/{id}", "project", "id"},
	} {
		authed("GET "+sc.base+"/plugins", a.handleListInstalls(sc.scope, sc.param))
		authed("POST "+sc.base+"/plugins", a.handleInstallPlugin(sc.scope, sc.param))
		authed("PATCH "+sc.base+"/plugins/{installId}", a.handlePatchInstall(sc.scope, sc.param))
		authed("DELETE "+sc.base+"/plugins/{installId}", a.handleUninstallPlugin(sc.scope, sc.param))
	}

	// Config CRUD + model params at both scopes (routes/config.ts).
	a.registerConfigRoutes(authed, "/api/orgs/{org}", "org", "org")
	a.registerConfigRoutes(authed, "/api/projects/{id}", "project", "id")

	// Project permission rules (projects.ts:400-455) — ported in U4 because
	// config assembly attaches them to every session.
	authed("GET /api/projects/{id}/permissions", a.handleListPermissions)
	authed("POST /api/projects/{id}/permissions", a.handleCreatePermission)
	authed("DELETE /api/projects/{id}/permissions/{ruleId}", a.handleDeletePermission)

	// Usage rollups (orgs.ts:42-59, projects.ts:388-398, sessions.ts:274-279 —
	// persisted here, plan 02 U4 step 3).
	authed("GET /api/orgs/{org}/usage", a.handleOrgUsage)
	authed("GET /api/projects/{id}/usage", a.handleProjectUsage)
	authed("GET /api/sessions/{id}/usage", a.handleSessionUsage)

	// Trigger-layer admin surface (plan 03 Phase 4): automations, webhook
	// sources, deliveries log, dry-run, and api keys. Same cookie-auth +
	// manager-gate style as config.go (see admin.go).
	a.registerAdminRoutes(authed)
	return mux
}

// ── small HTTP helpers (same style as internal/server/server.go:743-751;
//    copied rather than imported because they are unexported there) ─────────

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// readJSON decodes a request body into v; any error means "invalid_body".
func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		return errors.New("invalid_body")
	}
	return nil
}

// newID returns a random UUIDv4 string. The BFF used node:crypto randomUUID
// for every TEXT primary key (auth/index.ts:234,244,302,312); this is the
// crypto/rand equivalent, avoiding a new dependency.
func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("api: cannot generate id: %v", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
