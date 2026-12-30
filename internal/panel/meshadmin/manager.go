package meshadmin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/headscale"
	"github.com/evumi/berth/internal/panel/maintenance"
	"github.com/evumi/berth/internal/panel/mesh"
	"github.com/evumi/berth/internal/panel/store"
)

// System settings.
const (
	keyManaged   = "mesh_headscale"
	keyConfig    = "mesh_config"
	keyAPIKey    = "mesh_api_key"
	keyOperation = "mesh_operation"
)

// apiKeySealID is the master key's purpose for the stored API key.
const apiKeySealID = "system:headscale-api-key"

// Store is the part of store.SystemStore the manager uses.
type Store interface {
	SystemSetting(ctx context.Context, key string) ([]byte, error)
	PutSystemSetting(ctx context.Context, key string, value []byte) error
	DeleteSystemSetting(ctx context.Context, key string) error
	ListNodes(ctx context.Context) ([]core.Node, error)
}

// Metrics is where the nodes' memory is recorded (*telemetry.Store, not the panel's database).
type Metrics interface {
	LatestNodeMetrics(ctx context.Context, since time.Time) (map[string]store.NodeMetricPoint, error)
}

// Sealer encrypts with the master key (*secrets.Box).
type Sealer interface {
	SealCertKey(id string, plain []byte) (cipherText, nonce []byte, err error)
	OpenCertKey(id string, cipherText, nonce []byte) ([]byte, error)
}

// Agents reaches the control node's agent (*agentsrv.Registry).
type Agents interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	Connected(nodeID string) bool
	// PanelHeadscale: the agent can manage Headscale (it knows the command and runs as root on
	// a systemd host). PanelMoveIn: the same for the older panel move.
	PanelHeadscale(nodeID string) bool
	PanelMoveIn(nodeID string) bool
}

// Mesh is the running mesh (*mesh.Manager); nil without one.
type Mesh interface {
	Client() *mesh.Client
	ControlIP() string
	Ready(nodeID string) bool
	Sync(ctx context.Context) error
	JoinError(nodeID string) string
}

// Certificates issues the mesh's certificate (*certs.Manager); nil: ACME is off.
type Certificates interface {
	MeshCertificate(ctx context.Context, host string) (certs.MeshCertificate, error)
	RetryMesh(host string)
}

// Config are the manager's collaborators and the panel's effective mesh settings.
type Config struct {
	Settings Settings // from Load
	// PrivateNetwork: nodes reach each other without a mesh.
	PrivateNetwork func(nodes []core.Node) bool
	Container      string
	// PublicHosts are the names whose TLS Headscale serves (--headscale-public-host,
	// --derp-host and the login server's).
	PublicHosts []string
	BaseDomain  string
	HTTPClient  *http.Client // the mesh client's

	Store         Store
	Metrics       Metrics
	Seal          Sealer
	Agents        Agents
	Mesh          Mesh
	Certs         Certificates
	IsControlNode func(core.Node) bool
	// ProgramSHA256 is the digest of the panel's program, which the agent runs as root.
	ProgramSHA256 func() (string, error)
	Maintenance   *maintenance.Lock
	// PanelMoving reports a panel move that is prepared or under way.
	PanelMoving func(ctx context.Context) bool
	// Window reports whether the platform's update window is open: a renewed certificate
	// restarts Headscale in it.
	Window func(ctx context.Context) bool
	// Resolve asks public DNS (nil, nil: no such name).
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	// DNSManaged reports whether the platform's DNS provider covers the host; EnsureDNS makes
	// its A record point at ip.
	DNSManaged func(ctx context.Context, host string) bool
	EnsureDNS  func(ctx context.Context, host, ip string) error
	// Reserved is why a name cannot be the mesh's ("": it can): the panel or a service has it.
	Reserved func(ctx context.Context, host string) (string, error)
	Audit    func(ctx context.Context, actor, action, target string, meta map[string]any)
	// Restart asks the panel to shut down cleanly and start again (it reads its mesh settings
	// only then).
	Restart func()
	Log     *slog.Logger
	Now     func() time.Time
	// Poll is the pause between looks at a running operation (default 2 s), Tick the one
	// between checks (default 30 s).
	Poll, Tick time.Duration
	// TLSDial reads the certificate served for a name (tests). Default: a handshake.
	ReadCertificate func(ctx context.Context, host string) (Certificate, error)
}

