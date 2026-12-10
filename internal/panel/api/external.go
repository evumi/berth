package api

// Database connection info and external access (docs/API.md "Database connection and external
// access", ARCHITECTURE "Database external access"). The rules live in internal/panel/dbexternal;
// these handlers load everything through the org-scoped store, validate, store, and queue the
// redeploy (a published port can only change with a new container) or push a changed allowlist
// to the running node.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/dnscheck"
	"github.com/evumi/berth/internal/panel/placement"
	"github.com/evumi/berth/internal/panel/serviceaddress"
	"github.com/evumi/berth/internal/panel/store"
)

// External TLS issuers (store.ExternalAccess.TLSIssuer; docs/DNS-PROVIDERS-AND-DB-TLS.md §4.1).
// "" (legacy rows) means self-signed.
const (
	tlsIssuerSelfSigned = "self_signed"
	tlsIssuerPlatform   = "platform"
)

// hostSourcePlatform marks a host computed from the org slug and service DNS label under
// *.db.<base domain>, never from a node's address (externalConn.HostSource).
const hostSourcePlatform = "platform"

// ExternalAllowlists pushes a running database instance's allowlist to its node without a
// restart (*deploy.Orchestrator). closed: no source may connect (a port that is being turned
// off or moved, until the container without it replaces this one). Nil: allowlist changes
// redeploy the database instead.
type ExternalAllowlists interface {
	SetExternalAllowlist(ctx context.Context, orgID, instanceID string, hostPort, containerPort int, cidrs []string, closed bool) error
}

// ExternalListeners is implemented by an ExternalAllowlists whose agents may serve a database's
// external port in their dataplane, with no container publishing it (a replicated Redis in
// forwarder mode, ARCHITECTURE §11): SyncExternalListener pushes the saved setting to nodes now.
// handled is false when no dataplane serves the port (the container path applies).
type ExternalListeners interface {
	SyncExternalListener(ctx context.Context, orgID, serviceID string, nodes []string) (handled bool, err error)
}

// External access states (externalConn.State).
const (
	extStateDisabled = "disabled"
	extStateEnabled  = "enabled"
	// extStateClosing: a live container still publishes a port the setting no longer has (off,
	// or moved to another port). The port stays reserved on its node, closed to every source,
	// until a deployment without it has replaced the container.
	extStateClosing = "closing"
)

type internalConn struct {
	Ready            bool   `json:"ready"`
	Host             string `json:"host"`
	Port             int    `json:"port"`
	User             string `json:"user"`
	Database         string `json:"database"`
	PasswordVariable string `json:"password_variable"`
	URLTemplate      string `json:"url_template"`
	URLVariable      string `json:"url_variable"`
	// LinkVariables are every variable linked services receive (libSQL: URL and token).
	LinkVariables []string `json:"link_variables"`
}

type externalConn struct {
	TLS               bool       `json:"tls"`
	TLSSupported      bool       `json:"tls_supported"`
	TLSRequired       bool       `json:"tls_required"`
	TLSExpiresAt      *time.Time `json:"tls_expires_at"`
	Available         bool       `json:"available"`
	Enabled           bool       `json:"enabled"`
	RequestedPort     int        `json:"requested_port"`
	Port              int        `json:"port"`
	AllowCIDRs        []string   `json:"allow_cidrs"`
	OpenToAll         bool       `json:"open_to_all"`
	Host              string     `json:"host"`
	HostSource        string     `json:"host_source"`
	NodeID            string     `json:"node_id"`
	URLTemplate       string     `json:"url_template"`
	AllowlistEnforced *bool      `json:"allowlist_enforced"`
	// AllowlistError is a fixed message for AllowlistErrorCode, never the node's raw error
	// (iptables or Docker output is node-level detail; platform admins see it on GET /nodes).
	AllowlistError     string `json:"allowlist_error"`
	AllowlistErrorCode string `json:"allowlist_error_code"`
	State              string `json:"state"`
	// ClosingPorts are ports a live container of this database still publishes (closed).
	ClosingPorts []int `json:"closing_ports"`
	// LegacyPlaintextPorts are closing ports a container from before TLS-only access still
	// publishes in plaintext; the queued replacement closes them when its TLS proxy is live.
	// Until then the database stays reachable, in plaintext, rather than down.
	LegacyPlaintextPorts []int `json:"legacy_plaintext_ports"`
	// TLSHosts are the hosts the certificate covers (every worker, before placement).
	TLSHosts []string `json:"tls_hosts"`
	// TLSIssuer is "self_signed" (default) or "platform" (docs §4.1); always set, even while
	// external access is disabled, so the client can show the chosen certificate source.
	TLSIssuer string `json:"tls_issuer"`
	// PlatformCertificate is the shared *.db.<base domain> certificate's state (status and a
	// fixed reason code only; the request's raw error is for platform admins), so the client
	// can say why the platform issuer cannot be chosen before anything is saved.
	PlatformCertificate dbCertState `json:"platform_certificate"`
}

