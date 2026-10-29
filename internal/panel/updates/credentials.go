package updates

import "context"

// AppInstallation is safe to return to platform admins; it never contains a token.
type AppInstallation struct {
	InstallationID int64  `json:"installation_id"`
	RepoID         int64  `json:"repo_id"`
	Account        string `json:"account"`
}

// AppConnection explains why a platform-team connection can or cannot read releases.
// It contains no tokens and never describes another tenant's installations.
type AppConnection struct {
	InstallationID int64  `json:"installation_id"`
	Account        string `json:"account"`
	Status         string `json:"status"` // ready, repository_missing, contents_missing, suspended, missing
}

type AppInstallations struct {
	Configured  bool              `json:"configured"`
	OrgID       string            `json:"org_id"`
	Items       []AppInstallation `json:"items"`
	Connections []AppConnection   `json:"connections"`
}

// AppCredentials is restricted to installations bound to the platform organization.
// Resolve validates that binding on every request and mints only contents:read for repo.
// Zero IDs select the sole matching installation; multiple matches require a choice.
type AppCredentials interface {
	List(ctx context.Context, repo string) (AppInstallations, error)
	Resolve(ctx context.Context, repo string, installationID, repoID int64, refresh bool) (AppInstallation, string, error)
}

// Credential is deliberately not serializable; Status exposes only source metadata.
type Credential struct {
	Token       string `json:"-"`
	Refreshable bool   `json:"-"`
}

func (m *Manager) AppInstallations(ctx context.Context) (AppInstallations, error) {
	if m.d.App == nil {
		return AppInstallations{Items: []AppInstallation{}}, nil
	}
	return m.d.App.List(ctx, m.cfg.Repo)
}

func (m *Manager) requestCredential(ctx context.Context, refresh bool) (Credential, error) {
	m.mu.Lock()
	version := m.credentialVersion
	m.mu.Unlock()
	st, err := m.settings(ctx)
	if err != nil {
		return Credential{}, &CheckError{Code: CodeNetwork, Msg: "could not read update credentials"}
	}
	if tok, source := m.token(st); source != "" {
		if tok == "" {
			return Credential{}, &CheckError{Code: CodeTokenInvalid, Msg: "the saved update token could not be decrypted; replace or clear it in Update credentials"}
		}
		return Credential{Token: tok}, nil
	}
	m.mu.Lock()
	m.appUsed = AppInstallation{}
	m.mu.Unlock()
	if m.d.App != nil {
		selected, tok, err := m.d.App.Resolve(ctx, m.cfg.Repo, st.AppInstallationID, st.AppRepoID, refresh)
		if err != nil {
			return Credential{}, err
		}
		m.mu.Lock()
		if version != m.credentialVersion {
			m.mu.Unlock()
			return Credential{}, &CheckError{Code: CodeNetwork, Msg: "update credentials changed during the request; retry the check"}
		}
		m.appUsed = selected
		m.mu.Unlock()
		return Credential{Token: tok, Refreshable: true}, nil
	}
	return Credential{}, &CheckError{Code: CodeTokenMissing, Msg: "allow the platform team's GitHub App to read " + m.cfg.Repo + " (Contents: read), or configure an update token"}
}
