package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"

	"github.com/evumi/berth/internal/panel/store"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
)

// ContainerFilesCapability reads the current connection, never persisted node versions.
type ContainerFilesCapability interface{ SupportsContainerFiles(nodeID string) bool }

// DBCertificateSource reads the current shared *.db.<BaseDomain> certificate and its decrypted
// private key PEM (cmd wraps certs.Manager.DBCertificate, converting its core.Certificate.CertPEM
// []byte to string); core.ErrNotFound when none has been issued yet.
type DBCertificateSource func(ctx context.Context) (certPEM string, keyPEM []byte, err error)

// platformTLSIssuer is store.ExternalAccess.TLSIssuer's value for the shared, publicly trusted
// *.db.<BaseDomain> certificate (§4.1); "" and "self_signed" both mean the per-database
// self-signed certificate (dbexternal), which is everything externalTLSDeps supported before.
const platformTLSIssuer = "platform"

// ErrDBCertificatePending is externalTLS's error for a platform-issuer database whose shared
// certificate is not issued yet (no automatic request queued, or still pending at the CA);
// api/errors.go (panel-core) maps this exact text to the documented 409 certificate_pending.
const ErrDBCertificatePending = "certificate_pending"

type externalTLSDeps struct {
	caps       ContainerFilesCapability
	publicHost func(core.Node) string
	// baseDomain and dbCert back the platform issuer (§4.1, §4.2); both zero/nil when the panel
	// has no base domain configured or ACME is disabled (cmd/berth-panel/main.go), in which case
	// selecting the platform issuer always fails a deployment.
	baseDomain string
	dbCert     DBCertificateSource
}

// SetExternalTLSDependencies must be called before Run; publicHost supplies the panel fallback.
// The agent registry must also recheck caps before each dispatch/retry. dbCert may be nil (ACME
// disabled): the platform issuer then always fails deployments and OnDBCertificate/
// DBCertificateNeeded/DBRecordsWanted have nothing to do.
func (o *Orchestrator) SetExternalTLSDependencies(caps ContainerFilesCapability, publicHost func(core.Node) string, baseDomain string, dbCert DBCertificateSource) {
	o.externalTLSDeps = externalTLSDeps{caps: caps, publicHost: publicHost, baseDomain: baseDomain, dbCert: dbCert}
}

func tlsFingerprint(enabled bool, cert string) string {
	if !enabled {
		return "off"
	}
	h := sha256.Sum256([]byte(cert))
	return hex.EncodeToString(h[:])
}

func (r *run) checkStartNode(ctx context.Context, nodeID string) error {
	n, err := r.o.store.System().Node(ctx, nodeID)
	if err != nil {
		return err
	}
	switch n.OfflineState {
	case core.NodeOfflineMoving, core.NodeOfflineDone:
		return errors.New("selected node is being taken offline; container start refused")
	case core.NodeOfflineFailed:
		if r.volPin != nodeID && r.pinnedNode() != nodeID {
			return errors.New("selected node's offline operation failed; only an existing volume or external-port pin may start there")
		}
	}
	return nil
}

