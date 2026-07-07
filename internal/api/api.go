// Package api is the browser-facing control-plane HTTP surface (/api/*),
// ported from the TS BFF (web/apps/bff/src). Plan 02's API surface rule:
// /v1/* = machine API (bearer token, internal/server, untouched), /api/* =
// browser API (signed-cookie auth, this package).
//
// Phase U2 scope: signed cookie sessions, GitHub OAuth, dev login, /api/me,
// and the reusable cookie-auth middleware — backed by the internal/cp store.
package api

import (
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

	// Github overrides the OAuth provider (tests inject a stub). Nil → the
	// real GitHub endpoints via golang.org/x/oauth2.
	Github GithubProvider
}

// ConfigFromEnv reads the auth configuration from the environment, keeping
// the BFF's env names for the GitHub app and dev user.
func ConfigFromEnv() Config {
	return Config{
		CookieSecret:       os.Getenv("CARRIER_COOKIE_SECRET"),
		SecureCookies:      os.Getenv("CARRIER_COOKIE_SECURE") == "true",
		GithubClientID:     os.Getenv("GITHUB_CLIENT_ID"),
		GithubClientSecret: os.Getenv("GITHUB_CLIENT_SECRET"),
		DevUserEmail:       os.Getenv("DEV_USER_EMAIL"),
		DevUserPassword:    os.Getenv("DEV_USER_PASSWORD"),
	}
}

// API is the browser-facing control-plane handler set.
type API struct {
	db     *cp.DB
	cfg    Config
	secret []byte
	github GithubProvider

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
	return &API{db: db, cfg: cfg, secret: secret, github: gh}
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

	// Orgs (routes/orgs.ts; member management/usage/settings are U4).
	authed("GET /api/orgs", a.handleListOrgs)
	authed("GET /api/orgs/{org}", a.handleGetOrg)
	authed("GET /api/orgs/{org}/members", a.handleOrgMembers)

	// Projects (routes/projects.ts; archive/bind/permissions are U4+).
	authed("GET /api/orgs/{org}/projects", a.handleListProjects)
	authed("POST /api/orgs/{org}/projects", a.handleCreateProject)
	authed("GET /api/projects/{id}", a.handleGetProject)

	// Sessions (routes/projects.ts sessions + routes/sessions.ts, unified
	// onto the in-process runtime) and runs (plan 02 U3 step 4).
	authed("GET /api/projects/{id}/sessions", a.handleListSessions)
	authed("POST /api/projects/{id}/sessions", a.handleCreateSession)
	authed("POST /api/sessions/{id}/input", a.handleSessionInput)
	authed("GET /api/sessions/{id}/events", a.handleSessionEvents)
	authed("GET /api/projects/{id}/runs", a.handleListRuns)
	authed("GET /api/runs/{id}", a.handleGetRun)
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
