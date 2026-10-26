package github

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Install flow. GitHub cannot tell the panel which GitHub user installed the app without user
// OAuth, so a Berth member cannot be proven to control an installation id. Instead:
//
//  1. When a member clicks "connect", the panel issues a state bound to (org, user, time),
//     signed with StateKey, valid for StateTTL; the install URL carries it.
//  2. GitHub redirects to the app's Setup URL with installation_id and the same state.
//  3. Connect accepts the installation only if the state verifies for this org and user, the
//     installation exists for this app (checked with the app JWT), it is not linked to another
//     org, and it was created or updated after the state was issued (minus a small skew), so an
//     old installation id seen elsewhere cannot be claimed with a fresh state.
//
// The remaining gap: someone who learns the id of an installation made by another person
// within that person's install window could race them. Enabling "Request user authorization
// (OAuth) during installation" and checking /user/installations closes it (not done in P1).

// StateTTL is how long an install state is accepted.
const StateTTL = time.Hour

const stateSkew = 2 * time.Minute

var errBadState = errors.New("the GitHub install link is invalid or expired; start the connection again from Berth")

// ErrInstallationUnavailable: the installation cannot be connected to this org. It is returned
// only after the state and freshness checks, and says nothing about who holds it.
var ErrInstallationUnavailable = errors.New("cannot connect this installation")

// NewState returns a signed install state for orgID and userID.
func (a *App) NewState(orgID, userID string) string {
	nonce := make([]byte, 9)
	_, _ = rand.Read(nonce)
	payload := strings.Join([]string{"v1", orgID, userID, strconv.FormatInt(a.cfg.Now().Unix(), 10), base64.RawURLEncoding.EncodeToString(nonce)}, "|")
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(payload)) + "." + enc.EncodeToString(a.mac([]byte(payload)))
}

func (a *App) mac(b []byte) []byte {
	m := hmac.New(sha256.New, append([]byte("berth-github-state|"), a.cfg.StateKey...))
	m.Write(b)
	return m.Sum(nil)
}

// CheckState verifies a state for orgID and userID and returns when it was issued.
func (a *App) CheckState(state, orgID, userID string) (time.Time, error) {
	if len(a.cfg.StateKey) < 16 {
		return time.Time{}, errors.New("github: install state key is not configured")
	}
	p64, s64, ok := strings.Cut(state, ".")
	if !ok || len(state) > 1024 {
		return time.Time{}, errBadState
	}
	enc := base64.RawURLEncoding
	payload, err1 := enc.DecodeString(p64)
	sig, err2 := enc.DecodeString(s64)
	if err1 != nil || err2 != nil || !hmac.Equal(sig, a.mac(payload)) {
		return time.Time{}, errBadState
	}
	f := strings.Split(string(payload), "|")
	if len(f) != 5 || f[0] != "v1" {
		return time.Time{}, errBadState
	}
	n, err := strconv.ParseInt(f[3], 10, 64)
	if err != nil {
		return time.Time{}, errBadState
	}
	issued := time.Unix(n, 0)
	now := a.cfg.Now()
	if now.Sub(issued) > StateTTL || issued.After(now.Add(stateSkew)) {
		return time.Time{}, errBadState
	}
	// Compare org and user after the MAC so the result does not depend on secret-derived data.
	if subtleNe(f[1], orgID) || subtleNe(f[2], userID) {
		return time.Time{}, errBadState
	}
	return issued, nil
}

// StateOrg returns the org id a state names, unverified (the setup redirect has no org in its
// URL). Connect still verifies the state for that org and the calling user.
func StateOrg(state string) string {
	p64, _, _ := strings.Cut(state, ".")
	payload, err := base64.RawURLEncoding.DecodeString(p64)
	if err != nil {
		return ""
	}
	f := strings.Split(string(payload), "|")
	if len(f) != 5 || f[0] != "v1" {
		return ""
	}
	return f[1]
}

func subtleNe(a, b string) bool { return !hmac.Equal([]byte(a), []byte(b)) }

// ErrState wraps every rejection of the install state (the API maps it to 422).
var ErrState = errBadState

// Connect links installationID to orgID after the checks described above. It is idempotent for
// an installation already linked to orgID.
func (a *App) Connect(ctx context.Context, st store.Store, orgID, userID string, installationID int64, state string) (*core.GitHubInstallation, error) {
	if !a.Configured() {
		return nil, ErrNotConfigured
	}
	issued, err := a.CheckState(state, orgID, userID)
	if err != nil {
		return nil, err
	}
	if installationID <= 0 {
		return nil, fmt.Errorf("installation id: %w", core.ErrInvalid)
	}
	cur, err := st.System().InstallationByGitHubID(ctx, installationID)
	switch {
	case err == nil && cur.OrgID == orgID:
		return cur, nil
	case err != nil && !errors.Is(err, core.ErrNotFound):
		return nil, err
	}
	linkedElsewhere := err == nil
	inst, err := a.Installation(ctx, installationID)
	if IsNotFound(err) {
		return nil, fmt.Errorf("installation %d: %w", installationID, core.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	changed := inst.CreatedAt
	if inst.UpdatedAt.After(changed) {
		changed = inst.UpdatedAt
	}
	if changed.Before(issued.Add(-stateSkew)) {
		return nil, errBadState
	}
	// Checked last, so the answer for an installation of another org is the same as for any
	// other one this caller cannot take, once they passed the checks above.
	if linkedElsewhere {
		return nil, ErrInstallationUnavailable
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

// Repos lists the repositories of every installation of orgID.
func (a *App) Repos(ctx context.Context, os store.OrgStore) ([]Repo, error) {
	if !a.Configured() {
		return nil, ErrNotConfigured
	}
	insts, err := os.Installations(ctx)
	if err != nil {
		return nil, err
	}
	var out []Repo
	for _, in := range insts {
		rs, err := a.InstallationRepos(ctx, in.InstallationID)
		if err != nil {
			return nil, fmt.Errorf("repositories of installation %d: %w", in.InstallationID, err)
		}
		out = append(out, rs...)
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
