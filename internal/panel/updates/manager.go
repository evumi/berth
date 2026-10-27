// Package updates keeps the panel and its agents up to date (ARCHITECTURE §19): it learns about
// new versions from npm (@evumi/berth-config moves with the panel), downloads them from the
// GitHub release with an explicit token or the platform team's App, verifies the minisign signature and every checksum,
// backs up the database, swaps the panel binary, restarts, and then rolls the agents.
package updates

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/selfupdate"
)

// Settings are the admin's update settings, one row in the database. The token is sealed
// with the master key; only its last 4 characters are ever shown.
type Settings struct {
	AutoUpgrade       bool
	WindowStart       string // HH:MM UTC
	WindowEnd         string
	Prerelease        bool
	TokenCipher       []byte
	TokenNonce        []byte
	TokenLast4        string
	AppInstallationID int64
	AppRepoID         int64
}

// Default window: 03:00–05:00 UTC.
const (
	DefaultWindowStart = "03:00"
	DefaultWindowEnd   = "05:00"
)

// SettingsStore persists Settings (*sqlite.DB). A missing row reads as the defaults.
type SettingsStore interface {
	UpdateSettings(ctx context.Context) (Settings, error)
	SaveUpdateSettings(ctx context.Context, s Settings) error
}

// Sealer encrypts the token with the master key (secrets.Box.SealCertKey under a fixed id).
type Sealer interface {
	Seal(plain []byte) (cipherText, nonce []byte, err error)
	Open(cipherText, nonce []byte) ([]byte, error)
}

// DBBackuper writes a consistent copy of the live database (VACUUM INTO).
type DBBackuper interface {
	VacuumInto(ctx context.Context, path string) error
}

// NodeLister lists the nodes (store.System()).
type NodeLister interface {
	ListNodes(ctx context.Context) ([]core.Node, error)
}

// AgentSender sends commands to connected agents (agentsrv.Registry).
type AgentSender interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	Connected(nodeID string) bool
}

// RouteConfirmer pushes a node's routes and fails unless its Traefik confirms them
// (routing.Refresher.RefreshNode).
type RouteConfirmer interface {
	RefreshNode(ctx context.Context, nodeID string) error
}

// Config configures the Manager.
type Config struct {
	Version   string // the running panel's version
	DataDir   string
	DBPath    string
	Repo      string // owner/name of the release repository
	NPMURL    string
	GitHubAPI string
	Package   string
	// EnvToken is the token from BERTH_UPDATE_GITHUB_TOKEN or --update-github-token-file; a
	// token saved in the settings takes precedence.
	EnvToken string
	// AgentBinDir is where /downloads/ serves agents from (--agent-binaries, else
	// <data dir>/agent-binaries); upgrades install the new agents there.
	AgentBinDir string
	// PanelURL is the panel's public URL; agents download from <PanelURL>/downloads/.
	PanelURL  func() string
	PublicKey string // minisign key (default ReleasePublicKey)
	Arch      string // default runtime.GOARCH
	Log       *slog.Logger
	HTTP      *http.Client

	CheckInterval time.Duration // default 6 h
	FirstCheck    time.Duration // delay of the first check after start (default 30 s)
	BatchSize     int           // workers updated at once (default 3)
	// ReconnectTimeout bounds the wait for an updated agent to come back (default 3 min).
	ReconnectTimeout time.Duration
	Now              func() time.Time
	// Executable returns the panel binary to replace (default selfupdate.Executable).
	Executable func() (string, error)
	// BinaryVersion runs `<bin> --version` (default selfupdate.BinaryVersion).
	BinaryVersion func(ctx context.Context, bin string) (string, error)
}

// Deps are the Manager's collaborators.
type Deps struct {
	App    AppCredentials
	Store  SettingsStore
	Sealer Sealer
	DB     DBBackuper
	Nodes  NodeLister
	Agents AgentSender
	Routes RouteConfirmer // nil: ingress nodes are not confirmed
	Guard  *Guard
	// Audit records an action in the platform org's audit log (actor "" = the panel itself).
	Audit func(ctx context.Context, actor, action, target string, meta map[string]any)
	// Restart asks the panel to shut down cleanly and restart into the new binary.
	Restart func()
}

// Error is a request the manager refuses; the API maps Kind (core.ErrConflict, core.ErrInvalid).
type Error struct {
	Kind  error
	Field string
	Msg   string
}

func (e *Error) Error() string { return e.Msg }
func (e *Error) Unwrap() error { return e.Kind }

func conflict(msg string) error       { return &Error{Kind: core.ErrConflict, Msg: msg} }
func invalid(field, msg string) error { return &Error{Kind: core.ErrInvalid, Field: field, Msg: msg} }

