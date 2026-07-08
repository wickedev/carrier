package api

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/wickedev/carrier/internal/cp"
	"github.com/wickedev/carrier/internal/cptest"
)

// newTestAPI opens a fresh, isolated Postgres cp DB (a uniquely-named database
// on the shared test container), builds the API, seeds the dev user, and serves
// the handler over httptest.
func newTestAPI(t *testing.T, cfg Config) (*API, *httptest.Server) {
	t.Helper()
	db, err := cp.Open(cptest.FreshDB(t))
	if err != nil {
		t.Fatalf("cp.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if cfg.CookieSecret == "" {
		cfg.CookieSecret = "test-cookie-secret-at-least-32-chars!!"
	}
	a := New(db, cfg)
	if err := a.SeedDevUser(); err != nil {
		t.Fatalf("SeedDevUser: %v", err)
	}
	ts := httptest.NewServer(a.Handler())
	t.Cleanup(ts.Close)
	return a, ts
}

func devConfig() Config {
	return Config{DevUserEmail: "dev@example.com", DevUserPassword: "pw"}
}

// noRedirect is a client that surfaces 3xx responses instead of following them.
func noRedirect() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func cookieNamed(t *testing.T, resp *http.Response, name string) *http.Cookie {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func devLogin(t *testing.T, ts *httptest.Server, email, password string) *http.Response {
	t.Helper()
	body := fmt.Sprintf(`{"email":%q,"password":%q}`, email, password)
	resp, err := http.Post(ts.URL+"/api/auth/dev-login", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("dev-login: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

type meResponse struct {
	Account struct {
		ID        string  `json:"id"`
		Login     string  `json:"login"`
		Name      *string `json:"name"`
		AvatarURL string  `json:"avatarUrl"`
	} `json:"account"`
	Orgs []Org `json:"orgs"`
}

func getMe(t *testing.T, ts *httptest.Server, cookie *http.Cookie) (*http.Response, meResponse) {
	t.Helper()
	req, _ := http.NewRequest("GET", ts.URL+"/api/me", nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/me: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	var me meResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&me); err != nil {
			t.Fatalf("decode /api/me: %v", err)
		}
	}
	return resp, me
}

// ── dev login + /api/me ─────────────────────────────────────────────────────

func TestDevLoginMeRoundtrip(t *testing.T) {
	_, ts := newTestAPI(t, devConfig())

	resp := devLogin(t, ts, "dev@example.com", "pw")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dev-login status = %d, want 200", resp.StatusCode)
	}
	sess := cookieNamed(t, resp, SessionCookie)
	if sess == nil || sess.Value == "" {
		t.Fatal("dev-login did not set a session cookie")
	}
	if !sess.HttpOnly || sess.Path != "/" || sess.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie attributes = HttpOnly:%v Path:%q SameSite:%v, want HttpOnly / Path=/ / Lax",
			sess.HttpOnly, sess.Path, sess.SameSite)
	}

	meResp, me := getMe(t, ts, sess)
	if meResp.StatusCode != http.StatusOK {
		t.Fatalf("/api/me status = %d, want 200", meResp.StatusCode)
	}
	if me.Account.Login != "dev" {
		t.Errorf("account.login = %q, want %q", me.Account.Login, "dev")
	}
	if me.Account.Name == nil || *me.Account.Name != "Dev User" {
		t.Errorf("account.name = %v, want Dev User", me.Account.Name)
	}
	if !strings.Contains(me.Account.AvatarURL, "gravatar.com/avatar/") {
		t.Errorf("account.avatarUrl = %q, want a gravatar URL", me.Account.AvatarURL)
	}
	// The seeded dev account must carry its personal org with owner role.
	if len(me.Orgs) != 1 {
		t.Fatalf("orgs = %+v, want exactly the personal org", me.Orgs)
	}
	org := me.Orgs[0]
	if org.Kind != "personal" || org.Slug != "dev" || org.Role != "owner" {
		t.Errorf("personal org = %+v, want kind=personal slug=dev role=owner", org)
	}
}

func TestDevLoginWrongPassword(t *testing.T) {
	_, ts := newTestAPI(t, devConfig())
	resp := devLogin(t, ts, "dev@example.com", "nope")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if cookieNamed(t, resp, SessionCookie) != nil {
		t.Error("failed login must not set a session cookie")
	}
}

func TestDevLoginUnknownEmail(t *testing.T) {
	_, ts := newTestAPI(t, devConfig())
	resp := devLogin(t, ts, "nobody@example.com", "pw")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (same as wrong password)", resp.StatusCode)
	}
}

