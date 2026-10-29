package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Install flow ("Connect GitHub"):
//
//  1. A member clicks "Connect GitHub". BeginInstall issues a single-use state bound to the
//     member, their session and the org, and returns the app's install URL with it.
//  2. GitHub sends the browser to the app's Setup URL with installation_id and the state.
//     Setup consumes the state and checks that the installation exists for this app (app JWT).
//  3. With OAuth credentials (every app created from the UI has them), Setup then sends the
//     browser through GitHub's user authorization with a second state; CompleteOAuth exchanges
//     the code, lists the user's installations (GET /user/installations) and connects the
//     installation only if it is among them. A member therefore cannot connect an
//     installation by guessing or learning its id.
//     Without OAuth credentials (an app given by flags without --github-client-id) the older
//     check applies: the installation must have been created or updated after the state was
//     issued (minus a small skew).
//  4. An installation belongs to at most one Berth org (github_installations.installation_id is
//     unique): connecting one that another org holds fails with ErrInstallationUnavailable,
//     which says nothing about who holds it.

const stateSkew = 2 * time.Minute

// ErrInstallationUnavailable: the installation cannot be connected to this org. It is returned
// only after the state and access checks, and says nothing about who holds it.
var ErrInstallationUnavailable = errors.New("cannot connect this installation")

// ErrNotConfigured means the GitHub App has no credentials.
var ErrNotConfigured = errors.New("the GitHub App is not configured")

var returnRe = regexp.MustCompile(`^/o/[A-Za-z0-9_-]{1,64}(/[A-Za-z0-9_.-]{1,128}){0,6}/?$`)

// SafeReturn returns p when it is a panel path inside org orgID ("/o/<org>/..."), else the
// org's Git settings page. It never returns an absolute URL, so a state cannot redirect off the
// panel.
func SafeReturn(p, orgID string) string {
	def := "/o/" + orgID + "/settings/git"
	if p == "" || !returnRe.MatchString(p) || strings.Contains(p, "..") || !strings.HasPrefix(p, "/o/"+orgID+"/") && p != "/o/"+orgID {
		return def
	}
	return p
}

// BeginInstall returns the install URL for orgID, with a state bound to userID and session.
// returnTo is where the browser goes afterwards (SafeReturn).
func (a *App) BeginInstall(orgID, userID string, session []byte, returnTo string) (string, error) {
	if !a.Configured() || a.Slug() == "" {
		return "", ErrNotConfigured
	}
	if len(session) == 0 {
		return "", ErrState
	}
	st := a.states.issue(Pending{Kind: StateInstall, UserID: userID, Session: session, OrgID: orgID, ReturnTo: SafeReturn(returnTo, orgID)})
	return a.InstallURL(st), nil
}

// SetupResult is the outcome of Setup and CompleteOAuth.
type SetupResult struct {
	OrgID    string
	ReturnTo string
	// Installation is set when the installation is connected.
	Installation *core.GitHubInstallation
	// AuthorizeURL is set when the browser must authorize the user first (OAuth).
	AuthorizeURL string
}

// Authorizer checks that the user may still connect GitHub in orgID (membership and role are
// re-checked at every step: they may have changed since the state was issued).
type Authorizer func(ctx context.Context, orgID string) error

// PeekInstallState returns the org and return path of an install state without consuming it,
// only when it was issued to userID and session (to send failures to the right page).
func (a *App) PeekInstallState(state, userID string, session []byte) (orgID, returnTo string, ok bool) {
	p, ok := a.states.peek(state, userID, session)
	if !ok || (p.Kind != StateInstall && p.Kind != StateOAuth) {
		return "", "", false
	}
	return p.OrgID, p.ReturnTo, true
}

