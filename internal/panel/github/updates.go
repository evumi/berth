package github

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/updates"
)

// UpdateCredentials may use only installations bound to the platform organization.
// It never searches tenant organizations, even for a platform admin.
type UpdateCredentials struct {
	app    *App
	store  store.Store
	apiURL string
}

func NewUpdateCredentials(app *App, st store.Store, apiURL string) *UpdateCredentials {
	if apiURL == "" {
		apiURL = updates.DefaultGitHubAPI
	}
	return &UpdateCredentials{app: app, store: st, apiURL: strings.TrimRight(apiURL, "/")}
}

func appUnavailable(repo string) error {
	return &updates.CheckError{Code: updates.CodeAppUnavailable, Msg: "in the platform team's GitHub settings, connect an active installation and select " + repo + " with Contents: read access; or configure an update token"}
}

// bound reads the binding on every request; deleting it revokes update use immediately.
func (p *UpdateCredentials) bound(ctx context.Context) (string, []core.GitHubInstallation, error) {
	orgID, err := p.store.System().FirstOrgID(ctx)
	if err != nil {
		return "", nil, appReadError(err)
	}
	if orgID == "" {
		return "", nil, nil
	}
	installs, err := p.store.Org(orgID).Installations(ctx)
	if err != nil {
		return "", nil, appReadError(err)
	}
	return orgID, installs, nil
}

func (p *UpdateCredentials) configured() bool {
	return p.app != nil && p.app.Configured() && p.apiURL == p.app.cfg.APIURL
}

func (p *UpdateCredentials) List(ctx context.Context, repo string) (updates.AppInstallations, error) {
	out := updates.AppInstallations{Configured: p.configured(), Items: []updates.AppInstallation{}}
	orgID, installs, err := p.bound(ctx)
	out.OrgID = orgID
	if err != nil {
		return out, err
	}
	if !out.Configured || !ValidRepoName(repo) {
		return out, nil
	}
	for _, in := range installs {
		item, _, err := p.candidate(ctx, repo, in, 0, false)
		if err != nil {
			return out, err
		}
		if item.InstallationID != 0 {
			out.Items = append(out.Items, item)
		}
	}
	sort.Slice(out.Items, func(i, j int) bool { return out.Items[i].InstallationID < out.Items[j].InstallationID })
	return out, nil
}

func (p *UpdateCredentials) Resolve(ctx context.Context, repo string, installationID, repoID int64, refresh bool) (updates.AppInstallation, string, error) {
	if !p.configured() || !ValidRepoName(repo) {
		return updates.AppInstallation{}, "", appUnavailable(repo)
	}
	credentials := p.app.current()
	_, installs, err := p.bound(ctx)
	if err != nil {
		return updates.AppInstallation{}, "", err
	}
	var chosen updates.AppInstallation
	var token string
	for _, in := range installs {
		if installationID != 0 && in.InstallationID != installationID {
			continue
		}
		item, tok, err := p.candidate(ctx, repo, in, repoID, refresh)
		// Uncertain eligibility cannot silently select a different installation.
		if err != nil {
			return updates.AppInstallation{}, "", err
		}
		if item.InstallationID == 0 {
			continue
		}
		if chosen.InstallationID != 0 {
			return updates.AppInstallation{}, "", &updates.CheckError{Code: updates.CodeAppAmbiguous, Msg: "multiple installations in the platform team can read " + repo + "; select one in Update credentials"}
		}
		chosen, token = item, tok
	}
	if chosen.InstallationID == 0 {
		return chosen, "", appUnavailable(repo)
	}
	// Recheck after GitHub I/O so a concurrent disconnect cannot revive a binding.
	_, current, err := p.bound(ctx)
	if err != nil {
		return updates.AppInstallation{}, "", err
	}
	if credentials != p.app.current() {
		return updates.AppInstallation{}, "", appUnavailable(repo)
	}
	for _, in := range current {
		if in.InstallationID == chosen.InstallationID {
			return chosen, token, nil
		}
	}
	return updates.AppInstallation{}, "", appUnavailable(repo)
}

func (p *UpdateCredentials) candidate(ctx context.Context, repo string, in core.GitHubInstallation, repoID int64, refresh bool) (updates.AppInstallation, string, error) {
	if refresh {
		p.app.Forget(in.InstallationID)
	}
	// Fetch fresh so suspension and permission changes apply even to cached tokens.
	inst, err := p.app.Installation(ctx, in.InstallationID)
	if err != nil {
		return updates.AppInstallation{}, "", candidateError(err)
	}
	if inst.SuspendedAt != nil || (inst.Permissions["contents"] != "read" && inst.Permissions["contents"] != "write") {
		return updates.AppInstallation{}, "", nil
	}
	repos, err := p.app.InstallationRepos(ctx, in.InstallationID)
	if err != nil {
		return updates.AppInstallation{}, "", candidateError(err)
	}
	for _, r := range repos {
		if !strings.EqualFold(r.FullName, repo) || r.ID <= 0 || (repoID != 0 && repoID != r.ID) {
			continue
		}
		tok, err := p.app.InstallationToken(ctx, in.InstallationID, []int64{r.ID}, PermClone)
		if err != nil {
			return updates.AppInstallation{}, "", candidateError(err)
		}
		return updates.AppInstallation{InstallationID: in.InstallationID, RepoID: r.ID, Account: inst.Account.Login}, tok, nil
	}
	return updates.AppInstallation{}, "", nil
}

func candidateError(err error) error {
	var ae *APIError
	if errors.As(err, &ae) && (ae.Status == http.StatusNotFound || ae.Status == http.StatusUnprocessableEntity) {
		return nil
	}
	return appReadError(err)
}

func appReadError(err error) error {
	code, msg := updates.CodeNetwork, "could not verify the platform team's GitHub App access; retry the check"
	var ae *APIError
	if errors.As(err, &ae) {
		switch ae.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			code, msg = updates.CodeAppUnavailable, "GitHub refused the platform team's App access; check the installation and Contents: read permission"
		case http.StatusTooManyRequests:
			code, msg = updates.CodeRateLimited, "GitHub API rate limit reached; retry later"
		}
	}
	// GitHub messages may echo inputs: return only our safe text, never the raw error.
	return &updates.CheckError{Code: code, Msg: msg}
}