// externalTLS prepares the certificate of the proxy that publishes the external port and moves
// the published port to the proxy's TLS-only listener: a database is never exposed in
// plaintext. It returns the files RunContainer writes before the proxy starts.
func (r *run) externalTLS(ctx context.Context, node core.Node, ports []*agentpb.ExternalPort) ([]*agentpb.ContainerFile, error) {
	if len(ports) == 0 || r.ext == nil {
		return nil, nil
	}
	if !dbexternal.TLSSupported(r.svc) {
		return nil, errors.New(dbexternal.ErrTLSUnsupported)
	}
	if err := r.externalTLSCapability(node); err != nil {
		return nil, err
	}
	// Generate outside the transaction; only certificate fields may be changed on the
	// current row, after checking that this run still owns the selected policy.
	before := *r.ext
	candidate := before
	if before.TLSIssuer == platformTLSIssuer {
		if err := r.preparePlatformCertificate(ctx, &candidate); err != nil {
			return nil, err
		}
	} else {
		host := r.externalTLSHost(node)
		if err := dbexternal.EnsureCertificate(r.o.secrets, r.dep.OrgID, &candidate, []string{host}, r.now()); err != nil {
			return nil, err
		}
		if before.TLSCertPEM != "" && candidate.TLSCertPEM != before.TLSCertPEM {
			// Never silent: a client that pinned the previous certificate stops verifying.
			r.event(ctx, "", fmt.Sprintf("The external TLS certificate was reissued for %s (the previous one did not cover it or was expiring); clients that pinned the previous certificate must download ca.pem again.", host))
		}
	}
	var saved *store.ExternalAccess
	if err := r.o.store.Tx(ctx, func(tx store.Store) error {
		os := tx.Org(r.dep.OrgID)
		latest, err := os.ExternalAccess(ctx, before.ServiceID)
		if err != nil {
			return err
		}
		if !latest.Enabled || latest.NodeID != node.ID ||
			latest.Enabled != before.Enabled || latest.NodeID != before.NodeID ||
			latest.Port != before.Port || latest.RequestedPort != before.RequestedPort ||
			!slices.Equal(latest.AllowCIDRs, before.AllowCIDRs) || latest.TLSCertPEM != before.TLSCertPEM ||
			!slices.Equal(latest.TLSKeySealed, before.TLSKeySealed) || !slices.Equal(latest.TLSHosts, before.TLSHosts) {
			return errors.New("database external access changed during TLS preparation; deployment refused")
		}
		latest.TLS = true
		latest.TLSCertPEM, latest.TLSKeySealed, latest.TLSHosts = candidate.TLSCertPEM, candidate.TLSKeySealed, candidate.TLSHosts
		if err := os.SetExternalAccess(ctx, latest); err != nil {
			return err
		}
		saved = latest
		return nil
	}); err != nil {
		return nil, err
	}
	r.ext = saved
	key, err := dbexternal.OpenKey(r.o.secrets, r.dep.OrgID, r.ext)
	if err != nil {
		return nil, errors.New("could not decrypt database TLS private key")
	}
	defer clear(key)
	r.red = r.red.Add(string(key))
	files, err := tlsProxyFiles(r.svc.Source.DatabaseKind, []byte(r.ext.TLSCertPEM), key)
	if err != nil {
		return nil, err
	}
	for _, p := range ports {
		p.ContainerPort = int32(databases.ExternalTLSPort(r.svc.Source.DatabaseKind))
	}
	return files, nil
}

// preparePlatformCertificate fills candidate's certificate fields from the shared
// *.db.<BaseDomain> certificate (externalTLSDeps.dbCert, backed by certs.Manager.DBCertificate):
// the certificate is centrally issued and renewed, so this never issues anything itself, only
// reads the current one and the private key. Not issued yet (core.ErrNotFound) becomes the
// documented 409 certificate_pending; ACME disabled (dbCert unset, cmd/berth-panel/main.go) is a
// plain error, since nothing will ever serve this certificate while it stays that way.
func (r *run) preparePlatformCertificate(ctx context.Context, candidate *store.ExternalAccess) error {
	deps := r.o.externalTLSDeps
	if deps.dbCert == nil {
		return errors.New("database platform certificates require ACME; this panel was started with --no-acme")
	}
	org, err := r.os.Get(ctx)
	if err != nil {
		return err
	}
	host, err := dbexternal.PlatformHost(deps.baseDomain, org.Slug, r.svc.DNSLabel)
	if err != nil {
		return errors.New("database platform certificates require a configured base domain and a DNS label on the service")
	}
	certPEM, keyPEM, err := deps.dbCert(ctx)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return errors.New(ErrDBCertificatePending)
		}
		return fmt.Errorf("could not read the platform database certificate: %w", err)
	}
	defer clear(keyPEM)
	if err := dbexternal.SealKey(r.o.secrets, r.dep.OrgID, candidate, keyPEM); err != nil {
		return err
	}
	candidate.TLSCertPEM, candidate.TLSHosts = certPEM, []string{host}
	return nil
}

func (r *run) externalTLSCapability(node core.Node) error {
	d := r.o.externalTLSDeps
	if d.caps == nil || !d.caps.SupportsContainerFiles(node.ID) {
		return errors.New("database external access requires TLS, which needs an agent supporting container files; upgrade the agent")
	}
	return nil
}

// externalTLSHost is the host the published listener's certificate covers on node: the admin's
// public address, the agent's public IP, else the panel's.
func (r *run) externalTLSHost(node core.Node) string {
	host := node.PublicAddress
	if host == "" {
		host = node.PublicIP
	}
	if host == "" && r.o.externalTLSDeps.publicHost != nil {
		host = r.o.externalTLSDeps.publicHost(node)
	}
	return host
}

// externalCertStale reports whether the stored certificate cannot serve the published listener
// on node, so the proxy must be replaced (self-signed: the replacement's start reissues it;
// platform: ensureProxies' external_tls_config comparison is the one that actually matters here,
// see cluster.go - this is only the backstop for a hot reload that never reached the proxy). A
// read-only check for reconciliation.
func (r *run) externalCertStale(node core.Node) bool {
	if len(r.ext.TLSKeySealed) <= 12 {
		return true
	}
	if r.ext.TLSIssuer == platformTLSIssuer {
		// A wildcard certificate covering *.db.<BaseDomain>, never a specific node's address;
		// NeedsReissue's host-coverage loop does not apply (nil hosts skips it, leaving only the
		// parse/expiry check).
		return dbexternal.NeedsReissue(r.ext.TLSCertPEM, nil, r.now())
	}
	return dbexternal.NeedsReissue(r.ext.TLSCertPEM, []string{r.externalTLSHost(node)}, r.now())
}