// allowlistReason maps an agent's raw allowlist error to a fixed code and message for tenants.
func allowlistReason(raw string) (code, msg string) {
	l := strings.ToLower(raw)
	switch {
	case raw == "":
		return "", ""
	case strings.Contains(l, "not run as root") || strings.Contains(l, "permission denied") || strings.Contains(l, "not permitted"):
		return "not_root", "The node's agent does not run as root, so it cannot program the firewall."
	case strings.Contains(l, "docker-user"):
		return "docker_iptables_off", "Docker on the node does not manage iptables, so the firewall rules cannot be attached."
	case strings.Contains(l, "ip6tables") || strings.Contains(l, "ipv6"):
		return "ipv6_failed", "The node could not program its IPv6 firewall rules."
	}
	return "firewall_failed", "The node could not program its firewall rules; a platform admin can see the details on the Nodes page."
}

// platformTLSURL applies the client parameters docs/DNS-PROVIDERS-AND-DB-TLS.md §4.5 names for
// the platform's publicly trusted certificate: no CA pinning is needed, only verification.
func platformTLSURL(kind, raw string) string {
	switch kind {
	case "postgres":
		return strings.Replace(raw, "sslmode=disable", "sslmode=verify-full", 1)
	case "mysql":
		return raw + "?tls=true"
	case "redis":
		return strings.Replace(raw, "redis://", "rediss://", 1)
	}
	return raw
}

// internalRanges are Berth's own address ranges: an allowlist that includes them lets other
// nodes and their containers in, not the user's clients.
var internalRanges = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}

// overlapsInternal reports whether an allowlist (not open to all) includes the mesh ranges or a
// node's backend address.
func (s *server) overlapsInternal(ctx context.Context, cidrs []string) bool {
	var backends []netip.Addr
	if ns, err := s.d.Store.System().ListNodes(ctx); err == nil {
		for _, n := range ns {
			if a, err := netip.ParseAddr(n.BackendIP); err == nil && !a.IsLoopback() && !a.IsUnspecified() {
				backends = append(backends, a.Unmap())
			}
		}
	}
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(c)
		if err != nil || p.Bits() == 0 {
			continue
		}
		if slices.ContainsFunc(internalRanges, p.Overlaps) {
			return true
		}
		if slices.ContainsFunc(backends, p.Contains) {
			return true
		}
	}
	return false
}

type connectionView struct {
	EnvironmentID string       `json:"environment_id"`
	Internal      internalConn `json:"internal"`
	External      externalConn `json:"external"`
}

type hint struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type externalAccessReq struct {
	Enabled    *bool     `json:"enabled"`
	Port       int       `json:"port"`
	AllowCIDRs *[]string `json:"allow_cidrs"` // absent keeps the saved list
	TLS        *bool     `json:"tls"`
	// TLSIssuer selects the certificate source: "self_signed" (default) or "platform" (docs
	// §4.1). Absent keeps the saved value.
	TLSIssuer *string `json:"tls_issuer"`
}

type redeployView struct {
	Queued       bool   `json:"queued"`
	DeploymentID string `json:"deployment_id,omitempty"`
}

type externalAccessResp struct {
	Connection       *connectionView `json:"connection"`
	Redeploy         redeployView    `json:"redeploy"`
	AllowlistApplied bool            `json:"allowlist_applied"`
	Warnings         []hint          `json:"warnings"`
}

// externalPolicy is the panel's reserved-port policy: the fixed list plus its own ports.
func (s *server) externalPolicy() dbexternal.Policy {
	p := dbexternal.Policy{Extra: append([]int(nil), s.d.ExternalReservedPorts...), Draining: s.d.ExternalDraining}
	if s.d.RegistryAddr != nil {
		if port := dbexternal.PortOf(s.d.RegistryAddr()); port > 0 {
			p.Extra = append(p.Extra, port)
		}
	}
	return p
}

func productionEnv(ctx context.Context, os store.OrgStore, projectID string) (*core.Environment, error) {
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction {
			return &envs[i], nil
		}
	}
	return nil, notFound("production environment")
}

// databaseInstance is the container the workbench runs its client in: the primary of a
// clustered database (reads and writes both go there), else the running instance.
func (s *server) databaseInstance(ctx context.Context, os store.OrgStore, svc *core.Service, envID string) (*core.Instance, error) {
	if svc.Source.DatabaseKind == "mongodb" {
		insts, err := os.ServiceInstances(ctx, svc.ID, envID)
		if err != nil {
			return nil, err
		}
		if s.d.DatabaseAgent == nil {
			return nil, unavailable("database election state")
		}
		var primary *core.Instance
		for i := range insts {
			in := &insts[i]
			if in.Member == databases.ProxyMember || in.State != core.InstanceHealthy || in.ContainerID == "" {
				continue
			}
			cctx, cancel := context.WithTimeout(ctx, memberStatusTimeout)
			res, err := s.d.DatabaseAgent.Send(cctx, in.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DatabaseControl{DatabaseControl: &agentpb.DatabaseControl{
				ContainerId: in.ContainerID, InstanceId: in.ID, OrgId: os.OrgID(), ServiceId: svc.ID, EnvironmentId: envID, Kind: "mongodb", Op: "status",
			}}})
			cancel()
			if err != nil || !res.GetOk() {
				return nil, unavailable("database election state")
			}
			st := res.GetDatabaseControl()
			if st.GetRole() == "primary" && st.GetReady() {
				if primary != nil {
					return nil, unavailable("database election state")
				}
				primary = in
			}
		}
		return primary, nil
	}
	if databases.IsCluster(svc) {
		return databases.MemberInstance(ctx, os, svc, envID, core.DBPrimary)
	}
	return runningInstance(ctx, os, svc.ID, envID)
}