// Upgrade steps.
const (
	StepIdle       = "idle"
	StepDownload   = "downloading"
	StepVerify     = "verifying"
	StepBackup     = "backing_up"
	StepInstall    = "installing"
	StepRestart    = "restarting"
	StepAgents     = "agents"
	StepDone       = "done"
	StepFailed     = "failed"
	tokenSealingID = "system:update-github-token"
)

// TokenSealingID is the id the token is sealed under (the AAD of secrets.Box.SealCertKey).
const TokenSealingID = tokenSealingID

// Status is GET /updates (docs/API.md "Updates").
type Status struct {
	Current     string         `json:"current"`
	Dev         bool           `json:"dev"`
	Latest      string         `json:"latest"`
	Available   bool           `json:"available"`
	Publishing  bool           `json:"publishing"`
	Signed      bool           `json:"signed"`
	Notes       string         `json:"notes"`
	ReleaseURL  string         `json:"release_url"`
	PublishedAt time.Time      `json:"published_at"`
	CheckedAt   time.Time      `json:"checked_at"`
	NextCheckAt time.Time      `json:"next_check_at"`
	Error       string         `json:"error"`
	ErrorCode   string         `json:"error_code"`
	Settings    StatusSettings `json:"settings"`
	Restart     string         `json:"restart"`
	Upgrade     UpgradeStatus  `json:"upgrade"`
	LastResult  *Result        `json:"last_result"`
	Nodes       []NodeStatus   `json:"nodes"`
}

// StatusSettings never carries the token itself.
type StatusSettings struct {
	Repo                      string `json:"repo"`
	AutoUpgrade               bool   `json:"auto_upgrade"`
	WindowStart               string `json:"window_start"`
	WindowEnd                 string `json:"window_end"`
	Prerelease                bool   `json:"prerelease"`
	TokenSet                  bool   `json:"token_set"`
	TokenLast4                string `json:"token_last4"`
	TokenSource               string `json:"token_source"`
	AppInstallationID         int64  `json:"app_installation_id"`
	AppRepoID                 int64  `json:"app_repo_id"`
	AppSelectedInstallationID int64  `json:"app_selected_installation_id"`
	AppAccount                string `json:"app_account"`
}

// UpgradeStatus is the running or last upgrade or agent rollout of this process.
type UpgradeStatus struct {
	State      string            `json:"state"`
	Target     string            `json:"target"`
	Error      string            `json:"error"`
	StartedAt  time.Time         `json:"started_at"`
	FinishedAt time.Time         `json:"finished_at"`
	Agents     AgentsStatus      `json:"agents"`
	Download   *DownloadProgress `json:"download,omitempty"`
}

// AgentsStatus counts the agent rollout.
type AgentsStatus struct {
	Total  int    `json:"total"`
	Done   int    `json:"done"`
	Failed int    `json:"failed"`
	Node   string `json:"node,omitempty"`
}

// Node update states.
const (
	NodeCurrent  = "current"
	NodePending  = "pending"
	NodeUpdating = "updating"
	NodeFailed   = "failed"
	NodeManual   = "manual"
	NodeOffline  = "offline"
)

// NodeStatus is one node in the status.
type NodeStatus struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Ingress       bool   `json:"ingress"`
	Status        string `json:"status"`
	Version       string `json:"version"`
	Update        string `json:"update"`
	Error         string `json:"error,omitempty"`
	ManualCommand string `json:"manual_command,omitempty"`
}

type nodeCap struct {
	arch       string
	selfUpdate bool
}

type checkState struct {
	latest      string
	available   bool
	publishing  bool
	signed      bool
	release     *Release
	checkedAt   time.Time
	nextCheck   time.Time
	err         *CheckError
	failures    int
	lastAttempt time.Time
}

// Manager runs the checks, the upgrade and the agent rollout.
type Manager struct {
	cfg    Config
	d      Deps
	client *Client

	mu                sync.Mutex
	check             checkState
	up                UpgradeStatus
	busy              bool
	caps              map[string]nodeCap
	nodeState         map[string]string // per-node rollout state (updating, failed)
	nodeErr           map[string]string
	started           time.Time
	checking          chan struct{} // closed when the running check ends; nil when none runs
	kick              chan struct{}
	ctx               context.Context
	appUsed           AppInstallation
	credentialVersion uint64
}