// Setup handles GitHub's redirect to the Setup URL after an install (or a change of the
// installation started from Berth). callbackURL is the OAuth redirect URI.
func (a *App) Setup(ctx context.Context, st store.Store, state, userID string, session []byte, installationID int64, callbackURL string, can Authorizer) (*SetupResult, error) {
	if !a.Configured() {
		return nil, ErrNotConfigured
	}
	p, err := a.states.consume(state, StateInstall, userID, session)
	if err != nil {
		return nil, err
	}
	res := &SetupResult{OrgID: p.OrgID, ReturnTo: p.ReturnTo}
	if err := can(ctx, p.OrgID); err != nil {
		return res, err
	}
	if installationID <= 0 {
		return res, fmt.Errorf("installation id: %w", core.ErrInvalid)
	}
	if cur, err := st.System().InstallationByGitHubID(ctx, installationID); err == nil && cur.OrgID == p.OrgID {
		a.Forget(installationID) // repositories may have changed
		res.Installation = cur
		return res, nil
	} else if err != nil && !errors.Is(err, core.ErrNotFound) {
		return res, err
	}
	inst, err := a.Installation(ctx, installationID)
	if IsNotFound(err) {
		return res, fmt.Errorf("installation %d: %w", installationID, core.ErrNotFound)
	}
	if err != nil {
		return res, err
	}
	if a.OAuthReady() {
		st := a.states.issue(Pending{Kind: StateOAuth, UserID: userID, Session: session, OrgID: p.OrgID, ReturnTo: p.ReturnTo, InstallationID: inst.ID})
		res.AuthorizeURL = a.AuthorizeURL(st, callbackURL)
		return res, nil
	}
	// No user authorization possible: accept only an installation made or changed during this
	// flow, so an old installation id seen elsewhere cannot be claimed with a fresh state.
	changed := inst.CreatedAt
	if inst.UpdatedAt.After(changed) {
		changed = inst.UpdatedAt
	}
	if changed.Before(p.Issued.Add(-stateSkew)) {
		return res, ErrState
	}
	g, err := a.bind(ctx, st, p.OrgID, userID, inst)
	res.Installation = g
	return res, err
}

// CompleteOAuth handles GitHub's redirect after the user authorized the app: it connects the
// installation of the state when the user can access it.
func (a *App) CompleteOAuth(ctx context.Context, st store.Store, state, code, userID string, session []byte, callbackURL string, can Authorizer) (*SetupResult, error) {
	if !a.Configured() || !a.OAuthReady() {
		return nil, ErrNotConfigured
	}
	p, err := a.states.consume(state, StateOAuth, userID, session)
	if err != nil {
		return nil, err
	}
	res := &SetupResult{OrgID: p.OrgID, ReturnTo: p.ReturnTo}
	if err := can(ctx, p.OrgID); err != nil {
		return res, err
	}
	ids, err := a.userInstallations(ctx, code, callbackURL)
	if err != nil {
		return res, err
	}
	if !ids[p.InstallationID] {
		return res, ErrNotAccessible
	}
	inst, err := a.Installation(ctx, p.InstallationID)
	if IsNotFound(err) {
		return res, fmt.Errorf("installation %d: %w", p.InstallationID, core.ErrNotFound)
	}
	if err != nil {
		return res, err
	}
	g, err := a.bind(ctx, st, p.OrgID, userID, inst)
	res.Installation = g
	return res, err
}

// bind links inst to orgID (idempotent for the same org).
func (a *App) bind(ctx context.Context, st store.Store, orgID, userID string, inst *Installation) (*core.GitHubInstallation, error) {
	cur, err := st.System().InstallationByGitHubID(ctx, inst.ID)
	switch {
	case err == nil && cur.OrgID == orgID:
		return cur, nil
	case err == nil:
		return nil, ErrInstallationUnavailable
	case !errors.Is(err, core.ErrNotFound):
		return nil, err
	}
	g := &core.GitHubInstallation{InstallationID: inst.ID, AccountLogin: inst.Account.Login, CreatedAt: a.cfg.Now().UTC()}
	if err := st.Org(orgID).AddInstallation(ctx, g); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil, ErrInstallationUnavailable // connected elsewhere concurrently
		}
		return nil, err
	}
	a.Forget(inst.ID)
	return g, nil
}

