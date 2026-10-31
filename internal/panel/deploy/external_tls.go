package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
type externalTLSDeps struct {
	caps       ContainerFilesCapability
	publicHost func(core.Node) string
}

// SetExternalTLSDependencies must be called before Run; publicHost supplies the panel fallback.
// The agent registry must also recheck this capability before each dispatch/retry.
func (o *Orchestrator) SetExternalTLSDependencies(caps ContainerFilesCapability, publicHost func(core.Node) string) {
	o.externalTLSDeps = externalTLSDeps{caps, publicHost}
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
	host := r.externalTLSHost(node)
	// Generate outside the transaction; only certificate fields may be changed on the
	// current row, after checking that this run still owns the selected policy.
	before := *r.ext
	candidate := before
	if err := dbexternal.EnsureCertificate(r.o.secrets, r.dep.OrgID, &candidate, []string{host}, r.now()); err != nil {
		return nil, err
	}
	if before.TLSCertPEM != "" && candidate.TLSCertPEM != before.TLSCertPEM {
		// Never silent: a client that pinned the previous certificate stops verifying.
		r.event(ctx, "", fmt.Sprintf("The external TLS certificate was reissued for %s (the previous one did not cover it or was expiring); clients that pinned the previous certificate must download ca.pem again.", host))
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
// on node (missing key, expiring, host not covered), so the proxy must be replaced and the
// replacement's start reissues it. A read-only check for reconciliation.
func (r *run) externalCertStale(node core.Node) bool {
	return len(r.ext.TLSKeySealed) <= 12 || dbexternal.NeedsReissue(r.ext.TLSCertPEM, []string{r.externalTLSHost(node)}, r.now())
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
		// ProxySQL reads frontend certificates by these exact names from its datadir.
		return []*agentpb.ContainerFile{file("proxysql-ca.pem", slices.Clone(cert), 0o644), file("proxysql-cert.pem", slices.Clone(cert), 0o644), file("proxysql-key.pem", slices.Clone(key), 0o600)}, nil
	}
	return []*agentpb.ContainerFile{file("server.pem", append(slices.Clone(cert), key...), 0o600)}, nil
}