// New builds a Manager.
func New(cfg Config, d Deps) *Manager {
	if cfg.Repo == "" {
		cfg.Repo = DefaultRepo
	}
	if cfg.NPMURL == "" {
		cfg.NPMURL = DefaultNPMURL
	}
	if cfg.GitHubAPI == "" {
		cfg.GitHubAPI = DefaultGitHubAPI
	}
	if cfg.Package == "" {
		cfg.Package = DefaultPackage
	}
	if cfg.PublicKey == "" {
		cfg.PublicKey = ReleasePublicKey
	}
	if cfg.Arch == "" {
		cfg.Arch = runtime.GOARCH
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.HTTP == nil {
		cfg.HTTP = NewHTTPClient(30 * time.Minute)
	}
	if cfg.CheckInterval <= 0 {
		cfg.CheckInterval = 6 * time.Hour
	}
	if cfg.FirstCheck <= 0 {
		cfg.FirstCheck = 30 * time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 3
	}
	if cfg.ReconnectTimeout <= 0 {
		cfg.ReconnectTimeout = 3 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.PanelURL == nil {
		cfg.PanelURL = func() string { return "" }
	}
	if cfg.Executable == nil {
		cfg.Executable = selfupdate.Executable
	}
	if cfg.BinaryVersion == nil {
		cfg.BinaryVersion = func(ctx context.Context, bin string) (string, error) {
			return selfupdate.BinaryVersion(ctx, bin, "--version")
		}
	}
	if d.Audit == nil {
		d.Audit = func(context.Context, string, string, string, map[string]any) {}
	}
	if d.Restart == nil {
		d.Restart = func() {}
	}
	m := &Manager{
		cfg: cfg, d: d,
		client: &Client{HTTP: cfg.HTTP, NPMURL: cfg.NPMURL, GitHubAPI: cfg.GitHubAPI, Repo: cfg.Repo,
			Package: cfg.Package, UserAgent: "berth-panel/" + cfg.Version},
		up:        UpgradeStatus{State: StepIdle},
		caps:      map[string]nodeCap{},
		nodeState: map[string]string{},
		nodeErr:   map[string]string{},
		kick:      make(chan struct{}, 1),
		started:   cfg.Now(),
		ctx:       context.Background(),
	}
	m.client.Credential = m.requestCredential
	return m
}

func (m *Manager) now() time.Time { return m.cfg.Now().UTC() }

// Run checks for updates on schedule, runs automatic upgrades in the window and, after an
// upgrade that asked for it, rolls the agents once the new panel is healthy.
func (m *Manager) Run(ctx context.Context) error {
	m.mu.Lock()
	m.ctx = ctx
	m.check.nextCheck = m.now().Add(m.cfg.FirstCheck)
	m.mu.Unlock()
	if m.d.Guard != nil {
		go func() {
			if !m.d.Guard.WaitHealthy(ctx) {
				return
			}
			// Agents reconnect within seconds of the panel restart; give them a moment.
			select {
			case <-ctx.Done():
				return
			case <-time.After(20 * time.Second):
			}
			if err := m.StartAgents(ctx, nil, ""); err != nil {
				m.cfg.Log.Warn("update: agent rollout after the panel upgrade", "err", err)
			}
		}()
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	first := time.NewTimer(m.cfg.FirstCheck)
	defer first.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-first.C:
		case <-t.C:
		case <-m.kick:
		}
		m.mu.Lock()
		due := !m.now().Before(m.check.nextCheck)
		m.mu.Unlock()
		if due {
			m.runCheck(ctx)
		}
		m.maybeAuto(ctx)
	}
}

// ---------- checking ----------

// Check runs a check now (at most one per 30 s; earlier calls get the cached status).
func (m *Manager) Check(ctx context.Context) Status {
	for ctx.Err() == nil {
		m.mu.Lock()
		ch := m.checking
		recent := !m.check.lastAttempt.IsZero() && m.now().Sub(m.check.checkedAt) < 30*time.Second
		m.mu.Unlock()
		if ch != nil {
			// A token save can trigger a background check just before this request.
			// Wait for its result instead of returning the old authentication error.
			select {
			case <-ch:
			case <-ctx.Done():
			}
		} else if recent {
			break
		} else {
			m.runCheck(ctx)
		}
		// Recheck both the running request and its completion time: settings may
		// have invalidated it and started a replacement while we were waiting.
	}
	return m.Status(ctx)
}

func (m *Manager) runCheck(ctx context.Context) {
	m.mu.Lock()
	if ch := m.checking; ch != nil {
		m.mu.Unlock()
		select { // a check is already running: wait for its result
		case <-ch:
		case <-ctx.Done():
		}
		return
	}
	ch := make(chan struct{})
	m.checking = ch
	m.check.lastAttempt = m.now()
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.checking = nil
		m.mu.Unlock()
		close(ch)
	}()

	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	st, err := m.settings(cctx)
	if err != nil {
		m.cfg.Log.Warn("update: read settings", "err", err)
	}
	res, cerr := m.fetch(cctx, st)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.check.lastAttempt.IsZero() {
		// Settings changed during the request. Leave the fresh check scheduled and
		// do not overwrite its state with a response using the old token/channel.
		return
	}
	now := m.now()
	m.check.checkedAt = now
	if res.latest != "" {
		m.check.latest = res.latest
	}
	m.check.available, m.check.publishing = res.available, res.publishing
	m.check.signed, m.check.release = res.signed, res.release
	if cerr != nil {
		m.check.failures++
		var ce *CheckError
		if !errors.As(cerr, &ce) {
			ce = &CheckError{Code: CodeNetwork, Msg: cerr.Error()}
		}
		m.check.err = ce
		backoff := 15 * time.Minute << min(m.check.failures-1, 5)
		m.check.nextCheck = now.Add(min(backoff, m.cfg.CheckInterval))
		m.cfg.Log.Warn("update check failed", "code", ce.Code, "err", ce.Msg, "next", m.check.nextCheck)
		return
	}
	m.check.err = nil
	m.check.failures = 0
	m.check.nextCheck = now.Add(m.cfg.CheckInterval)
	if res.publishing {
		m.check.nextCheck = now.Add(min(15*time.Minute, m.cfg.CheckInterval))
	}
	if res.available {
		m.cfg.Log.Info("update available", "current", m.cfg.Version, "latest", res.latest, "signed", res.signed)
	}
}