// Installation fetches an installation with the app JWT (proves it is an installation of this
// app).
func (a *App) Installation(ctx context.Context, id int64) (*Installation, error) {
	tok, err := a.jwt()
	if err != nil {
		return nil, err
	}
	var inst Installation
	if err := a.do(ctx, http.MethodGet, "/app/installations/"+strconv.FormatInt(id, 10), "Bearer "+tok, nil, &inst); err != nil {
		return nil, err
	}
	return &inst, nil
}

const instTTL = time.Minute

// cachedInstallation is Installation cached for a minute (webhooks and Forget drop it).
func (a *App) cachedInstallation(ctx context.Context, id int64) (*Installation, error) {
	now := a.cfg.Now()
	a.mu.Lock()
	epoch, revision := a.epoch, a.revisions[id]
	if c, ok := a.insts[id]; ok && now.Sub(c.at) < instTTL {
		a.mu.Unlock()
		return c.inst, nil
	}
	a.mu.Unlock()
	inst, err := a.Installation(ctx, id)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if epoch != a.epoch || revision != a.revisions[id] {
		a.mu.Unlock()
		return nil, errAccessChanged
	}
	a.insts[id] = cachedInst{inst: inst, at: now}
	a.mu.Unlock()
	return inst, nil
}

// InstallationView is one installation of an org as the settings page shows it.
type InstallationView struct {
	InstallationID      int64  `json:"installation_id"`
	AccountLogin        string `json:"account_login"`
	AccountType         string `json:"account_type"`         // User | Organization | "" (unknown)
	RepositorySelection string `json:"repository_selection"` // all | selected | ""
	// Status: active, suspended (on GitHub), missing (uninstalled, or an installation of
	// another app: the panel's app was replaced), unknown (GitHub did not answer).
	Status      string    `json:"status"`
	ManageURL   string    `json:"manage_url"`
	ConnectedAt time.Time `json:"connected_at"`
}