// managedRecord says that Berth manages the Headscale, and which one that is.
type managedRecord struct {
	Container   string    `json:"container"`
	Fingerprint string    `json:"fingerprint"`
	PublicKey   string    `json:"public_key"`
	CertMode    string    `json:"cert_mode"`
	CertHost    string    `json:"cert_host,omitempty"`
	Installed   string    `json:"installed_cert,omitempty"` // SHA-256 of the certificate Berth put there last
	Overwritten bool      `json:"cert_overwritten,omitempty"`
	By          string    `json:"by"`
	At          time.Time `json:"at"`
}

// configRecord is a mesh set up from the page: with it the panel needs no mesh flags.
type configRecord struct {
	Domain string    `json:"domain"`
	Cert   string    `json:"cert"` // SHA-256 of the certificate Headscale serves, trusted by the panel
	At     time.Time `json:"at"`
}

type keyRecord struct {
	Cipher    []byte    `json:"cipher"`
	Nonce     []byte    `json:"nonce"`
	Prefix    string    `json:"prefix"`
	ExpiresAt time.Time `json:"expires_at"`
	// EnvHash is the environment's key when this one replaced it: a different one there is an
	// admin's later decision and wins.
	EnvHash string `json:"env_hash,omitempty"`
	// Replaced are the ids of earlier keys that are not ended yet.
	Replaced []string `json:"replaced,omitempty"`
}

// opRecord is the stored operation with what resuming it needs.
type opRecord struct {
	Operation
	Actor  string `json:"actor"`
	Domain string `json:"domain,omitempty"`
	// Began: the step with side effects on the machine was sent to the agent.
	SentAt *time.Time `json:"sent_at,omitempty"`
	Cancel bool       `json:"cancel,omitempty"`
	// CertMode is what the certificate operation switches to once it is done.
	CertMode string `json:"cert_mode,omitempty"`
	Cert     string `json:"cert,omitempty"` // the certificate being installed
	// Leftover: what a failed set-up installed is still on the machine, and is removed as soon
	// as that works. It holds the failure without the words about that.
	Leftover string `json:"leftover,omitempty"`
}

// Error is a request the manager refuses; the API maps Kind.
type Error struct {
	Kind   error
	Field  string
	Reason Reason
}

func (e *Error) Error() string { return e.Reason.Message }
func (e *Error) Unwrap() error { return e.Kind }

func refuse(r Reason) error { return &Error{Kind: core.ErrConflict, Reason: r} }

func why(code, message string, params ...string) Reason {
	r := Reason{Code: code, Message: message}
	for i := 0; i+1 < len(params); i += 2 {
		if r.Params == nil {
			r.Params = map[string]string{}
		}
		r.Params[params[i]] = params[i+1]
	}
	return r
}

// view is what the last checks found.
type view struct {
	health      string
	healthSince time.Time
	healthErr   string
	version     string
	online      int
	total       int
	hsNodes     []mesh.Node
	checkedAt   time.Time

	certs   map[string]Certificate
	certsAt time.Time

	key   APIKey
	keyID string
	keyAt time.Time

	desc     *headscale.Description
	descErr  *Reason // why the machine could not be looked at
	descAt   time.Time
	adopt    []Reason
	setup    *headscale.Setup
	setupErr *Reason
	setupAt  time.Time
}

// Manager is safe for concurrent use.
type Manager struct {
	cfg Config
	log *slog.Logger

	checkMu sync.Mutex // one round of checks at a time
	// saveMu is held from a change of op or managed until it is stored, so that what is stored
	// last is what was decided last. Taken before mu.
	saveMu sync.Mutex

	mu       sync.Mutex
	ctx      context.Context
	v        view
	managed  *managedRecord
	op       *opRecord
	release  func() // the maintenance lock while an operation runs
	settings Settings
	certTry  time.Time
	keyTry   time.Time
	wake     chan struct{}
}