type fetchResult struct {
	latest     string
	available  bool
	publishing bool
	signed     bool
	release    *Release
}

// fetch asks npm for the newest version and, only when it is newer than the running one, GitHub
// for its release. No GitHub credentials are needed when the current version is up to date.
func (m *Manager) fetch(ctx context.Context, st Settings) (fetchResult, error) {
	latest, next, err := m.client.NPMVersions(ctx)
	if err != nil {
		return fetchResult{}, err
	}
	cand := latest
	if st.Prerelease && next != "" && (cand == "" || selfupdate.Newer(next, cand)) {
		cand = next
	}
	v, ok := selfupdate.Parse(cand)
	if !ok {
		return fetchResult{}, &CheckError{Code: CodeNotFound, Msg: "npm registry: no usable version of " + m.cfg.Package}
	}
	if v.Prerelease() && !st.Prerelease {
		return fetchResult{}, &CheckError{Code: CodeNotFound, Msg: "npm registry: the latest tag is a prerelease"}
	}
	tag := v.String()
	res := fetchResult{latest: tag}
	if !selfupdate.Newer(tag, m.cfg.Version) {
		return res, nil
	}
	tok, _ := m.token(st)
	rel, err := m.client.Release(ctx, tok, tag)
	if errors.Is(err, ErrPublishing) {
		res.publishing = true
		return res, nil
	}
	if err != nil {
		// Version discovery is public. Keep the discovered version visible even
		// when private release metadata cannot be read, without offering install.
		return res, err
	}
	if len(missingAssets(rel, m.cfg.Arch)) > 0 {
		res.publishing = true
		return res, nil
	}
	res.available, res.release = true, rel
	_, res.signed = rel.Assets[SigAsset]
	return res, nil
}

// ---------- settings and token ----------

func (m *Manager) settings(ctx context.Context) (Settings, error) {
	st, err := m.d.Store.UpdateSettings(ctx)
	if st.WindowStart == "" {
		st.WindowStart = DefaultWindowStart
	}
	if st.WindowEnd == "" {
		st.WindowEnd = DefaultWindowEnd
	}
	return st, err
}

// token returns the token to use and where it came from ("settings", "env", "").
func (m *Manager) token(st Settings) (string, string) {
	if len(st.TokenCipher) > 0 {
		if m.d.Sealer != nil {
			b, err := m.d.Sealer.Open(st.TokenCipher, st.TokenNonce)
			if err == nil && len(b) > 0 {
				return string(b), "settings"
			}
		}
		m.cfg.Log.Error("update: the stored GitHub token does not decrypt")
		return "", "settings" // never silently borrow another credential on failure
	}
	if m.cfg.EnvToken != "" {
		return m.cfg.EnvToken, "env"
	}
	return "", ""
}

// SettingsPatch is PATCH /updates/settings.
type SettingsPatch struct {
	AutoUpgrade       *bool   `json:"auto_upgrade"`
	WindowStart       *string `json:"window_start"`
	WindowEnd         *string `json:"window_end"`
	Prerelease        *bool   `json:"prerelease"`
	AppInstallationID *int64  `json:"app_installation_id"`
}

