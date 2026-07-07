package api

// Auth routes + middleware + provisioning, ported from the BFF
// (web/apps/bff/src/auth/index.ts). Differences from the BFF surface, per
// plan 02 Phase U2: the public register/login pair is replaced by a single
// dev-login endpoint gated on DEV_USER_EMAIL; everything else (OAuth state
// CSRF, first-login provisioning, /me shape, 401 semantics) is kept.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Account is a row of the account table (internal/cp/schema.go).
type Account struct {
	ID           string  `json:"id"`
	GithubUserID *string `json:"-"`
	Login        string  `json:"login"`
	Name         *string `json:"name"`
	AvatarURL    string  `json:"avatarUrl"`
	Email        *string `json:"-"`
	PasswordHash *string `json:"-"`
}

// Org is one org an account belongs to, in the /api/me shape the BFF's
// listOrgsForAccount produced (auth/index.ts:171-193).
type Org struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // "personal" | "org"
	Slug string `json:"slug"`
	Name string `json:"name"`
	Role string `json:"role"` // "owner" | "member" (default "member")
}

type ctxKey int

const accountKey ctxKey = 0

// AccountFrom returns the authenticated account placed on the context by
// RequireAuth, or nil outside an authenticated request.
func AccountFrom(ctx context.Context) *Account {
	acct, _ := ctx.Value(accountKey).(*Account)
	return acct
}

// RequireAuth is the cookie-auth middleware: verify the signed session
// cookie, load the account, 401 otherwise. Exported so later phases (U3/U4)
// wrap their /api routes with it. Semantics per BFF requireAuth
// (auth/index.ts:129-147): a valid cookie whose account row has vanished also
// clears the cookie and 401s.
func (a *API) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accountID, ok := a.readSessionAccount(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthenticated")
			return
		}
		acct, err := a.accountByID(accountID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "account lookup failed")
			return
		}
		if acct == nil {
			a.clearSessionCookie(w, r)
			writeError(w, http.StatusUnauthorized, "unauthenticated")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), accountKey, acct)))
	})
}

// ── handlers ────────────────────────────────────────────────────────────────

// handleGithubStart begins OAuth: set a state cookie and redirect to GitHub
// (auth/index.ts:31-42).
func (a *API) handleGithubStart(w http.ResponseWriter, r *http.Request) {
	state := newID() // BFF used randomUUID (auth/index.ts:33)
	a.setStateCookie(w, r, state)
	http.Redirect(w, r, a.github.AuthorizeURL(state), http.StatusFound)
}

// handleGithubCallback verifies state, exchanges the code, provisions the
// account (+ personal org on first login), and sets the session cookie
// (auth/index.ts:45-62).
func (a *API) handleGithubCallback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	expected := ""
	if c, err := r.Cookie(oauthStateCookie); err == nil {
		expected = c.Value
	}
	a.clearStateCookie(w, r)

	if code == "" || state == "" || expected == "" || state != expected {
		writeError(w, http.StatusForbidden, "invalid_state")
		return
	}

	user, orgs, err := a.github.ExchangeCode(r.Context(), code)
	if err != nil {
		writeError(w, http.StatusBadGateway, "github exchange failed")
		return
	}
	accountID, err := a.provisionGithubAccount(user, orgs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "provision failed")
		return
	}
	a.setSessionCookie(w, r, accountID)

	// BFF: redirect query param, default "/" (auth/index.ts:60-61). Hardened
	// here to local paths only so the callback cannot be an open redirect.
	redirect := r.URL.Query().Get("redirect")
	if !strings.HasPrefix(redirect, "/") || strings.HasPrefix(redirect, "//") {
		redirect = "/"
	}
	http.Redirect(w, r, redirect, http.StatusFound)
}