// externalTLSFingerprintWant is the sha256 ensureProxies (cluster.go) compares the proxy's live
// certificate file against. For the platform issuer it reads the *currently* shared
// *.db.<BaseDomain> certificate fresh (not r.ext's own copy): a rotate that hot-reloaded the
// proxy but failed to persist the certificate onto the row (dbcert.go, a crash between the two)
// would otherwise compare two stale copies that still agree with each other and never notice a
// newer certificate exists. dbCert unavailable (a transient read error, or ACME disabled) falls
// back to the stored certificate rather than forcing an unrelated deployment to replace a proxy
// over it.
func (r *run) externalTLSFingerprintWant(ctx context.Context) string {
	if r.ext.TLSIssuer == platformTLSIssuer {
		if deps := r.o.externalTLSDeps; deps.dbCert != nil {
			if certPEM, keyPEM, err := deps.dbCert(ctx); err == nil {
				clear(keyPEM)
				return tlsFingerprint(true, certPEM)
			}
		}
	}
	return tlsFingerprint(true, r.ext.TLSCertPEM)
}

// externalPreflight is every check a proxy replacement with the published port fails on
// before it starts, run before the old proxy is stopped (externalPorts, externalTLS).
func (r *run) externalPreflight(node core.Node) error {
	if r.ext == nil {
		return nil
	}
	if len(r.ext.AllowCIDRs) > 0 && !node.ExternalAllowlist {
		return errors.New("external allowlist is not enforced on the selected node; port publication refused")
	}
	if !dbexternal.TLSSupported(r.svc) {
		return errors.New(dbexternal.ErrTLSUnsupported)
	}
	return r.externalTLSCapability(node)
}

// tlsProxyFiles are the certificate files the proxy scripts look for in
// databases.ExternalTLSDir, owned by the proxy image's effective user: Alpine postgres=70,
// HAProxy=99, ProxySQL runs as root.
func tlsProxyFiles(kind string, cert, key []byte) ([]*agentpb.ContainerFile, error) {
	uid := int32(0)
	switch kind {
	case "postgres":
		uid = 70
	case "redis":
		uid = 99
	case "mysql":
	default:
		return nil, errors.New("unsupported database TLS engine")
	}
	file := func(name string, content []byte, mode int32) *agentpb.ContainerFile {
		return &agentpb.ContainerFile{Path: databases.ExternalTLSDir + name, Content: content, Mode: mode, Uid: uid, Gid: uid}
	}
	switch kind {
	case "postgres":
		return []*agentpb.ContainerFile{file("server.crt", slices.Clone(cert), 0o644), file("server.key", slices.Clone(key), 0o600)}, nil
	case "mysql":
		// ProxySQL reads frontend certificates by these exact names from its datadir; all three
		// must be present for its SSL context to come up at all (self-signed's single certificate
		// has no separate CA, so proxysql-ca.pem has always held the same certificate as
		// proxysql-cert.pem - caChainFile keeps that for a one-certificate chain and only differs
		// once cert has more than one, platform's full chain).
		return []*agentpb.ContainerFile{file("proxysql-ca.pem", caChainFile(cert), 0o644), file("proxysql-cert.pem", slices.Clone(cert), 0o644), file("proxysql-key.pem", slices.Clone(key), 0o600)}, nil
	}
	return []*agentpb.ContainerFile{file("server.pem", append(slices.Clone(cert), key...), 0o600)}, nil
}

// certChainBlocks splits certPEM into its leading CERTIFICATE PEM blocks, each exactly as
// written (byte for byte: pem.Decode's rest is the input advanced past the block it parsed).
func certChainBlocks(certPEM []byte) [][]byte {
	var blocks [][]byte
	rest := certPEM
	for {
		block, next := pem.Decode(rest)
		if block == nil {
			break
		}
		blocks = append(blocks, rest[:len(rest)-len(next)])
		rest = next
	}
	return blocks
}

// caChainFile is proxysql-ca.pem's content: every certificate in cert after the leaf (the
// intermediates platform's full chain carries). A chain of one certificate - self-signed, or a
// platform certificate with no intermediate in front of the root - has none, so ca.pem keeps the
// same single certificate as proxysql-cert.pem rather than an empty file ProxySQL would refuse.
func caChainFile(cert []byte) []byte {
	blocks := certChainBlocks(cert)
	if len(blocks) <= 1 {
		return slices.Clone(cert)
	}
	var ca []byte
	for _, b := range blocks[1:] {
		ca = append(ca, b...)
	}
	return ca
}