var hhmmRE = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// UpdateSettings applies a patch.
func (m *Manager) UpdateSettings(ctx context.Context, p SettingsPatch, actor string) (Status, error) {
	for f, v := range map[string]*string{"window_start": p.WindowStart, "window_end": p.WindowEnd} {
		if v != nil && !hhmmRE.MatchString(*v) {
			return Status{}, invalid(f, f+" must be HH:MM (UTC)")
		}
	}
	st, err := m.settings(ctx)
	if err != nil {
		return Status{}, err
	}
	meta := map[string]any{}
	prereleaseChanged := false
	if p.AppInstallationID != nil {
		if *p.AppInstallationID < 0 {
			return Status{}, invalid("app_installation_id", "installation id must not be negative")
		}
		st.AppInstallationID, st.AppRepoID = *p.AppInstallationID, 0
		if st.AppInstallationID > 0 {
			if m.d.App == nil {
				return Status{}, invalid("app_installation_id", "GitHub App is not configured")
			}
			selected, _, err := m.d.App.Resolve(ctx, m.cfg.Repo, st.AppInstallationID, 0, false)
			if err != nil {
				return Status{}, invalid("app_installation_id", err.Error())
			}
			st.AppRepoID = selected.RepoID
		}
		meta["app_installation_id"] = st.AppInstallationID
	}
	if p.AutoUpgrade != nil {
		st.AutoUpgrade = *p.AutoUpgrade
		meta["auto_upgrade"] = st.AutoUpgrade
	}
	if p.WindowStart != nil {
		st.WindowStart = *p.WindowStart
		meta["window_start"] = st.WindowStart
	}
	if p.WindowEnd != nil {
		st.WindowEnd = *p.WindowEnd
		meta["window_end"] = st.WindowEnd
	}
	if p.Prerelease != nil {
		prereleaseChanged = st.Prerelease != *p.Prerelease
		st.Prerelease = *p.Prerelease
		meta["prerelease"] = st.Prerelease
	}
	if err := m.d.Store.SaveUpdateSettings(ctx, st); err != nil {
		return Status{}, err
	}
	m.d.Audit(ctx, actor, "update.settings", "updates", meta)
	if prereleaseChanged || p.AppInstallationID != nil {
		m.recheckSoon()
	}
	return m.Status(ctx), nil
}

var tokenRE = regexp.MustCompile(`^[A-Za-z0-9_]{20,255}$`)

// SetToken stores the GitHub token sealed with the master key.
func (m *Manager) SetToken(ctx context.Context, token, actor string) (Status, error) {
	token = strings.TrimSpace(token)
	if !tokenRE.MatchString(token) {
		return Status{}, invalid("token", "token must be a GitHub token (letters, digits and _, at least 20 characters)")
	}
	if m.d.Sealer == nil {
		return Status{}, errors.New("updates: no sealer")
	}
	c, n, err := m.d.Sealer.Seal([]byte(token))
	if err != nil {
		return Status{}, err
	}
	st, err := m.settings(ctx)
	if err != nil {
		return Status{}, err
	}
	st.TokenCipher, st.TokenNonce, st.TokenLast4 = c, n, token[len(token)-4:]
	if err := m.d.Store.SaveUpdateSettings(ctx, st); err != nil {
		return Status{}, err
	}
	m.d.Audit(ctx, actor, "update.token_set", "updates", map[string]any{"last4": st.TokenLast4})
	m.recheckSoon()
	return m.Status(ctx), nil
}

// ClearToken forgets the stored token.
func (m *Manager) ClearToken(ctx context.Context, actor string) (Status, error) {
	st, err := m.settings(ctx)
	if err != nil {
		return Status{}, err
	}
	st.TokenCipher, st.TokenNonce, st.TokenLast4 = nil, nil, ""
	if err := m.d.Store.SaveUpdateSettings(ctx, st); err != nil {
		return Status{}, err
	}
	m.d.Audit(ctx, actor, "update.token_cleared", "updates", nil)
	m.recheckSoon()
	return m.Status(ctx), nil
}