// runningInstance is the newest instance of the service in env that has a container.
func runningInstance(ctx context.Context, os store.OrgStore, serviceID, envID string) (*core.Instance, error) {
	insts, err := os.ServiceInstances(ctx, serviceID, envID)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(insts, func(i, j int) bool { return insts[i].CreatedAt.After(insts[j].CreatedAt) })
	for i := range insts {
		switch insts[i].State {
		case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
			return &insts[i], nil
		}
	}
	return nil, nil
}

// existingNode returns id when the node still exists, "" when it was removed (a pin to a
// removed node is dropped; the next deployment reserves the port where it lands).
func (s *server) existingNode(ctx context.Context, id string) (string, error) {
	if id == "" {
		return "", nil
	}
	if _, err := s.d.Store.System().Node(ctx, id); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	return id, nil
}

// closingHolds are the live holds of svc whose port the setting a no longer publishes.
func closingHolds(holds []store.ExternalHold, a *store.ExternalAccess, tlsPort int) []store.ExternalHold {
	var out []store.ExternalHold
	for _, h := range holds {
		if a.Enabled && tlsPort != 0 && h.ContainerPort == tlsPort && h.Port == a.Port && (a.NodeID == "" || h.NodeID == a.NodeID) {
			continue
		}
		out = append(out, h)
	}
	return out
}

func (s *server) externalAccessOf(ctx context.Context, os store.OrgStore, serviceID string) (*store.ExternalAccess, error) {
	a, err := os.ExternalAccess(ctx, serviceID)
	if errors.Is(err, core.ErrNotFound) {
		return &store.ExternalAccess{ServiceID: serviceID, AllowCIDRs: []string{}}, nil
	}
	return a, err
}

