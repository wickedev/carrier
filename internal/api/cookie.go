package api

// Signed stateless session cookie.
//
// Port note: the BFF's session cookie (web/apps/bff/src/auth/session.ts) used
// iron-session sealData/unsealData — an encrypted+signed opaque value whose
// payload is just {accountId}, TTL 7 days, delivered HttpOnly/SameSite=Lax/
// Path=/ (session.ts:10-33). The BFF's crypto.ts is NOT the cookie scheme
// (it is AES-256-GCM for config secrets, crypto.ts:1-5). Plan 02 Phase U2
// mandates HMAC-SHA256 with CARRIER_COOKIE_SECRET and no BFF cookie
// backward-compat (fresh start), so this ports the SEMANTICS — an opaque,
// tamper-proof, stateless cookie carrying the account id with a 7-day TTL —
// as: base64url(accountId "." expiryUnix) "." base64url(HMAC-SHA256(secret,
// payload)). The account id is not encrypted (unlike iron-session); it is a
// random UUID, not a secret.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// SessionCookie is the session cookie name (BFF session.ts:10).
const SessionCookie = "carrier_session"

// sessionTTL matches the BFF's 7-day cookie TTL (session.ts:11).
const sessionTTL = 7 * 24 * time.Hour

// oauthStateCookie is the OAuth CSRF state cookie name (BFF auth/index.ts:25).
const oauthStateCookie = "carrier_oauth_state"

func (a *API) sign(payload string) []byte {
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte(payload))
	return mac.Sum(nil)
}

// sealSession encodes+signs a session value for accountID expiring at exp.
func (a *API) sealSession(accountID string, exp time.Time) string {
	payload := accountID + "." + strconv.FormatInt(exp.Unix(), 10)
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) +
		"." + base64.RawURLEncoding.EncodeToString(a.sign(payload))
}

// openSession verifies a sealed session value and returns the account id.
// Any tamper, format, or expiry failure yields ok=false — the BFF likewise
// mapped every unseal error to "no session" (session.ts:41-52).
func (a *API) openSession(value string) (accountID string, ok bool) {
	dot := strings.LastIndexByte(value, '.')
	if dot < 0 {
		return "", false
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(value[:dot])
	if err != nil {
		return "", false
	}
	sig, err := base64.RawURLEncoding.DecodeString(value[dot+1:])
	if err != nil {
		return "", false
	}
	payload := string(payloadRaw)
	if !hmac.Equal(sig, a.sign(payload)) {
		return "", false
	}
	sep := strings.LastIndexByte(payload, '.')
	if sep <= 0 {
		return "", false
	}
	expUnix, err := strconv.ParseInt(payload[sep+1:], 10, 64)
	if err != nil || time.Now().Unix() > expUnix {
		return "", false
	}
	return payload[:sep], true
}

// secureCookie decides the cookie Secure attribute per request: forced on by
// CARRIER_COOKIE_SECURE, otherwise derived from the transport — direct TLS or
// an https X-Forwarded-Proto from a fronting proxy. Plain-http dev keeps
// working; anything served over https gets Secure cookies.
func (a *API) secureCookie(r *http.Request) bool {
	return a.cfg.SecureCookies || r.TLS != nil ||
		strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// setSessionCookie issues the session cookie with the BFF's attributes
// (session.ts:26-32): HttpOnly, SameSite=Lax, Path=/, MaxAge=TTL.
func (a *API) setSessionCookie(w http.ResponseWriter, r *http.Request, accountID string) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    a.sealSession(accountID, time.Now().Add(sessionTTL)),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   a.secureCookie(r),
		Path:     "/",
		MaxAge:   int(sessionTTL / time.Second),
	})
}

// clearSessionCookie deletes the session cookie (session.ts:55-60).
func (a *API) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    "",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   a.secureCookie(r),
		Path:     "/",
		MaxAge:   -1,
	})
}

// readSessionAccount extracts and verifies the session cookie from a request.
func (a *API) readSessionAccount(r *http.Request) (string, bool) {
	c, err := r.Cookie(SessionCookie)
	if err != nil || c.Value == "" {
		return "", false
	}
	return a.openSession(c.Value)
}

// setStateCookie issues the short-lived OAuth state cookie
// (auth/index.ts:34-40: HttpOnly, Lax, Path=/, MaxAge 600).
func (a *API) setStateCookie(w http.ResponseWriter, r *http.Request, state string) {
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookie,
		Value:    state,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   a.secureCookie(r),
		Path:     "/",
		MaxAge:   600,
	})
}

func (a *API) clearStateCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookie,
		Value:    "",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   a.secureCookie(r),
		Path:     "/",
		MaxAge:   -1,
	})
}