// recheckSoon makes the next loop pass check (a new token or channel deserves a fresh look).
func (m *Manager) recheckSoon() {
	m.mu.Lock()
	m.credentialVersion++
	m.check.nextCheck = m.now()
	m.check.lastAttempt = time.Time{}
	m.appUsed = AppInstallation{}
	m.mu.Unlock()
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// ---------- status ----------

// Status assembles GET /updates.
func (m *Manager) Status(ctx context.Context) Status {
	st, err := m.settings(ctx)
	if err != nil {
		m.cfg.Log.Warn("update: read settings", "err", err)
	}
	_, src := m.token(st)
	s := Status{
		Current: m.cfg.Version,
		Dev:     !selfupdate.IsRelease(m.cfg.Version),
		Settings: StatusSettings{
			Repo: m.cfg.Repo, AutoUpgrade: st.AutoUpgrade, WindowStart: st.WindowStart, WindowEnd: st.WindowEnd,
			Prerelease: st.Prerelease, TokenSet: src != "", TokenSource: src,
			AppInstallationID: st.AppInstallationID, AppRepoID: st.AppRepoID,
		},
		Restart:    "exec",
		LastResult: LastResult(m.cfg.DataDir),
		Nodes:      []NodeStatus{},
	}
	if src == "settings" {
		s.Settings.TokenLast4 = st.TokenLast4
	}
	if selfupdate.Supervised() {
		s.Restart = "systemd"
	}
	m.mu.Lock()
	c := m.check
	if src == "" && m.appUsed.InstallationID != 0 {
		s.Settings.TokenSource, s.Settings.TokenSet = "app", true
		s.Settings.AppSelectedInstallationID, s.Settings.AppAccount = m.appUsed.InstallationID, m.appUsed.Account
	}
	s.Upgrade = m.up
	nodeState := maps(m.nodeState)
	nodeErr := maps(m.nodeErr)
	caps := make(map[string]nodeCap, len(m.caps))
	for k, v := range m.caps {
		caps[k] = v
	}
	m.mu.Unlock()
	s.Latest, s.Publishing, s.Signed = c.latest, c.publishing, c.signed
	s.Available = c.available && !s.Dev && selfupdate.Newer(c.latest, m.cfg.Version)
	s.CheckedAt, s.NextCheckAt = c.checkedAt, c.nextCheck
	if c.err != nil {
		s.Error, s.ErrorCode = c.err.Msg, c.err.Code
	}
	if c.release != nil && s.Available {
		s.Notes, s.ReleaseURL, s.PublishedAt = c.release.Body, c.release.HTMLURL, c.release.PublishedAt
	}
	nodes, err := m.d.Nodes.ListNodes(ctx)
	if err != nil {
		m.cfg.Log.Warn("update: list nodes", "err", err)
	}
	for _, n := range nodes {
		ns := NodeStatus{ID: n.ID, Name: n.Name, Ingress: n.Ingress, Status: string(n.Status), Version: n.Version}
		cp, known := caps[n.ID]
		online := m.d.Agents != nil && m.d.Agents.Connected(n.ID)
		switch {
		case nodeState[n.ID] == NodeUpdating:
			ns.Update = NodeUpdating
		case n.Version == m.cfg.Version:
			ns.Update = NodeCurrent
		case nodeState[n.ID] == NodeFailed:
			ns.Update, ns.Error = NodeFailed, nodeErr[n.ID]
		case !online:
			ns.Update = NodeOffline
		case known && !cp.selfUpdate, !known:
			ns.Update = NodeManual
			ns.ManualCommand = m.manualCommand(cp.arch)
		default:
			ns.Update = NodePending
		}
		s.Nodes = append(s.Nodes, ns)
	}
	return s
}

func maps(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// manualCommand is the one line an operator runs on a node whose agent cannot update itself.
func (m *Manager) manualCommand(arch string) string {
	base := strings.TrimRight(m.cfg.PanelURL(), "/") + "/downloads/berth-agent-linux-"
	a := `$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')`
	if arch == "amd64" || arch == "arm64" {
		a = arch
	}
	return "curl -fsSL " + base + a + " -o /tmp/berth-agent && sudo install -m 0755 /tmp/berth-agent /usr/local/bin/berth-agent && sudo systemctl restart berth-agent"
}

// OnHello records what an agent can do; with automatic upgrades on, an agent that comes back
// behind the panel (it was offline during the rollout) is updated right away.
func (m *Manager) OnHello(n core.Node, h *agentpb.Hello) {
	m.mu.Lock()
	m.caps[n.ID] = nodeCap{arch: h.GetArch(), selfUpdate: h.GetSelfUpdate()}
	if m.nodeState[n.ID] == NodeFailed && h.GetVersion() == m.cfg.Version {
		delete(m.nodeState, n.ID)
		delete(m.nodeErr, n.ID)
	}
	settled := m.now().Sub(m.started) > 2*time.Minute && !m.busy
	ctx := m.ctx
	m.mu.Unlock()
	if !settled || !h.GetSelfUpdate() || !selfupdate.Newer(m.cfg.Version, h.GetVersion()) {
		return
	}
	st, err := m.settings(ctx)
	if err != nil || !st.AutoUpgrade {
		return
	}
	go func() {
		// Hello is handled before the node counts as connected; let the registration finish.
		time.Sleep(2 * time.Second)
		if err := m.StartAgents(ctx, []string{n.ID}, ""); err != nil {
			m.cfg.Log.Warn("update: update a reconnected agent", "node", n.ID, "err", err)
		}
	}()
}

// ---------- automatic upgrades ----------

// InWindow reports whether t (UTC) is in [start, end); equal bounds mean all day, and a window
// may wrap past midnight (22:00–02:00).
func InWindow(t time.Time, start, end string) bool {
	s, ok1 := minutes(start)
	e, ok2 := minutes(end)
	if !ok1 || !ok2 {
		return false
	}
	t = t.UTC()
	x := t.Hour()*60 + t.Minute()
	switch {
	case s == e:
		return true
	case s < e:
		return x >= s && x < e
	}
	return x >= s || x < e
}

func minutes(hhmm string) (int, bool) {
	if !hhmmRE.MatchString(hhmm) {
		return 0, false
	}
	return int(hhmm[0]-'0')*600 + int(hhmm[1]-'0')*60 + int(hhmm[3]-'0')*10 + int(hhmm[4]-'0'), true
}

func (m *Manager) maybeAuto(ctx context.Context) {
	st, err := m.settings(ctx)
	if err != nil || !st.AutoUpgrade || !InWindow(m.now(), st.WindowStart, st.WindowEnd) {
		return
	}
	m.mu.Lock()
	c := m.check
	busy := m.busy
	m.mu.Unlock()
	if busy || !c.available || !c.signed || !selfupdate.Newer(c.latest, m.cfg.Version) {
		return // unsigned releases are never installed without an admin
	}
	// A version that already failed and rolled back is not retried automatically.
	if r := LastResult(m.cfg.DataDir); r != nil && r.To == c.latest && !r.OK {
		return
	}
	if err := m.StartUpgrade(ctx, c.latest, false, ""); err != nil {
		m.cfg.Log.Warn("update: automatic upgrade", "version", c.latest, "err", err)
	}
}

// ---------- panel upgrade ----------

// StartUpgrade validates the request and runs the upgrade in the background.
func (m *Manager) StartUpgrade(ctx context.Context, version string, allowUnsigned bool, actor string) error {
	m.mu.Lock()
	c := m.check
	if m.busy {
		m.mu.Unlock()
		return conflict("an upgrade or agent rollout is already running")
	}
	if !c.available || c.release == nil || c.latest != version || !selfupdate.Newer(version, m.cfg.Version) {
		m.mu.Unlock()
		return conflict("version " + version + " is not the available update")
	}
	if !c.signed && !allowUnsigned {
		m.mu.Unlock()
		return invalid("allow_unsigned", "this release is not signed; confirm installing an unsigned version")
	}
	m.mu.Unlock()
	exe, err := m.cfg.Executable()
	if err != nil {
		return fmt.Errorf("locate the panel binary: %w", err)
	}
	if err := selfupdate.CheckWritable(exe); err != nil {
		return invalid("", fmt.Sprintf("cannot replace the panel binary %s: %v. Run the panel as the user that owns it (the systemd unit in the README) or upgrade by hand", exe, err))
	}
	if _, err := m.requestCredential(ctx, false); err != nil {
		return invalid("token", err.Error())
	}
	m.mu.Lock()
	if m.busy {
		m.mu.Unlock()
		return conflict("an upgrade or agent rollout is already running")
	}
	m.busy = true
	m.up = UpgradeStatus{State: StepDownload, Target: version, StartedAt: m.now()}
	runCtx := m.ctx
	m.mu.Unlock()
	m.d.Audit(ctx, actor, "update.started", "panel", map[string]any{"from": m.cfg.Version, "to": version,
		"signed": c.signed, "automatic": actor == ""})
	go m.runUpgrade(runCtx, c.release, "", exe, allowUnsigned)
	return nil
}

func (m *Manager) step(s string) {
	m.mu.Lock()
	m.up.State = s
	m.mu.Unlock()
}

func (m *Manager) fail(err error) {
	m.mu.Lock()
	m.up.State, m.up.Error, m.up.FinishedAt = StepFailed, err.Error(), m.now()
	m.busy = false
	m.mu.Unlock()
	m.cfg.Log.Error("update failed", "err", err)
}

func (m *Manager) downloadProgress(p DownloadProgress) {
	m.mu.Lock()
	// Replace the snapshot; Status can safely retain the previous immutable value.
	m.up.Download = &p
	m.mu.Unlock()
}

func (m *Manager) runUpgrade(ctx context.Context, rel *Release, tok, exe string, allowUnsigned bool) {
	staged, err := stage(ctx, m.client, stageOptions{
		Release: rel, Token: tok, Arch: m.cfg.Arch, DataDir: m.cfg.DataDir, PublicKey: m.cfg.PublicKey,
		AllowUnsigned: allowUnsigned, Step: m.step, Progress: m.downloadProgress, Version: m.cfg.BinaryVersion,
	})
	if err != nil {
		m.fail(err)
		return
	}
	cleanup := func() { _ = os.RemoveAll(staged.Dir) }

	m.step(StepBackup)
	backup, err := m.backupDB(ctx, rel.Tag)
	if err != nil {
		cleanup()
		m.fail(fmt.Errorf("database backup: %w", err))
		return
	}

	m.step(StepInstall)
	p := &Pending{From: m.cfg.Version, To: rel.Tag, Exe: exe, DBPath: m.cfg.DBPath, DBBackup: backup,
		Agents: true, StartedAt: m.now(), State: stateSwapped}
	if m.cfg.AgentBinDir != "" {
		prev, err := m.installAgents(staged)
		if err != nil {
			cleanup()
			m.fail(fmt.Errorf("install agent binaries: %w", err))
			return
		}
		p.AgentDir, p.AgentPrev = m.cfg.AgentBinDir, prev
	}
	src, err := os.Open(staged.Panel)
	if err != nil {
		restoreAgents(p, m.cfg.Log)
		cleanup()
		m.fail(err)
		return
	}
	newPath, err := selfupdate.WriteFileSync(filepath.Dir(exe), "."+filepath.Base(exe)+".new-*", src, 0o755, maxBinary, "")
	src.Close()
	cleanup()
	if err != nil {
		restoreAgents(p, m.cfg.Log)
		m.fail(fmt.Errorf("write the new panel binary next to %s: %w", exe, err))
		return
	}
	// pending.json first: whatever happens after the rename, the next start knows.
	if err := writeJSON(pendingPath(m.cfg.DataDir), p); err != nil {
		os.Remove(newPath)
		restoreAgents(p, m.cfg.Log)
		m.fail(err)
		return
	}
	if err := selfupdate.Swap(exe, newPath); err != nil {
		os.Remove(newPath)
		_ = removeIfExists(pendingPath(m.cfg.DataDir))
		restoreAgents(p, m.cfg.Log)
		m.fail(err)
		return
	}
	m.step(StepRestart)
	m.cfg.Log.Info("update: panel binary replaced; restarting", "from", p.From, "to", p.To, "backup", backup)
	m.d.Restart()
}

// backupDB writes <data dir>/backups/pre-<tag>-<ts>.db and keeps the newest 3 such backups.
func (m *Manager) backupDB(ctx context.Context, tag string) (string, error) {
	dir := filepath.Join(m.cfg.DataDir, "backups")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "pre-"+tag+"-"+m.now().Format("20060102T150405Z")+".db")
	if err := m.d.DB.VacuumInto(ctx, path); err != nil {
		return "", err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", err
	}
	pruneBackups(dir, 3)
	return path, nil
}

func pruneBackups(dir string, keep int) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type b struct {
		name string
		mod  time.Time
	}
	var bs []b
	for _, e := range ents {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), "pre-") || !strings.HasSuffix(e.Name(), ".db") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		bs = append(bs, b{e.Name(), info.ModTime()})
	}
	sort.Slice(bs, func(i, j int) bool { return bs[i].mod.After(bs[j].mod) })
	for i := keep; i < len(bs); i++ {
		_ = os.Remove(filepath.Join(dir, bs[i].name))
	}
}

// installAgents copies the release's agents into AgentBinDir, keeping the ones they replace
// (returned directory) for a rollback.
func (m *Manager) installAgents(st *Staged) (string, error) {
	dir := m.cfg.AgentBinDir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	prev := filepath.Join(updatesDir(m.cfg.DataDir), "agents-prev")
	_ = os.RemoveAll(prev)
	if err := os.MkdirAll(prev, 0o700); err != nil {
		return "", err
	}
	for _, a := range Archs {
		cur := filepath.Join(dir, AgentBinary(a))
		if _, err := os.Stat(cur); err == nil {
			if err := selfupdate.CopyFileAtomic(cur, filepath.Join(prev, AgentBinary(a)), 0o755); err != nil {
				return "", err
			}
		}
	}
	for _, a := range Archs {
		if err := selfupdate.CopyFileAtomic(st.Agents[a], filepath.Join(dir, AgentBinary(a)), 0o755); err != nil {
			restoreAgents(&Pending{AgentDir: dir, AgentPrev: prev}, m.cfg.Log)
			return "", err
		}
	}
	return prev, nil
}