// connection builds the view of svc (a database) in env.
func (s *server) connection(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) (*connectionView, error) {
	kind := svc.Source.DatabaseKind
	k, _ := databases.Lookup(kind)
	port := svc.Port
	if port == 0 {
		port = k.Port
	}
	host, err := serviceaddress.Hostname(ctx, os, s.d.Store.System(), svc.ID, env)
	if err != nil {
		return nil, err
	}
	c := databases.ConnectionOf(kind)
	// A MongoDB created with an application database names it in its URL; older ones do not.
	mongoDB := ""
	if kind == "mongodb" {
		vars, err := os.Variables(ctx, env.ID)
		if err != nil {
			return nil, err
		}
		if databases.HasMongoDatabase(vars, svc.ID) {
			// The name is the service's own encrypted variable and can be any valid name:
			// show the variable, never a name this handler cannot know (the reveal has it).
			mongoDB = databases.MongoDatabasePlaceholder
			c.Database = ""
		}
	}
	v := &connectionView{EnvironmentID: env.ID, Internal: internalConn{
		Host: host, Port: port, User: c.User, Database: c.Database, PasswordVariable: c.PasswordVariable,
		URLTemplate: databases.URLTemplateIn(kind, host, port, mongoDB), URLVariable: k.URLKey, LinkVariables: databases.LinkKeys(kind, ""),
	}}
	live, err := os.LiveDeployment(ctx, svc.ID, env.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if err == nil {
		instances, err := os.Instances(ctx, live.ID)
		if err != nil {
			return nil, err
		}
		for _, instance := range instances {
			if instance.State == core.InstanceHealthy {
				v.Internal.Ready = true
				break
			}
		}
	}
	a, err := s.externalAccessOf(ctx, os, svc.ID)
	if err != nil {
		return nil, err
	}
	issuer := a.TLSIssuer
	if issuer == "" {
		issuer = tlsIssuerSelfSigned
	}
	ext := externalConn{Available: env.Kind == core.EnvProduction, AllowCIDRs: a.AllowCIDRs, RequestedPort: a.RequestedPort, NodeID: a.NodeID,
		State: extStateDisabled, ClosingPorts: []int{}, LegacyPlaintextPorts: []int{}, TLSHosts: []string{}, TLSIssuer: issuer}
	// External access is TLS-only: a kind without a TLS listener cannot be published at all.
	ext.TLSSupported = dbexternal.TLSSupported(svc) && ext.Available
	if ext.TLSSupported {
		ext.PlatformCertificate = s.platformDBCertState(ctx)
		ext.PlatformCertificate.Error = ""
	}
	ext.TLS, ext.TLSRequired = ext.TLSSupported, ext.TLSSupported
	if ext.TLS {
		// The platform issuer records TLSHosts without a per-service TLSCertPEM (the
		// certificate is the shared *.db.<base domain> one); only a self-signed certificate
		// has an expiry to report here.
		ext.TLSHosts = append(ext.TLSHosts, a.TLSHosts...)
		if a.TLSCertPEM != "" {
			if expiry, err := dbexternal.CertExpiry(a.TLSCertPEM); err == nil {
				ext.TLSExpiresAt = &expiry
			}
		}
	}
	if ext.AllowCIDRs == nil {
		ext.AllowCIDRs = []string{}
	}
	if ext.Available {
		holds, err := os.ExternalHolds(ctx, svc.ID)
		if err != nil {
			return nil, err
		}
		tlsPort := databases.ExternalTLSPort(svc.Source.DatabaseKind)
		for _, h := range closingHolds(holds, a, tlsPort) {
			if !slices.Contains(ext.ClosingPorts, h.Port) {
				ext.ClosingPorts = append(ext.ClosingPorts, h.Port)
			}
			if ext.TLSSupported && h.ContainerPort != tlsPort && !slices.Contains(ext.LegacyPlaintextPorts, h.Port) {
				ext.LegacyPlaintextPorts = append(ext.LegacyPlaintextPorts, h.Port)
			}
		}
		sort.Ints(ext.ClosingPorts)
		sort.Ints(ext.LegacyPlaintextPorts)
		switch {
		case len(ext.ClosingPorts) > 0:
			ext.State = extStateClosing
		case a.Enabled && ext.TLSSupported:
			ext.State = extStateEnabled
		}
	}
	// A row saved before access became TLS-only for a kind without a TLS listener is never
	// published (deploy skips it), so it is not reported as enabled either.
	if ext.Available && a.Enabled && ext.TLSSupported {
		ext.Enabled, ext.Port, ext.OpenToAll = true, a.Port, dbexternal.OpenToAll(a.AllowCIDRs)
		var node *core.Node
		if a.NodeID != "" {
			// The node row is a system table; its id came from this org's own row.
			if n, err := s.d.Store.System().Node(ctx, a.NodeID); err == nil {
				node = n
				if n.ExternalPorts > 0 || n.ExternalAllowlist || n.ExternalAllowlistError != "" {
					enforced := n.ExternalAllowlist
					ext.AllowlistEnforced = &enforced
					if !enforced {
						ext.AllowlistErrorCode, ext.AllowlistError = allowlistReason(n.ExternalAllowlistError)
						if ext.AllowlistErrorCode == "" {
							ext.AllowlistErrorCode, ext.AllowlistError = allowlistReason("unknown")
						}
					}
				}
			} else if !errors.Is(err, core.ErrNotFound) {
				return nil, err
			}
		}
		if issuer == tlsIssuerPlatform {
			// The host never depends on node placement: org slug + service DNS label are
			// stable from the moment the service is created (docs §4.1).
			org, err := os.Get(ctx)
			if err != nil {
				return nil, err
			}
			host, _ := dbexternal.PlatformHost(s.d.BaseDomain, org.Slug, svc.DNSLabel)
			ext.Host, ext.HostSource = host, hostSourcePlatform
		} else {
			ext.Host, ext.HostSource = s.externalHost(node)
		}
		if ext.Host != "" && ext.Port > 0 {
			ext.URLTemplate = databases.URLTemplateIn(kind, ext.Host, ext.Port, mongoDB)
			if issuer == tlsIssuerPlatform {
				ext.URLTemplate = platformTLSURL(kind, ext.URLTemplate)
			} else {
				ext.URLTemplate = dbexternal.TLSURL(kind, ext.URLTemplate)
			}
		}
	} else if !ext.Available {
		ext.RequestedPort, ext.NodeID, ext.AllowCIDRs = 0, "", []string{}
	}
	v.External = ext
	return v, nil
}

func (s *server) getConnection(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	var env *core.Environment
	if id := r.URL.Query().Get("environment"); id != "" {
		env, err = s.envForService(ctx, os, svc, id)
	} else {
		env, err = productionEnv(ctx, os, svc.ProjectID)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.connection(ctx, os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func externalErr(err error) error {
	var ce *dbexternal.CIDRError
	switch {
	case errors.As(err, &ce):
		return invalid("allow_cidrs["+strconv.Itoa(ce.Index)+"]", ce.Error())
	case errors.Is(err, dbexternal.ErrPortRange), errors.Is(err, dbexternal.ErrPortReserved):
		return invalid("port", errMessage(err))
	case errors.Is(err, dbexternal.ErrPortTaken), errors.Is(err, dbexternal.ErrNoFreePort):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Message: errMessage(err), Field: "port"}
	}
	return err
}

// errMessage drops the sentinel suffix (": invalid") from a dbexternal error.
func errMessage(err error) string {
	m := err.Error()
	for _, suf := range []string{": " + core.ErrInvalid.Error(), ": " + core.ErrConflict.Error()} {
		if len(m) > len(suf) && m[len(m)-len(suf):] == suf {
			return m[:len(m)-len(suf)]
		}
	}
	return m
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (s *server) putExternalAccess(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req externalAccessReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Enabled == nil {
		s.writeError(w, r, invalid("enabled", "enabled is required"))
		return
	}
	if *req.Enabled && s.demoRestricted(r) {
		s.writeError(w, r, forbidden("external database ports are disabled in demo mode"))
		return
	}
	pol := s.externalPolicy()
	if req.Port != 0 {
		if err := pol.Allowed(req.Port); err != nil {
			s.writeError(w, r, externalErr(err))
			return
		}
	}
	os := s.org(r)
	env, err := productionEnv(ctx, os, svc.ProjectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	old, err := s.externalAccessOf(ctx, os, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	inst, err := s.databaseInstance(ctx, os, svc, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	pin, err := s.existingNode(ctx, old.NodeID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// Omitting the list must not publish a port configured before exposure to every address.
	raw := old.AllowCIDRs
	if req.AllowCIDRs != nil {
		raw = *req.AllowCIDRs
	}
	cidrs, openToAll, err := dbexternal.ParseCIDRs(raw)
	if err != nil {
		s.writeError(w, r, externalErr(err))
		return
	}
	aCopy := *old
	a := &aCopy
	oldIssuer := old.TLSIssuer
	if oldIssuer == "" {
		oldIssuer = tlsIssuerSelfSigned
	}
	issuer := oldIssuer
	if req.TLSIssuer != nil {
		switch *req.TLSIssuer {
		case tlsIssuerSelfSigned, tlsIssuerPlatform:
			issuer = *req.TLSIssuer
		default:
			s.writeError(w, r, invalid("tls_issuer", "tls_issuer must be self_signed or platform"))
			return
		}
	}
	a.ServiceID, a.Enabled, a.RequestedPort = svc.ID, *req.Enabled, req.Port
	a.AllowCIDRs, a.NodeID, a.UpdatedBy, a.UpdatedAt = cidrs, pin, s.user(r).ID, s.now()
	a.TLSIssuer = issuer
	if old.MultiIngress && issuer != tlsIssuerPlatform {
		s.writeError(w, r, conflict("multi-ingress needs the platform certificate: turn multi-ingress off first"))
		return
	}
	if req.TLS != nil && !*req.TLS {
		s.writeError(w, r, invalid("tls", "external access is always TLS; it cannot be turned off"))
		return
	}
	// The certificate is prepared even while disabled, so clients can pin it before exposure.
	a.TLS = dbexternal.TLSSupported(svc)
	if a.Enabled && !a.TLS {
		s.writeError(w, r, invalid("enabled", dbexternal.ErrTLSUnsupported))
		return
	}
	var releaseQuota = func() {}
	if a.Enabled && !old.Enabled {
		unlockQuota := lockQuota(os.OrgID())
		var quotaOnce sync.Once
		releaseQuota = func() { quotaOnce.Do(unlockQuota) }
		defer releaseQuota()
		if err := quotaError(s.quotaChecker().CheckPublicPorts(ctx, s.quotaOrg(os), svc.ID, 1)); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	// Choosing the platform certificate has its own preconditions (docs §4.1), checked
	// whether or not access is enabled yet, so a client can be told it is missing something
	// before it tries to turn access on.
	var platformOrg *core.Org
	if issuer == tlsIssuerPlatform {
		if !a.TLS {
			s.writeError(w, r, invalid("tls_issuer", dbexternal.ErrTLSUnsupported))
			return
		}
		if s.d.BaseDomain == "" {
			s.writeError(w, r, invalid("tls_issuer", "a platform base domain must be configured before using the platform certificate"))
			return
		}
		platformOrg, err = os.Get(ctx)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if platformOrg.Slug == "db" {
			s.writeError(w, r, invalid("tls_issuer", `the organization's slug "db" is reserved for database hostnames; rename the organization before using the platform certificate`))
			return
		}
		platCfg, err := s.d.Store.System().PlatformHTTPS(ctx)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if platCfg.DefaultProviderID == "" {
			s.writeError(w, r, invalid("tls_issuer", "a platform default DNS provider must be configured before using the platform certificate"))
			return
		}
		if st := s.platformDBCertState(ctx); st.Status != "issued" {
			s.writeError(w, r, &Error{Status: http.StatusConflict, Code: codeCertificatePending, Field: "tls_issuer",
				Message: dbCertBlockedMessage(st, s.d.BaseDomain)})
			return
		}
	}
	if inst != nil && inst.NodeID != "" {
		if n, err := s.existingNode(ctx, inst.NodeID); err != nil {
			s.writeError(w, r, err)
			return
		} else if n != "" {
			a.NodeID = n // the port is reserved where the data volume is
		}
	}
	if err := s.externalPinInRegions(ctx, svc, env, old, a); err != nil {
		s.writeError(w, r, err)
		return
	}
	if a.TLS && issuer == tlsIssuerPlatform {
		// The shared *.db.<base domain> certificate covers this host already; no per-service
		// self-signed material is needed (and any earlier one is dropped).
		host, err := dbexternal.PlatformHost(s.d.BaseDomain, platformOrg.Slug, svc.DNSLabel)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		a.TLSHosts = []string{host}
		a.TLSCertPEM, a.TLSKeySealed = "", nil
	} else if a.TLS {
		box, ok := s.d.Secrets.(dbexternal.KeyBox)
		if !ok {
			s.writeError(w, r, unavailable("database TLS key encryption"))
			return
		}
		var n *core.Node
		if a.NodeID != "" {
			n, err = s.d.Store.System().Node(ctx, a.NodeID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
		}
		hosts, err := s.certificateHosts(ctx, n)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		// An unplaced database may defer issuance until a public host is known at placement.
		if len(hosts) > 0 {
			if err := dbexternal.EnsureCertificate(box, os.OrgID(), a, hosts, s.now()); err != nil {
				s.writeError(w, r, err)
				return
			}
		}
	}
	if a.Enabled && len(a.AllowCIDRs) > 0 && a.NodeID != "" {
		n, err := s.d.Store.System().Node(ctx, a.NodeID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if !n.ExternalAllowlist {
			// Leave a running listener alone: closing it here would stop the database proxy that
			// internal clients use too. Disabling external access closes it through a redeploy.
			s.writeError(w, r, conflict("the node cannot enforce the allowlist; the change was refused and current external access is unchanged (disable external access to close the port)"))
			return
		}
	}
	if err := dbexternal.Assign(ctx, s.d.Store, os.OrgID(), a, pol); err != nil {
		releaseQuota()
		s.writeError(w, r, externalErr(err))
		return
	}
	releaseQuota()

	resp := externalAccessResp{Warnings: []hint{}}
	toggled := old.Enabled != a.Enabled
	portChanged := a.Enabled && old.Enabled && old.Port != a.Port
	cidrsChanged := !sameStrings(old.AllowCIDRs, a.AllowCIDRs)
	// TLS files only matter while the port is published; toggling them while disabled must not
	// recreate the proxy internal clients use. Switching the certificate issuer counts as a
	// change even if TLSCertPEM happens to already be empty on both sides.
	tlsChanged := a.Enabled && (old.TLS != a.TLS || old.TLSCertPEM != a.TLSCertPEM || oldIssuer != issuer)
	redeploy := toggled || portChanged || tlsChanged
	deployed := inst != nil
	if !deployed {
		if d, err := os.LiveDeployment(ctx, svc.ID, env.ID); err == nil && d != nil {
			deployed = true
		}
	}
	holds, err := os.ExternalHolds(ctx, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	push := func(instID string, hostPort, containerPort int, cidrs []string, closed bool) error {
		if s.d.ExternalAllowlists == nil {
			return errors.New("no orchestrator attached")
		}
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return s.d.ExternalAllowlists.SetExternalAllowlist(pctx, os.OrgID(), instID, hostPort, containerPort, cidrs, closed)
	}
	// Ports a live container publishes that the setting no longer has: closed to every source
	// right away; they stay reserved until a container without them has replaced it.
	closing := closingHolds(holds, a, databases.ExternalTLSPort(svc.Source.DatabaseKind))
	if len(closing) > 0 {
		redeploy = true
	}
	closeFailed := false
	for _, h := range closing {
		if err := push(h.InstanceID, h.Port, h.ContainerPort, nil, true); err != nil {
			closeFailed = true
			s.log.WarnContext(ctx, "closing an external port live failed", "service", svc.ID, "instance", h.InstanceID, "err", err)
		}
	}
	if a.Enabled && (cidrsChanged || toggled) {
		// Same port on a live container: rewrite the node's rules live (also reopens a port
		// that was closing and is enabled again). If the node cannot be told (offline, older
		// agent), a new container carries the list instead.
		var targets []store.ExternalHold
		for _, h := range holds {
			if h.Port == a.Port && h.NodeID == a.NodeID && h.ContainerPort == databases.ExternalTLSPort(svc.Source.DatabaseKind) {
				targets = append(targets, h)
			}
		}
		if len(targets) == 0 && inst != nil && len(holds) == 0 && !redeploy {
			// Without publication metadata we cannot prove this is a TLS listener.
			// Replace it instead of reopening a possibly plaintext legacy port.
			redeploy = true
		}
		if len(targets) > 0 {
			applied := true
			for _, h := range targets {
				if err := push(h.InstanceID, h.Port, h.ContainerPort, a.AllowCIDRs, false); err != nil {
					applied = false
					s.log.WarnContext(ctx, "external allowlist push failed; redeploying", "service", svc.ID, "err", err)
				}
			}
			resp.AllowlistApplied = applied
			if !redeploy {
				redeploy = !applied
			}
		}
	}
	if len(holds) == 0 && deployed && (cidrsChanged || toggled || portChanged || tlsChanged) {
		// The dataplane's own listener: the node's east-west set carries the port, its
		// allowlist and certificate, so the change applies live (an allowlist-only change
		// needs no redeploy; the others still redeploy to reserve the port and issue the
		// certificate).
		if ls, ok := s.d.ExternalAllowlists.(ExternalListeners); ok {
			pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			handled, err := ls.SyncExternalListener(pctx, os.OrgID(), svc.ID, []string{old.NodeID, a.NodeID})
			cancel()
			if handled {
				resp.AllowlistApplied = err == nil
				if err != nil {
					s.log.WarnContext(ctx, "external listener push failed; redeploying", "service", svc.ID, "err", err)
					redeploy = true
				} else if !toggled && !portChanged && !tlsChanged {
					redeploy = false
				}
			}
		}
	}
	if redeploy && deployed && svc.Paused {
		resp.Warnings = append(resp.Warnings, hint{"service_paused", "The database is paused; the change applies when it is resumed."})
	} else if redeploy && deployed {
		if s.d.Deploys == nil {
			resp.Warnings = append(resp.Warnings, hint{"redeploy_unavailable", "No deployment orchestrator is attached: redeploy the database for the change to take effect."})
		} else {
			d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID, Trigger: "config", CreatedBy: s.user(r).ID}
			if err := s.enqueue(r, os, d); err != nil {
				s.writeError(w, r, err)
				return
			}
			resp.Redeploy = redeployView{Queued: true, DeploymentID: d.ID}
			resp.Warnings = append(resp.Warnings, hint{"redeploy_queued", "The database is being recreated with the new setting; it is unavailable for a short time."})
		}
	}
	if a.Enabled && !deployed {
		resp.Warnings = append(resp.Warnings, hint{"not_deployed", "The database has not been deployed yet; the port opens on its first deployment."})
	}
	if a.Enabled && openToAll {
		resp.Warnings = append(resp.Warnings, hint{"open_to_all", "Every IP address may connect: add allowed IP ranges."})
	}
	if a.Enabled && !openToAll && s.overlapsInternal(ctx, a.AllowCIDRs) {
		resp.Warnings = append(resp.Warnings, hint{"allowlist_internal_range", "The allowlist includes Berth's internal network (the node mesh 100.64.0.0/10 or fd7a:115c:a1e0::/48, or a node's backend address): those addresses are the platform's nodes and their containers, not your clients."})
	}
	if len(closing) > 0 {
		resp.Warnings = append(resp.Warnings, hint{"closing", "Closure of the old listener was requested; its port stays reserved until the container is replaced."})
		if closeFailed {
			resp.Warnings = append(resp.Warnings, hint{"closing_not_applied", "The node could not be told to close the old port now; it closes when the redeploy replaces the container."})
		}
	}
	s.audit(r, os, "database.external_access", "service:"+svc.ID, map[string]any{
		"enabled": a.Enabled, "port": a.Port, "requested_port": a.RequestedPort, "allow_cidrs": a.AllowCIDRs,
		"redeploy": resp.Redeploy.Queued, "allowlist_applied": resp.AllowlistApplied, "closing_ports": len(closing),
		"tls_issuer": a.TLSIssuer,
	})
	v, err := s.connection(ctx, os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if v.External.AllowlistEnforced != nil && !*v.External.AllowlistEnforced && a.Enabled {
		resp.Warnings = append(resp.Warnings, hint{"allowlist_not_enforced", "The node cannot enforce the IP allowlist (its agent is not root or iptables failed): every address can reach the port."})
	}
	resp.Connection = v
	if old.MultiIngress && s.d.DatabaseIngress != nil {
		// Port, allowlist, certificate and the off switch reach the ingress nodes at once.
		s.d.DatabaseIngress.Trigger()
	}
	writeJSON(w, http.StatusOK, resp)
}

// certificateHosts are the hosts a database's external TLS certificate covers. Placed: its
// node's public host. Not placed yet: the panel's host and every worker's, so the certificate
// a client pins before the first deployment stays valid wherever the database lands (the
// placement reissues only for a host that is not covered, and says so in the deployment log).
func (s *server) certificateHosts(ctx context.Context, n *core.Node) ([]string, error) {
	host, _ := s.externalHost(n)
	if n != nil {
		if host == "" {
			return nil, nil
		}
		return []string{host}, nil
	}
	var hosts []string
	add := func(h string) {
		if h != "" && !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	add(host)
	nodes, err := s.d.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	for i := range nodes {
		w := &nodes[i]
		if !w.Worker || w.Status != core.NodeOnline || w.OfflineState != core.NodeInService {
			continue
		}
		h, _ := s.externalHost(w)
		add(h)
	}
	return hosts, nil
}

func (s *server) getExternalCA(w http.ResponseWriter, r *http.Request) {
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	a, err := s.externalAccessOf(r.Context(), os, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if a.TLSIssuer == tlsIssuerPlatform {
		// The platform's wildcard certificate chains to a publicly trusted root; there is no
		// CA file for a client to pin (docs §4.5).
		s.writeError(w, r, &Error{Status: http.StatusNotFound, Code: codePubliclyTrusted,
			Message: "the platform certificate is publicly trusted; no CA file is needed"})
		return
	}
	if !a.TLS || a.TLSCertPEM == "" {
		s.writeError(w, r, notFound("database TLS certificate"))
		return
	}
	s.audit(r, os, "database.external_ca_downloaded", "service:"+svc.ID, nil)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Disposition", `attachment; filename="ca.pem"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(a.TLSCertPEM))
}

// DNSResolver looks up A/AAAA records (*net.Resolver satisfies it; tests inject a fake so
// dns-check never makes a real DNS query).
type DNSResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func (s *server) resolver() DNSResolver {
	if s.d.DNSResolver != nil {
		return s.d.DNSResolver
	}
	return net.DefaultResolver
}

// resolveHost returns host's addresses, sorted and deduplicated: host itself when it already
// is an IP address, otherwise what the resolver answers (errors become an empty list; the
// caller reports that as "not resolved" through ok, not as a 500).
func resolveHost(ctx context.Context, r DNSResolver, host string) []netip.Addr {
	return dnscheck.Resolve([]string{host}, func(h string) []netip.Addr {
		addrs, _ := r.LookupNetIP(ctx, "ip", h)
		return addrs
	})
}

// checkExternalAccessDNS compares the platform hostname's DNS answer with the database's own
// node address: paneldomain.CheckDNS compares against the ingress nodes instead, which is the
// wrong target for a database (docs §4.3).
func (s *server) checkExternalAccessDNS(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	a, err := s.externalAccessOf(ctx, os, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if a.TLSIssuer != tlsIssuerPlatform {
		s.writeError(w, r, invalid("tls_issuer", "dns-check only applies to the platform certificate"))
		return
	}
	org, err := os.Get(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	host, err := dbexternal.PlatformHost(s.d.BaseDomain, org.Slug, svc.DNSLabel)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var node *core.Node
	if a.NodeID != "" {
		node, err = s.d.Store.System().Node(ctx, a.NodeID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			s.writeError(w, r, err)
			return
		}
	}
	expectedHost, _ := s.externalHost(node)
	if expectedHost == "" {
		s.writeError(w, r, conflict("the database's node has no known public address yet"))
		return
	}
	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resolver := s.resolver()
	actual := resolveHost(lctx, resolver, host)
	expected := resolveHost(lctx, resolver, expectedHost)
	if a.MultiIngress && s.d.DatabaseIngress != nil {
		// Multi-ingress (§14): the record may point at a confirmed ingress node instead.
		for _, st := range s.d.DatabaseIngress.States(svc.ID) {
			if !st.Ready {
				continue
			}
			n, err := s.d.Store.System().Node(ctx, st.NodeID)
			if err != nil {
				continue
			}
			if h, _ := s.externalHost(n); h != "" {
				expected = append(expected, resolveHost(lctx, resolver, h)...)
			}
		}
	}
	ok := len(dnscheck.Compare(actual, expected, nil).Known) > 0
	writeJSON(w, http.StatusOK, map[string]any{"host": host, "expected": dnscheck.Strings(expected), "actual": dnscheck.Strings(actual), "ok": ok})
}

// externalRoutes registers the routes (called inside /orgs/{org}).
func (s *server) externalRoutes(r chi.Router) {
	r.Get("/services/{service}/connection", s.getConnection)
	r.With(s.requireNonViewer).Post("/services/{service}/connection/reveal", s.revealCredentials)
	r.With(s.requireArch).Put("/services/{service}/external-access", s.putExternalAccess)
	r.With(s.requireArch).Get("/services/{service}/external-access/ca.pem", s.getExternalCA)
	r.With(s.requireArch).Post("/services/{service}/external-access/dns-check", s.checkExternalAccessDNS)
}

// dbCertBlockedMessage says why the platform certificate cannot be used yet; nothing is saved.
func dbCertBlockedMessage(st dbCertState, base string) string {
	name := "*.db." + base
	switch st.Reason {
	case dbCertReasonNotEnabled:
		return "the platform database certificate " + name + " is not enabled; a platform admin must enable it under Settings > Platform > DNS Provider. Nothing was saved"
	case dbCertReasonFailed:
		return "issuing the platform database certificate " + name + " failed; a platform admin can see the error under Settings > Platform > DNS Provider. Nothing was saved"
	}
	return "the platform database certificate " + name + " is still being issued; save again once it is issued. Nothing was saved"
}

// externalPinInRegions refuses to reserve the external port on a node outside the service's
// deployment regions: the next deployment would refuse it the same way (data migration
// required), and PATCH refuses a region list for a pin that already exists. A pin that was
// already in place (enabled on the same node) is left alone, so its allowlist stays editable.
func (s *server) externalPinInRegions(ctx context.Context, svc *core.Service, env *core.Environment, old, a *store.ExternalAccess) error {
	if !a.Enabled || a.NodeID == "" || len(svc.DeploymentRegions) == 0 || (old.Enabled && old.NodeID == a.NodeID) {
		return nil
	}
	n, err := s.d.Store.System().Node(ctx, a.NodeID)
	if err != nil {
		return err
	}
	if core.InRegions(n.Region, svc.DeploymentRegions) {
		return nil
	}
	where := "node " + n.Name
	if n.Region != "" {
		where += " (region " + n.Region + ")"
	}
	return &placement.MigrationError{Conflicts: []placement.Conflict{{EnvironmentID: env.ID, EnvironmentName: env.Name,
		Kind: placement.ConflictExternalAccess, NodeName: n.Name, Region: n.Region,
		Message: "the database runs on " + where + ", outside its deployment regions; deploy it first so it moves into them, then enable external access"}}}
}