// InstallationViews lists the org's installations with what GitHub says about them now.
func (a *App) InstallationViews(ctx context.Context, os store.OrgStore) ([]InstallationView, error) {
	insts, err := os.Installations(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]InstallationView, 0, len(insts))
	for _, in := range insts {
		v := InstallationView{InstallationID: in.InstallationID, AccountLogin: in.AccountLogin, ConnectedAt: in.CreatedAt, Status: "unknown"}
		if a.Configured() {
			gi, err := a.cachedInstallation(ctx, in.InstallationID)
			switch {
			case err == nil:
				v.AccountType = gi.Account.Type
				v.RepositorySelection = gi.RepositorySelection
				if gi.Account.Login != "" {
					v.AccountLogin = gi.Account.Login
				}
				v.Status = "active"
				if gi.SuspendedAt != nil {
					v.Status = "suspended"
				}
				v.ManageURL = a.manageURL(gi)
			case IsNotFound(err):
				v.Status = "missing"
			default:
				a.log.Warn("look up GitHub installation", "installation", in.InstallationID, "err", err)
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// manageURL is the installation's settings page on GitHub (repository access, uninstall). Only
// URLs on the configured GitHub host are passed through.
func (a *App) manageURL(gi *Installation) string {
	if gi.HTMLURL != "" && strings.HasPrefix(gi.HTMLURL, a.cfg.WebURL+"/") {
		return gi.HTMLURL
	}
	id := strconv.FormatInt(gi.ID, 10)
	if gi.Account.Type == "Organization" && loginRe.MatchString(gi.Account.Login) {
		return a.cfg.WebURL + "/organizations/" + gi.Account.Login + "/settings/installations/" + id
	}
	return a.cfg.WebURL + "/settings/installations/" + id
}

var loginRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)

// Unlink removes installationID from the org (it stays installed on GitHub) and disconnects
// the services of its repositories, which keep their repository URL (public repositories keep
// deploying anonymously). An installation of another org is core.ErrNotFound.
func (a *App) Unlink(ctx context.Context, os store.OrgStore, installationID int64) error {
	insts, err := os.Installations(ctx)
	if err != nil {
		return err
	}
	found := false
	for _, in := range insts {
		found = found || in.InstallationID == installationID
	}
	if !found {
		return fmt.Errorf("installation %d: %w", installationID, core.ErrNotFound)
	}
	var repoIDs []int64
	listed := false
	if a.Configured() {
		if rs, err := a.InstallationRepos(ctx, installationID); err == nil {
			listed = true
			for _, r := range rs {
				repoIDs = append(repoIDs, r.ID)
			}
		}
	}
	if err := os.DeleteInstallation(ctx, installationID); err != nil {
		return err
	}
	a.Forget(installationID)
	if listed {
		return disconnectRepos(ctx, os, repoIDs)
	}
	// The repositories cannot be listed (uninstalled, suspended, or the app was replaced):
	// disconnect every connected service no remaining installation can reach.
	return a.disconnectUnreachable(ctx, os)
}

func (a *App) disconnectUnreachable(ctx context.Context, os store.OrgStore) error {
	projects, err := os.Projects(ctx)
	if err != nil {
		return err
	}
	for _, p := range projects {
		svcs, err := os.Services(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, s := range svcs {
			if s.Source.GitHubRepoID == 0 {
				continue
			}
			if a.Configured() {
				if _, err := a.FindRepo(ctx, os, s.Source.GitHubRepoID); err == nil {
					continue
				} else if !errors.Is(err, core.ErrNotFound) {
					return err
				}
			}
			s.Source.GitHubRepoID = 0
			if err := os.UpdateService(ctx, &s); err != nil {
				return err
			}
		}
	}
	return nil
}

// usable reports whether an installation's repositories can be listed; an uninstalled,
// suspended or foreign installation is skipped instead of failing the whole list.
func skippable(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && (ae.Status == http.StatusNotFound || ae.Status == http.StatusForbidden || ae.Status == http.StatusUnauthorized)
}

// Repos lists the repositories of every installation of orgID. Installations GitHub no longer
// knows (or suspended ones) are skipped; it fails only when none could be listed.
func (a *App) Repos(ctx context.Context, os store.OrgStore) ([]Repo, error) {
	if !a.Configured() {
		return nil, ErrNotConfigured
	}
	insts, err := os.Installations(ctx)
	if err != nil {
		return nil, err
	}
	out := []Repo{}
	var firstErr error
	ok := 0
	for _, in := range insts {
		rs, err := a.InstallationRepos(ctx, in.InstallationID)
		if err != nil {
			if skippable(err) {
				a.log.Info("skip GitHub installation", "installation", in.InstallationID, "err", err)
				continue
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("repositories of installation %d: %w", in.InstallationID, err)
			}
			continue
		}
		ok++
		out = append(out, rs...)
	}
	if ok == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// FindRepo returns repoID if one of the org's installations can access it (refreshing the
// cached lists once before giving up), else core.ErrNotFound.
func (a *App) FindRepo(ctx context.Context, os store.OrgStore, repoID int64) (*Repo, error) {
	if !a.Configured() {
		return nil, ErrNotConfigured
	}
	insts, err := os.Installations(ctx)
	if err != nil {
		return nil, err
	}
	for pass := 0; pass < 2; pass++ {
		for _, in := range insts {
			if pass == 1 {
				a.Forget(in.InstallationID)
			}
			rs, err := a.InstallationRepos(ctx, in.InstallationID)
			if err != nil {
				a.log.Warn("list installation repositories", "installation", in.InstallationID, "err", err)
				continue
			}
			for i := range rs {
				if rs[i].ID == repoID {
					r := rs[i]
					return &r, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("repository %d: %w", repoID, core.ErrNotFound)
}

var (
	repoNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$`)
	shaRe      = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// ValidRepoName reports whether s is an owner/name safe to put in an API path.
func ValidRepoName(s string) bool { return repoNameRe.MatchString(s) && !strings.Contains(s, "..") }