func TestDevLoginDisabledWithoutDevUserEmail(t *testing.T) {
	_, ts := newTestAPI(t, Config{})
	resp := devLogin(t, ts, "dev@example.com", "pw")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 when DEV_USER_EMAIL is unset", resp.StatusCode)
	}
}

func TestSeedDevUserIdempotent(t *testing.T) {
	a, ts := newTestAPI(t, devConfig())
	if err := a.SeedDevUser(); err != nil { // second seed
		t.Fatalf("second SeedDevUser: %v", err)
	}
	var n int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM account`).Scan(&n); err != nil {
		t.Fatalf("count accounts: %v", err)
	}
	if n != 1 {
		t.Fatalf("accounts = %d, want 1 (seed must be idempotent)", n)
	}
	if resp := devLogin(t, ts, "dev@example.com", "pw"); resp.StatusCode != http.StatusOK {
		t.Fatalf("login after reseed = %d, want 200", resp.StatusCode)
	}
}

// ── cookie integrity ────────────────────────────────────────────────────────

func TestTamperedCookieRejected(t *testing.T) {
	_, ts := newTestAPI(t, devConfig())
	sess := cookieNamed(t, devLogin(t, ts, "dev@example.com", "pw"), SessionCookie)
	if sess == nil {
		t.Fatal("no session cookie")
	}
	// Flip a character in the payload half; the HMAC must catch it.
	v := []byte(sess.Value)
	if v[0] == 'A' {
		v[0] = 'B'
	} else {
		v[0] = 'A'
	}
	resp, _ := getMe(t, ts, &http.Cookie{Name: SessionCookie, Value: string(v)})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered cookie status = %d, want 401", resp.StatusCode)
	}
}

func TestForgedCookieWrongSecretRejected(t *testing.T) {
	_, ts := newTestAPI(t, devConfig())
	// Seal a value under a DIFFERENT secret (an attacker who knows the format
	// but not the secret).
	db2, err := cp.Open(cptest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	other := New(db2, Config{CookieSecret: "some-other-secret-entirely!!!!!!!!"})
	forged := other.sealSession("some-account-id", time.Now().Add(time.Hour))
	resp, _ := getMe(t, ts, &http.Cookie{Name: SessionCookie, Value: forged})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged cookie status = %d, want 401", resp.StatusCode)
	}
}

func TestMissingCookieRejected(t *testing.T) {
	_, ts := newTestAPI(t, devConfig())
	resp, _ := getMe(t, ts, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no cookie status = %d, want 401", resp.StatusCode)
	}
}

func TestLogoutClearsCookie(t *testing.T) {
	_, ts := newTestAPI(t, devConfig())
	resp, err := http.Post(ts.URL+"/api/auth/logout", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logout status = %d, want 200", resp.StatusCode)
	}
	c := cookieNamed(t, resp, SessionCookie)
	if c == nil {
		t.Fatal("logout did not set a clearing cookie")
	}
	if c.Value != "" || c.MaxAge >= 0 {
		t.Errorf("clearing cookie = value:%q maxAge:%d, want empty value and MaxAge<0", c.Value, c.MaxAge)
	}
}

// ── GitHub OAuth ────────────────────────────────────────────────────────────

// newGithubStub serves the three endpoints the login flow needs: the token
// exchange plus /user and /user/orgs.
func newGithubStub(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"stub-token","token_type":"bearer"}`)
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); !strings.Contains(got, "stub-token") {
			t.Errorf("GET /user Authorization = %q, want the exchanged token", got)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":583231,"login":"octocat","name":"The Octocat","avatar_url":"https://avatars.githubusercontent.com/u/583231","email":"octocat@github.com"}`)
	})
	mux.HandleFunc("GET /user/orgs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":9919,"login":"github"}]`)
	})
	stub := httptest.NewServer(mux)
	t.Cleanup(stub.Close)
	return stub
}

func stubProvider(stub *httptest.Server) *GithubOAuth {
	return &GithubOAuth{
		OAuth: oauth2.Config{
			ClientID:     "test-client-id",
			ClientSecret: "test-client-secret",
			Endpoint: oauth2.Endpoint{
				AuthURL:  stub.URL + "/authorize",
				TokenURL: stub.URL + "/token",
			},
			Scopes: []string{"read:user", "read:org", "user:email"},
		},
		APIBase: stub.URL,
	}
}

func TestOAuthStartRedirectsWithStateCookie(t *testing.T) {
	stub := newGithubStub(t)
	_, ts := newTestAPI(t, Config{Github: stubProvider(stub)})

	resp, err := noRedirect().Get(ts.URL + "/api/auth/github")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || !strings.HasPrefix(loc.String(), stub.URL+"/authorize") {
		t.Fatalf("Location = %q, want the authorize endpoint", resp.Header.Get("Location"))
	}
	state := loc.Query().Get("state")
	if state == "" {
		t.Fatal("authorize URL carries no state")
	}
	sc := cookieNamed(t, resp, oauthStateCookie)
	if sc == nil || sc.Value != state {
		t.Fatalf("state cookie = %v, want value %q matching the URL", sc, state)
	}
	if !sc.HttpOnly || sc.MaxAge != 600 {
		t.Errorf("state cookie HttpOnly:%v MaxAge:%d, want HttpOnly and 600s", sc.HttpOnly, sc.MaxAge)
	}
	if got := loc.Query().Get("client_id"); got != "test-client-id" {
		t.Errorf("client_id = %q", got)
	}
}

// oauthCallback drives GET /api/auth/github/callback with a fresh state.
func oauthCallback(t *testing.T, ts *httptest.Server) *http.Response {
	t.Helper()
	start, err := noRedirect().Get(ts.URL + "/api/auth/github")
	if err != nil {
		t.Fatal(err)
	}
	start.Body.Close()
	sc := cookieNamed(t, start, oauthStateCookie)
	loc, _ := url.Parse(start.Header.Get("Location"))
	state := loc.Query().Get("state")

	req, _ := http.NewRequest("GET", ts.URL+"/api/auth/github/callback?code=stub-code&state="+url.QueryEscape(state), nil)
	req.AddCookie(sc)
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestOAuthCallbackProvisionsAccountAndOrgs(t *testing.T) {
	stub := newGithubStub(t)
	a, ts := newTestAPI(t, Config{Github: stubProvider(stub)})

	resp := oauthCallback(t, ts)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("callback status = %d, want 302", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Errorf("redirect = %q, want /", loc)
	}
	sess := cookieNamed(t, resp, SessionCookie)
	if sess == nil || sess.Value == "" {
		t.Fatal("callback did not set a session cookie")
	}

	meResp, me := getMe(t, ts, sess)
	if meResp.StatusCode != http.StatusOK {
		t.Fatalf("/api/me = %d, want 200", meResp.StatusCode)
	}
	if me.Account.Login != "octocat" {
		t.Errorf("login = %q, want octocat", me.Account.Login)
	}
	// First login: personal org (owner) + the GitHub org (member).
	if len(me.Orgs) != 2 {
		t.Fatalf("orgs = %+v, want personal + github org", me.Orgs)
	}
	byKind := map[string]Org{}
	for _, o := range me.Orgs {
		byKind[o.Kind] = o
	}
	if p := byKind["personal"]; p.Slug != "octocat" || p.Role != "owner" || p.Name != "The Octocat" {
		t.Errorf("personal org = %+v, want slug=octocat role=owner name=The Octocat", p)
	}
	if g := byKind["org"]; g.Slug != "github" || g.Role != "member" {
		t.Errorf("github org = %+v, want slug=github role=member", g)
	}

	// Second login must reuse the account and not duplicate orgs/memberships.
	resp2 := oauthCallback(t, ts)
	sess2 := cookieNamed(t, resp2, SessionCookie)
	_, me2 := getMe(t, ts, sess2)
	if me2.Account.ID != me.Account.ID {
		t.Errorf("second login account id = %q, want %q (upsert, not insert)", me2.Account.ID, me.Account.ID)
	}
	if len(me2.Orgs) != 2 {
		t.Errorf("orgs after second login = %+v, want still 2", me2.Orgs)
	}
	var accounts, orgRows, memberships int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM account`).Scan(&accounts)
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM org`).Scan(&orgRows)
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM membership`).Scan(&memberships)
	if accounts != 1 || orgRows != 2 || memberships != 2 {
		t.Errorf("rows = account:%d org:%d membership:%d, want 1/2/2", accounts, orgRows, memberships)
	}
}