// New loads what is stored. Run does the rest.
func New(ctx context.Context, cfg Config) (*Manager, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 2 * time.Second
	}
	if cfg.Tick <= 0 {
		cfg.Tick = 30 * time.Second
	}
	if cfg.ReadCertificate == nil {
		cfg.ReadCertificate = readCertificate
	}
	if cfg.Audit == nil {
		cfg.Audit = func(context.Context, string, string, string, map[string]any) {}
	}
	m := &Manager{cfg: cfg, log: cfg.Log, ctx: ctx, settings: cfg.Settings, wake: make(chan struct{}, 1)}
	m.v.health = HealthUnknown
	if err := load(ctx, cfg.Store, keyManaged, &m.managed); err != nil {
		return nil, err
	}
	if err := load(ctx, cfg.Store, keyOperation, &m.op); err != nil {
		return nil, err
	}
	if m.op != nil && m.op.State == OpRunning {
		// Before anything else of the panel can take it.
		release, err := cfg.Maintenance.Acquire(maintenance.Headscale)
		if err != nil {
			return nil, err
		}
		m.release = release
	}
	if cfg.Settings.KeySource == "database" {
		// Headscale tells the expiry only to a key it accepts.
		var rec *keyRecord
		if err := load(ctx, cfg.Store, keyAPIKey, &rec); err != nil {
			return nil, err
		}
		if rec != nil {
			m.v.key.Prefix = rec.Prefix
			if !rec.ExpiresAt.IsZero() {
				m.v.key.ExpiresAt = &rec.ExpiresAt
			}
		}
	}
	return m, nil
}

func load[T any](ctx context.Context, st Store, key string, into **T) error {
	raw, err := st.SystemSetting(ctx, key)
	if errors.Is(err, core.ErrNotFound) || (err == nil && len(raw) == 0) {
		*into = nil
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", key, err)
	}
	v := new(T)
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("read %s: %w", key, err)
	}
	*into = v
	return nil
}

func save(ctx context.Context, st Store, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return st.PutSystemSetting(ctx, key, raw)
}

func (m *Manager) now() time.Time { return m.cfg.Now().UTC() }

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "mop_" + hex.EncodeToString(b)
}

// Run checks the mesh, resumes an operation the panel's restart interrupted, renews the key
// and the certificate, and returns when ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.ctx = ctx
	resume := m.op != nil && m.op.State == OpRunning
	m.mu.Unlock()
	if resume {
		go m.drive(ctx)
	}
	t := time.NewTicker(m.cfg.Tick)
	defer t.Stop()
	for {
		m.check(ctx, false)
		m.maintain(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-m.wake:
		}
	}
}

func (m *Manager) kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Busy reports whether an operation is replacing or restarting Headscale: what the panel does
// with it on its own waits (mesh.Config.Paused). Waiting for a certificate does not count: it can
// take minutes and touches nothing.
func (m *Manager) Busy() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.op == nil || m.op.State != OpRunning {
		return false
	}
	return m.op.Kind != OpSetup && !(m.op.Kind == OpCertificate && m.op.Step == "issue")
}

// Version is Headscale's version as last seen ("": unknown), for the node installer.
func (m *Manager) Version() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.v.version
}

// MeshHosts are the names whose certificate Berth issues for Headscale (certs.Config).
func (m *Manager) MeshHosts() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	if r := m.managed; r != nil && r.CertMode == CertBerth && r.CertHost != "" {
		out = append(out, r.CertHost)
	}
	if o := m.op; o != nil && o.State == OpRunning && o.Domain != "" && (len(out) == 0 || out[0] != o.Domain) {
		if o.Kind == OpCertificate || (o.Kind == OpSetup && o.Step != "preflight" && o.Step != "dns") {
			out = append(out, o.Domain)
		}
	}
	return out
}

