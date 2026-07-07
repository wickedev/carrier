package api

// GitHub App capabilities behind an injectable seam, mirroring the App slice
// of the BFF's GithubProvider (web/apps/bff/src/auth/github-provider.ts:41-54)
// plus its org-scoping gates (routes/github.ts:43-67). The DEFAULT
// implementation is the unconfigured one: it behaves exactly like the BFF
// with no GITHUB_APP_ID/GITHUB_PRIVATE_KEY (isGithubAppConfigured=false) —
// installations/repos answer empty, token-minting operations error. A live
// App-authenticated implementation (the octokit half) has NOT been ported;
// tests inject fakes through Config.GithubApp.

import (
	"context"
	"errors"
	"net/http"
)

// GithubInstallationRef is one App installation (github-provider.ts:30-33).
type GithubInstallationRef struct {
	InstallationID int64
	AccountLogin   string
}

// GithubRepoRef is one repo an installation grants access to
// (github-provider.ts:24-28).
type GithubRepoRef struct {
	FullName      string
	DefaultBranch string
	Private       bool
}

// OpenPullRequestInput mirrors github-provider.ts:57-66.
type OpenPullRequestInput struct {
	InstallationID int64
	RepoFullName   string
	Head           string // source branch (carrier/<session>)
	Base           string // the repo's default branch
	Title          string
	Body           string
}

// GithubApp is the App slice of the BFF's GithubProvider: installations,
// repos, clone tokens, and PRs.
type GithubApp interface {
	ListInstallations(ctx context.Context) ([]GithubInstallationRef, error)
	ListInstallationRepos(ctx context.Context, installationID int64) ([]GithubRepoRef, error)
	// CloneInfo mints a tokenized https clone/push URL for the repo.
	CloneInfo(ctx context.Context, installationID int64, repoFullName string) (cloneURL string, err error)
	// OpenPullRequest opens a PR for a freshly-pushed branch, returning its URL.
	OpenPullRequest(ctx context.Context, in OpenPullRequestInput) (url string, err error)
}

// errGithubAppNotConfigured carries the BFF's requireApp message
// (github-provider.ts:109-115).
var errGithubAppNotConfigured = errors.New("GitHub App is not configured (set GITHUB_APP_ID and GITHUB_PRIVATE_KEY)")

// unconfiguredGithubApp is the missing-config behavior
// (github-provider.ts:140-190): reads answer empty, writes error.
type unconfiguredGithubApp struct{}

func (unconfiguredGithubApp) ListInstallations(context.Context) ([]GithubInstallationRef, error) {
	return nil, nil
}

func (unconfiguredGithubApp) ListInstallationRepos(context.Context, int64) ([]GithubRepoRef, error) {
	return nil, nil
}

func (unconfiguredGithubApp) CloneInfo(context.Context, int64, string) (string, error) {
	return "", errGithubAppNotConfigured
}

func (unconfiguredGithubApp) OpenPullRequest(context.Context, OpenPullRequestInput) (string, error) {
	return "", errGithubAppNotConfigured
}

// orgInstallations is the single authorization gate for every repo-access
// path: an installation belongs to an org iff its account login matches the
// org's GitHub login (slug) — GitHub is the source of truth, never client
// input or the DB cache (github.ts:37-49).
func (a *API) orgInstallations(ctx context.Context, org *orgRow) ([]GithubInstallationRef, error) {
	live, err := a.githubApp.ListInstallations(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]GithubInstallationRef, 0, len(live))
	for _, inst := range live {
		if inst.AccountLogin == org.Slug {
			out = append(out, inst)
		}
	}
	return out, nil
}

// orgOwnsRepo re-checks at USE time whether the org may use an installation +
// repo (github.ts:51-67).
func (a *API) orgOwnsRepo(ctx context.Context, org *orgRow, installationID int64, repoFullName string) (bool, error) {
	owned, err := a.orgInstallations(ctx, org)
	if err != nil {
		return false, err
	}
	found := false
	for _, inst := range owned {
		if inst.InstallationID == installationID {
			found = true
			break
		}
	}
	if !found {
		return false, nil
	}
	repos, err := a.githubApp.ListInstallationRepos(ctx, installationID)
	if err != nil {
		return false, err
	}
	for _, r := range repos {
		if r.FullName == repoFullName {
			return true, nil
		}
	}
	return false, nil
}

// installationDTO / repoRefDTO are the BFF's InstallationDtoSchema
// (github.ts:25-35).
type repoRefDTO struct {
	FullName      string `json:"fullName"`
	DefaultBranch string `json:"defaultBranch"`
	Private       bool   `json:"private"`
}

type installationDTO struct {
	InstallationID int64        `json:"installationId"`
	AccountLogin   string       `json:"accountLogin"`
	Repos          []repoRefDTO `json:"repos"`
}

// handleOrgInstallations is GET /api/github/orgs/{org}/installations
// (github.ts:73-93): the org's App installations + their repos. With the App
// unconfigured this is an empty list, exactly like the BFF.
func (a *API) handleOrgInstallations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acct := AccountFrom(ctx)
	org, _, err := a.resolveOrg(ctx, acct.ID, r.PathValue("org"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "org lookup failed")
		return
	}
	if org == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	installs, err := a.orgInstallations(ctx, org)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "installation lookup failed")
		return
	}
	out := []installationDTO{}
	for _, inst := range installs {
		repos, err := a.githubApp.ListInstallationRepos(ctx, inst.InstallationID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "installation lookup failed")
			return
		}
		dto := installationDTO{
			InstallationID: inst.InstallationID,
			AccountLogin:   inst.AccountLogin,
			Repos:          []repoRefDTO{},
		}
		for _, rr := range repos {
			dto.Repos = append(dto.Repos, repoRefDTO{
				FullName: rr.FullName, DefaultBranch: rr.DefaultBranch, Private: rr.Private,
			})
		}
		out = append(out, dto)
	}
	writeJSON(w, http.StatusOK, out)
}