// handleDevLogin is email/password login, enabled only when DEV_USER_EMAIL is
// set (plan 02 Phase U2). Lookup semantics are the BFF's /login
// (auth/index.ts:98-118): resolve THE password account for the email —
// matching the partial unique index account(email) WHERE password_hash IS NOT
// NULL — and return the same 401 whether the account is missing or the
// password is wrong.
func (a *API) handleDevLogin(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DevUserEmail == "" {
		writeError(w, http.StatusNotFound, "dev login disabled")
		return
	}
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := readJSON(r, &body); err != nil || body.Email == "" || body.Password == "" {
		writeError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	email := strings.ToLower(body.Email)

	var id string
	var hash sql.NullString
	err := a.db.QueryRow(
		a.db.Rebind(`SELECT id, password_hash FROM account WHERE email = ? AND password_hash IS NOT NULL LIMIT 1`),
		email,
	).Scan(&id, &hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "account lookup failed")
		return
	}
	if err != nil || !VerifyPassword(body.Password, hash.String) {
		writeError(w, http.StatusUnauthorized, "invalid_credentials")
		return
	}
	a.setSessionCookie(w, r, id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleLogout clears the session cookie (auth/index.ts:120-123).
func (a *API) handleLogout(w http.ResponseWriter, r *http.Request) {
	a.clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleMe returns the account + its orgs/memberships, in the BFF's Me shape
// (auth/index.ts:152-165).
func (a *API) handleMe(w http.ResponseWriter, r *http.Request) {
	acct := AccountFrom(r.Context())
	orgs, err := a.listOrgsForAccount(acct.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "org lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account": acct,
		"orgs":    orgs,
	})
}

// ── store helpers ───────────────────────────────────────────────────────────

func (a *API) accountByID(id string) (*Account, error) {
	var acct Account
	err := a.db.QueryRow(
		a.db.Rebind(`SELECT id, github_user_id, login, name, avatar_url, email, password_hash FROM account WHERE id = ? LIMIT 1`),
		id,
	).Scan(&acct.ID, &acct.GithubUserID, &acct.Login, &acct.Name, &acct.AvatarURL, &acct.Email, &acct.PasswordHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &acct, nil
}

// listOrgsForAccount joins membership → org (auth/index.ts:171-193). Kind is
// normalized to "personal"/"org" and a missing role defaults to "member",
// exactly as the BFF mapped rows.
func (a *API) listOrgsForAccount(accountID string) ([]Org, error) {
	rows, err := a.db.Query(
		a.db.Rebind(`SELECT o.id, o.kind, o.slug, o.name, m.role FROM membership m JOIN org o ON o.id = m.org_id WHERE m.account_id = ?`),
		accountID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orgs := []Org{}
	for rows.Next() {
		var o Org
		var role sql.NullString
		if err := rows.Scan(&o.ID, &o.Kind, &o.Slug, &o.Name, &role); err != nil {
			return nil, err
		}
		if o.Kind != "personal" {
			o.Kind = "org"
		}
		o.Role = "member"
		if role.Valid && role.String != "" {
			o.Role = role.String
		}
		orgs = append(orgs, o)
	}
	return orgs, rows.Err()
}

// gravatarURL is a deterministic identicon URL for an email
// (auth/index.ts:205-208: sha256 of the trimmed lowercased email).
func gravatarURL(email string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(strings.ToLower(email))))
	return fmt.Sprintf("https://www.gravatar.com/avatar/%x?d=identicon", sum)
}

// slugBase is the shared slug normalization (auth/index.ts:212-214,
// projects.ts:460-465): lowercase, non-alphanumeric runs → "-", trimmed. It
// can return "" — callers apply their own fallback ("user" for account
// logins, "project" for project slugs).
func slugBase(base string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(base) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			dash = false
		default:
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// slugify mirrors the BFF's login normalization (auth/index.ts:212-214):
// slugBase with the "user" fallback.
func slugify(base string) string {
	if s := slugBase(base); s != "" {
		return s
	}
	return "user"
}

// uniqueSlug finds a free org slug derived from base, appending -2, -3, … on
// collision (auth/index.ts:211-225).
func (a *API) uniqueSlug(base string) (string, error) {
	root := slugify(base)
	slug := root
	for n := 2; ; n++ {
		var id string
		err := a.db.QueryRow(a.db.Rebind(`SELECT id FROM org WHERE slug = ? LIMIT 1`), slug).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return slug, nil
		}
		if err != nil {
			return "", err
		}
		slug = fmt.Sprintf("%s-%d", root, n)
	}
}

// provisionLocalAccount creates an email/password account + its personal org
// + owner membership (auth/index.ts:228-259; same row shape as the harness's
// seedAccount, test/harness.ts:353-377). Timestamps use cp.Now() via nowFn.
func (a *API) provisionLocalAccount(email, password, name string) (string, error) {
	email = strings.ToLower(email)
	local, _, _ := strings.Cut(email, "@")
	login, err := a.uniqueSlug(local)
	if err != nil {
		return "", err
	}
	hash, err := HashPassword(password)
	if err != nil {
		return "", err
	}
	accountID := newID()
	displayName := name
	if displayName == "" {
		displayName = login
	}
	var namePtr *string
	if name != "" {
		namePtr = &name
	}
	now := nowFn()
	if _, err := a.db.Exec(
		a.db.Rebind(`INSERT INTO account (id, github_user_id, login, name, avatar_url, email, password_hash, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`),
		accountID, nil, login, namePtr, gravatarURL(email), email, hash, now,
	); err != nil {
		return "", err
	}
	personalID := newID()
	if _, err := a.db.Exec(
		a.db.Rebind(`INSERT INTO org (id, kind, github_org_id, slug, name, owner_account_id, created_at) VALUES (?, 'personal', ?, ?, ?, ?, ?)`),
		personalID, nil, login, displayName, accountID, now,
	); err != nil {
		return "", err
	}
	if _, err := a.db.Exec(
		a.db.Rebind(`INSERT INTO membership (account_id, org_id, role) VALUES (?, ?, 'owner')`),
		accountID, personalID,
	); err != nil {
		return "", err
	}
	return accountID, nil
}

// provisionGithubAccount upserts the GitHub account, creates the personal org
// + owner membership on first login, and reconciles GitHub org memberships
// (member role), porting auth/index.ts:278-361.
func (a *API) provisionGithubAccount(user GithubUser, orgs []GithubOrgRef) (string, error) {
	now := nowFn()
	var accountID string
	err := a.db.QueryRow(
		a.db.Rebind(`SELECT id FROM account WHERE github_user_id = ? LIMIT 1`),
		user.GithubUserID,
	).Scan(&accountID)
	switch {
	case err == nil:
		// Returning login: refresh the profile fields (auth/index.ts:292-300).
		if _, err := a.db.Exec(
			a.db.Rebind(`UPDATE account SET login = ?, name = ?, avatar_url = ?, email = ? WHERE id = ?`),
			user.Login, user.Name, user.AvatarURL, user.Email, accountID,
		); err != nil {
			return "", err
		}
	case errors.Is(err, sql.ErrNoRows):
		// First login: account + personal org (slug = GitHub login) + owner
		// membership (auth/index.ts:301-326).
		accountID = newID()
		if _, err := a.db.Exec(
			a.db.Rebind(`INSERT INTO account (id, github_user_id, login, name, avatar_url, email, password_hash, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`),
			accountID, user.GithubUserID, user.Login, user.Name, user.AvatarURL, user.Email, nil, now,
		); err != nil {
			return "", err
		}
		orgName := user.Login
		if user.Name != nil && *user.Name != "" {
			orgName = *user.Name
		}
		personalID := newID()
		if _, err := a.db.Exec(
			a.db.Rebind(`INSERT INTO org (id, kind, github_org_id, slug, name, owner_account_id, created_at) VALUES (?, 'personal', ?, ?, ?, ?, ?)`),
			personalID, nil, user.Login, orgName, accountID, now,
		); err != nil {
			return "", err
		}
		if _, err := a.db.Exec(
			a.db.Rebind(`INSERT INTO membership (account_id, org_id, role) VALUES (?, ?, 'owner')`),
			accountID, personalID,
		); err != nil {
			return "", err
		}
	default:
		return "", err
	}

	// Reconcile GitHub org memberships: upsert org rows by github_org_id and
	// add a member-role membership when absent (auth/index.ts:328-358).
	for _, o := range orgs {
		var orgID string
		err := a.db.QueryRow(
			a.db.Rebind(`SELECT id FROM org WHERE github_org_id = ? LIMIT 1`),
			o.GithubOrgID,
		).Scan(&orgID)
		if errors.Is(err, sql.ErrNoRows) {
			orgID = newID()
			if _, err := a.db.Exec(
				a.db.Rebind(`INSERT INTO org (id, kind, github_org_id, slug, name, owner_account_id, created_at) VALUES (?, 'org', ?, ?, ?, ?, ?)`),
				orgID, o.GithubOrgID, o.Login, o.Name, accountID, now,
			); err != nil {
				return "", err
			}
		} else if err != nil {
			return "", err
		}
		var one int
		err = a.db.QueryRow(
			a.db.Rebind(`SELECT 1 FROM membership WHERE account_id = ? AND org_id = ? LIMIT 1`),
			accountID, orgID,
		).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := a.db.Exec(
				a.db.Rebind(`INSERT INTO membership (account_id, org_id, role) VALUES (?, ?, 'member')`),
				accountID, orgID,
			); err != nil {
				return "", err
			}
		} else if err != nil {
			return "", err
		}
	}
	return accountID, nil
}

// SeedDevUser upserts the dev account on boot when DEV_USER_EMAIL and
// DEV_USER_PASSWORD are both set. Idempotent per the BFF's seedDevUser
// (auth/index.ts:263-276): the existence check uses the partial-unique-index
// contract (email match restricted to password accounts), so a GitHub account
// sharing the email never blocks seeding.
func (a *API) SeedDevUser() error {
	if a.cfg.DevUserEmail == "" || a.cfg.DevUserPassword == "" {
		return nil
	}
	email := strings.ToLower(a.cfg.DevUserEmail)
	var id string
	err := a.db.QueryRow(
		a.db.Rebind(`SELECT id FROM account WHERE email = ? AND password_hash IS NOT NULL LIMIT 1`),
		email,
	).Scan(&id)
	if err == nil {
		return nil // already seeded
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = a.provisionLocalAccount(email, a.cfg.DevUserPassword, "Dev User")
	return err
}