// RenewsCertificate reports whether Berth renews the certificate Headscale serves.
func (m *Manager) RenewsCertificate() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.managed != nil && m.managed.CertMode == CertBerth
}

// control is the panel's own machine as a node.
func (m *Manager) control(ctx context.Context) (*core.Node, []core.Node, error) {
	nodes, err := m.cfg.Store.ListNodes(ctx)
	if err != nil {
		return nil, nil, err
	}
	var found *core.Node
	for i, n := range nodes {
		if m.cfg.IsControlNode(n) && (found == nil || (m.cfg.Agents.Connected(n.ID) && !m.cfg.Agents.Connected(found.ID))) {
			found = &nodes[i]
		}
	}
	return found, nodes, nil
}

// agentReady is why the control node's agent cannot do anything with Headscale (nil: it can).
func (m *Manager) agentReady(n *core.Node) *Reason {
	var r Reason
	switch {
	case n == nil:
		r = why("no_control_node", "The panel's own machine is not a node of the platform, so no agent runs there.")
	case !m.cfg.Agents.Connected(n.ID):
		r = why("agent_offline", "The agent on the panel's machine is not connected.")
	case n.ContainerEngine == "podman":
		r = why("podman", "Headscale on Podman is not supported yet.")
	case m.cfg.Agents.PanelHeadscale(n.ID):
		return nil
	case m.cfg.Agents.PanelMoveIn(n.ID):
		r = why("agent_too_old", "The agent on the panel's machine is too old to manage Headscale; upgrade it.")
	default:
		r = why("agent_not_root", "The agent on the panel's machine does not run as root under systemd, or is too old.")
	}
	return &r
}

// unanswered: the command was sent, or may have been, and no answer came.
type unanswered struct{ error }

func (u unanswered) Unwrap() error { return u.error }

// refusal is the machine's answer that it did not do it.
type refusal string

func (r refusal) Error() string { return string(r) }

// waitAgent waits for the control node's agent to be connected: after a restart of the panel it
// takes a moment. Any other reason why it cannot help is the caller's to find.
func (m *Manager) waitAgent(ctx context.Context, stop func() bool) error {
	for deadline := m.now().Add(agentWait); ; {
		n, _, err := m.control(ctx)
		if err != nil {
			return err
		}
		if n == nil || m.cfg.Agents.Connected(n.ID) {
			return nil
		}
		if stop != nil && stop() {
			return errCancelled
		}
		if m.now().After(deadline) {
			return refuse(*m.agentReady(n))
		}
		if err := pause(ctx, m.cfg.Poll); err != nil {
			return err
		}
	}
}

// call runs "berth-panel headscale" on the panel's machine. An error that is neither unanswered
// nor a refusal means that nothing was sent.
func (m *Manager) call(ctx context.Context, op string, in *headscale.Input, timeout time.Duration, out any) error {
	n, _, err := m.control(ctx)
	if err != nil {
		return err
	}
	if r := m.agentReady(n); r != nil {
		return refuse(*r)
	}
	sum, err := m.cfg.ProgramSHA256()
	if err != nil {
		return fmt.Errorf("read the panel's program: %w", err)
	}
	cmd := &agentpb.PanelHeadscale{Op: op, Container: m.container(), BinarySha256: sum}
	if in != nil {
		if cmd.Input, err = json.Marshal(in); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := m.cfg.Agents.Send(ctx, n.ID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PanelHeadscale{PanelHeadscale: cmd}})
	if err != nil {
		return unanswered{err}
	}
	if !res.GetOk() {
		return refusal(res.GetError())
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(res.GetHeadscaleJson(), out)
}

func (m *Manager) container() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.managed != nil && m.managed.Container != "" {
		return m.managed.Container
	}
	if m.cfg.Container != "" {
		return m.cfg.Container
	}
	return core.HeadscaleContainer
}

func hashKey(plain string) string {
	if plain == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("berth-headscale-env-key\n" + plain))
	return hex.EncodeToString(sum[:])
}