func TestOAuthCallbackRejectsBadState(t *testing.T) {
	stub := newGithubStub(t)
	_, ts := newTestAPI(t, Config{Github: stubProvider(stub)})

	// State cookie present but the query state differs.
	req, _ := http.NewRequest("GET", ts.URL+"/api/auth/github/callback?code=x&state=evil", nil)
	req.AddCookie(&http.Cookie{Name: oauthStateCookie, Value: "expected"})
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("mismatched state = %d, want 403", resp.StatusCode)
	}

	// No state cookie at all.
	resp2, err := noRedirect().Get(ts.URL + "/api/auth/github/callback?code=x&state=s")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("missing state cookie = %d, want 403", resp2.StatusCode)
	}
}

// ── unit: password + cookie primitives ──────────────────────────────────────

func TestPasswordHashFormatAndVerify(t *testing.T) {
	h, err := HashPassword("s3cret")
	if err != nil {
		t.Fatal(err)
	}
	// Same storage format as the BFF: scrypt$<saltHex>$<keyHex> with a
	// 16-byte salt and 64-byte key (password.ts).
	parts := strings.Split(h, "$")
	if len(parts) != 3 || parts[0] != "scrypt" || len(parts[1]) != 32 || len(parts[2]) != 128 {
		t.Fatalf("hash format = %q, want scrypt$<32 hex>$<128 hex>", h)
	}
	if !VerifyPassword("s3cret", h) {
		t.Error("correct password did not verify")
	}
	if VerifyPassword("wrong", h) {
		t.Error("wrong password verified")
	}
	if VerifyPassword("s3cret", "") || VerifyPassword("s3cret", "bcrypt$aa$bb") {
		t.Error("malformed hash verified")
	}
}

