package api

// GitHub OAuth behind an injectable interface, mirroring the BFF's
// GithubProvider (web/apps/bff/src/auth/github-provider.ts:36-55) so tests can
// stub the network. Phase U2 ports only the login surface (getAuthorizeUrl +
// exchangeCode); the GitHub App capabilities (installations/repos/clone/PR)
// belong to a later phase.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/github"
)

// GithubUser is the authenticated OAuth user (github-provider.ts:10-16).
// Name/Email are pointers because the BFF stored them as nullable columns.
type GithubUser struct {
	GithubUserID string
	Login        string
	Name         *string
	AvatarURL    string
	Email        *string
}

// GithubOrgRef is one org the user belongs to (github-provider.ts:18-22).
type GithubOrgRef struct {
	GithubOrgID string
	Login       string
	Name        string
}

// GithubProvider is the login slice of the BFF's GithubProvider interface.
type GithubProvider interface {
	// AuthorizeURL builds the OAuth authorize URL carrying the CSRF state.
	AuthorizeURL(state string) string
	// ExchangeCode exchanges an OAuth code for the user + their orgs.
	ExchangeCode(ctx context.Context, code string) (GithubUser, []GithubOrgRef, error)
}

// GithubOAuth is the real implementation over golang.org/x/oauth2. Endpoint
// and APIBase are exported so tests can point both at an httptest stub.
type GithubOAuth struct {
	OAuth   oauth2.Config
	APIBase string // e.g. https://api.github.com
}

// NewGithubOAuth builds the provider against the public GitHub endpoints with
// the BFF's OAuth scopes (github-provider.ts:80: read:user, read:org,
// user:email).
func NewGithubOAuth(clientID, clientSecret string) *GithubOAuth {
	return &GithubOAuth{
		OAuth: oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			Endpoint:     github.Endpoint,
			Scopes:       []string{"read:user", "read:org", "user:email"},
		},
		APIBase: "https://api.github.com",
	}
}

func (g *GithubOAuth) AuthorizeURL(state string) string {
	return g.OAuth.AuthCodeURL(state)
}

// ExchangeCode exchanges the code and loads GET /user + GET /user/orgs,
// mapping fields exactly as the BFF did (github-provider.ts:85-106).
func (g *GithubOAuth) ExchangeCode(ctx context.Context, code string) (GithubUser, []GithubOrgRef, error) {
	tok, err := g.OAuth.Exchange(ctx, code)
	if err != nil {
		return GithubUser{}, nil, fmt.Errorf("api: github token exchange: %w", err)
	}
	client := g.OAuth.Client(ctx, tok)

	var u struct {
		ID        int64   `json:"id"`
		Login     string  `json:"login"`
		Name      *string `json:"name"`
		AvatarURL string  `json:"avatar_url"`
		Email     *string `json:"email"`
	}
	if err := g.getJSON(client, "/user", &u); err != nil {
		return GithubUser{}, nil, err
	}

	var rawOrgs []struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := g.getJSON(client, "/user/orgs", &rawOrgs); err != nil {
		return GithubUser{}, nil, err
	}

	orgs := make([]GithubOrgRef, 0, len(rawOrgs))
	for _, o := range rawOrgs {
		// The BFF used the login for both slug and display name
		// (github-provider.ts:100-104).
		orgs = append(orgs, GithubOrgRef{
			GithubOrgID: strconv.FormatInt(o.ID, 10),
			Login:       o.Login,
			Name:        o.Login,
		})
	}
	return GithubUser{
		GithubUserID: strconv.FormatInt(u.ID, 10),
		Login:        u.Login,
		Name:         u.Name,
		AvatarURL:    u.AvatarURL,
		Email:        u.Email,
	}, orgs, nil
}

func (g *GithubOAuth) getJSON(client *http.Client, path string, v any) error {
	resp, err := client.Get(g.APIBase + path)
	if err != nil {
		return fmt.Errorf("api: github GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("api: github GET %s: status %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		return fmt.Errorf("api: github GET %s: decode: %w", path, err)
	}
	return nil
}