func TestSessionSealExpiry(t *testing.T) {
	db, err := cp.Open(cptest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := New(db, Config{CookieSecret: "unit-secret"})
	if id, ok := a.openSession(a.sealSession("acct-1", time.Now().Add(time.Hour))); !ok || id != "acct-1" {
		t.Fatalf("roundtrip = (%q,%v), want (acct-1,true)", id, ok)
	}
	expired := a.sealSession("acct-1", time.Now().Add(-time.Hour))
	if _, ok := a.openSession(expired); ok {
		t.Error("expired session verified")
	}
}

// Cookies must carry Secure whenever the transport is https — direct TLS,
// a proxy's X-Forwarded-Proto, or the CARRIER_COOKIE_SECURE override — and
// must stay non-Secure on plain-http dev so browsers accept them.
func TestCookieSecureAttribute(t *testing.T) {
	sessionCookie := func(resp *http.Response) *http.Cookie {
		for _, c := range resp.Cookies() {
			if c.Name == SessionCookie {
				return c
			}
		}
		t.Fatal("no session cookie set")
		return nil
	}
	login := func(a *API, mutate func(*http.Request)) *http.Response {
		body := strings.NewReader(`{"email":"dev@example.com","password":"pw"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/dev-login", body)
		if mutate != nil {
			mutate(req)
		}
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		resp := rec.Result()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("dev-login = %d, want 200", resp.StatusCode)
		}
		return resp
	}

	a, _ := newTestAPI(t, devConfig())
	if c := sessionCookie(login(a, nil)); c.Secure {
		t.Fatal("plain http login: cookie must not be Secure")
	}
	if c := sessionCookie(login(a, func(r *http.Request) {
		r.Header.Set("X-Forwarded-Proto", "https")
	})); !c.Secure {
		t.Fatal("X-Forwarded-Proto=https: cookie must be Secure")
	}
	if c := sessionCookie(login(a, func(r *http.Request) {
		r.TLS = &tls.ConnectionState{}
	})); !c.Secure {
		t.Fatal("direct TLS: cookie must be Secure")
	}

	forced, _ := newTestAPI(t, Config{
		DevUserEmail: "dev@example.com", DevUserPassword: "pw", SecureCookies: true,
	})
	if c := sessionCookie(login(forced, nil)); !c.Secure {
		t.Fatal("SecureCookies override: cookie must be Secure")
	}
}
