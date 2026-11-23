package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/store"
)

// platformExternalAccess is one database's platform-issuer external access: enough to rotate
// its proxies' certificate files and to answer DBRecordsWanted's host -> IP map.
//
// store.Store has no cross-org query for "every ExternalAccess with TLSIssuer=platform"
// (adding one is outside this plan's T4 ownership), so this derives the set from
// AllLiveInstances instead - "placed and running" is exactly what OnDBCertificate and
// DBRecordsWanted need. A database with no proxy instance (a replicated Redis in forwarder mode)
// is found through any live member and has an empty proxies list. The gap: a service that
// just switched to the platform issuer but has never deployed is invisible until it does, but
// that first deployment is also the earliest point a tenant could select "platform" at all in
// practice (base domain, default provider and the *.db certificate must already exist).
type platformExternalAccess struct {
	orgID, serviceID, environmentID, kind string
	tlsCertPEM                            string          // the certificate currently persisted on this access's row
	nodeID                                string          // ext.NodeID: the node the external port is actually published on
	multiIngress                          bool            // ext.MultiIngress: ingress nodes listen on the port too (dbingress)
	proxies                               []core.Instance // one per node running this service's proxy; empty without a proxy (dataplane-served)
}

// platformExternalAccesses discovers every platform-issuer external access with a live proxy,
// across orgs, deduplicating a clustered database's several proxy nodes into one entry.
func (o *Orchestrator) platformExternalAccesses(ctx context.Context) ([]platformExternalAccess, error) {
	insts, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		return nil, err
	}
	byKey := map[string]int{} // "org|service" -> index into out
	skip := map[string]bool{} // services found not to qualify, so their other instances are not re-queried
	var out []platformExternalAccess
	for _, in := range insts {
		if in.OrgID == "" || in.ServiceID == "" || in.ContainerID == "" || in.NodeID == "" {
			continue
		}
		key := in.OrgID + "|" + in.ServiceID
		isProxy := in.Member == databases.ProxyMember
		if skip[key] {
			continue
		}
		if i, ok := byKey[key]; ok {
			if isProxy {
				out[i].proxies = append(out[i].proxies, in)
			}
			continue
		}
		osx := o.store.Org(in.OrgID)
		ext, err := osx.ExternalAccess(ctx, in.ServiceID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				skip[key] = true
				continue
			}
			return nil, err
		}
		if !ext.Enabled || ext.TLSIssuer != platformTLSIssuer || ext.NodeID == "" {
			skip[key] = true
			continue
		}
		if env, err := osx.Environment(ctx, in.EnvironmentID); err == nil && env.Kind != core.EnvProduction {
			// External access is production-only: a preview instance of the same service does
			// not make it live.
			continue
		}
		svc, err := osx.Service(ctx, in.ServiceID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				skip[key] = true
				continue
			}
			return nil, err
		}
		// A replicated Redis in forwarder mode has no proxy instance (the node's dataplane
		// terminates TLS): it is discovered through any live member, with an empty proxy list.
		// It still wants its DNS record and certificate, and is rotated through the node's
		// east-west set instead of external_tls_rotate. Any other database is only live
		// through its proxy, as before: a member alone says nothing about the listener.
		if !isProxy && !usesForwarder(svc) {
			continue
		}
		entry := platformExternalAccess{
			orgID: in.OrgID, serviceID: in.ServiceID, environmentID: in.EnvironmentID,
			kind: svc.Source.DatabaseKind, tlsCertPEM: ext.TLSCertPEM, nodeID: ext.NodeID, multiIngress: ext.MultiIngress,
		}
		if isProxy {
			entry.proxies = []core.Instance{in}
		}
		byKey[key] = len(out)
		out = append(out, entry)
	}
	return out, nil
}

// DBCertificateNeeded implements certs.Config.DBCertificateNeeded: whether any database external
// access currently wants the shared *.db.<BaseDomain> certificate. Errors are logged and treated
// as "not needed" - certs.Manager.SetDBCertificate (the platform admin's explicit toggle) is the
// reliable way to keep the certificate requested regardless of this signal.
func (o *Orchestrator) DBCertificateNeeded(ctx context.Context) bool {
	accesses, err := o.platformExternalAccesses(ctx)
	if err != nil {
		o.log.Warn("list platform database external access", "err", err)
		return false
	}
	return len(accesses) > 0
}

// OnDBCertificate implements certs.Config.OnDBCertificate: after every issuance and renewal of
// the shared *.db.<BaseDomain> certificate, hot-reload every platform-issuer proxy. It is handed
// only the certificate (core.Certificate), never the private key (certs keeps that to itself);
// the key is read back through externalTLSDeps.dbCert, the same source externalTLS uses, so the
// two paths can never disagree about which certificate is current.
func (o *Orchestrator) OnDBCertificate(ctx context.Context, cert core.Certificate) error {
	o.reconcileDBProxies(ctx)
	return nil
}

// reconcileDBProxies is OnDBCertificate's shared body: rotate every platform-issuer proxy to the
// current certificate, skipping services still in backoff and ones whose row already carries
// that certificate (rotateDBProxies persists it on success, so a repeat call - another renewal
// cycle that changed nothing, or a proxy a deployment already brought current - is then a cheap
// no-op rather than a redundant rotate and key rewrite). A service whose rotate fails is backed
// off (5 min, doubling, capped at 24 h) and gets a timeline event; ensureProxies' own fingerprint
// comparison (cluster.go) is the fallback once a real deployment runs, so nothing here ever
// queues one itself.
func (o *Orchestrator) reconcileDBProxies(ctx context.Context) {
	o.reconcileDBProxiesFiltered(ctx, nil)
}

// retryDBCertBackoff is dbCertRetryLoop's body. Unlike reconcileDBProxies, it only looks at
// services that already have a dbCertBackoff record - a previous rotate attempt failed - so a
// quiet period between certificate renewals (the common case) does not re-list every live
// platform-issuer proxy and re-check its certificate on every tick for nothing.
func (o *Orchestrator) retryDBCertBackoff(ctx context.Context) {
	o.dbCertMu.Lock()
	empty := len(o.dbCertBackoff) == 0
	o.dbCertMu.Unlock()
	if empty {
		return
	}
	o.reconcileDBProxiesFiltered(ctx, func(key string) bool {
		o.dbCertMu.Lock()
		_, inBackoff := o.dbCertBackoff[key]
		o.dbCertMu.Unlock()
		return inBackoff
	})
}

// reconcileDBProxiesFiltered is the shared body behind reconcileDBProxies and
// retryDBCertBackoff. only, when non-nil, restricts which "org|service" keys are considered.
func (o *Orchestrator) reconcileDBProxiesFiltered(ctx context.Context, only func(key string) bool) {
	deps := o.externalTLSDeps
	if deps.dbCert == nil {
		return
	}
	certPEM, keyPEM, err := deps.dbCert(ctx)
	if err != nil {
		if !errors.Is(err, core.ErrNotFound) {
			o.log.Warn("read the platform database certificate", "err", err)
		}
		return
	}
	defer clear(keyPEM)
	accesses, err := o.platformExternalAccesses(ctx)
	if err != nil {
		o.log.Warn("list platform database external access", "err", err)
		return
	}
	now := o.cfg.Now()
	for _, a := range accesses {
		key := a.orgID + "|" + a.serviceID
		if only != nil && !only(key) {
			continue
		}
		if a.tlsCertPEM == certPEM {
			// Already current: nothing to rotate. Clears a stale backoff record too, e.g. a
			// deployment already wrote this certificate while the service was waiting out its
			// retry backoff.
			o.dbCertMu.Lock()
			delete(o.dbCertBackoff, key)
			o.dbCertMu.Unlock()
			continue
		}
		o.dbCertMu.Lock()
		bs, inBackoff := o.dbCertBackoff[key]
		o.dbCertMu.Unlock()
		if inBackoff && now.Before(bs.next) {
			continue
		}
		if err := o.rotateDBProxies(ctx, a, certPEM, keyPEM); err != nil {
			o.dbCertBackoffFail(ctx, a, now, err)
			continue
		}
		o.dbCertMu.Lock()
		delete(o.dbCertBackoff, key)
		o.dbCertMu.Unlock()
	}
}

// dbCertBackoffState is one service's retry state (reconcileDBProxies).
type dbCertBackoffState struct {
	fails int
	next  time.Time
}

const (
	dbCertBackoffStart = 5 * time.Minute
	dbCertBackoffMax   = 24 * time.Hour
)

func (o *Orchestrator) dbCertBackoffFail(ctx context.Context, a platformExternalAccess, now time.Time, err error) {
	key := a.orgID + "|" + a.serviceID
	o.dbCertMu.Lock()
	fails := o.dbCertBackoff[key].fails + 1
	wait := dbCertBackoffStart << min(fails-1, 8) // 5 min, 10, 20, ... capped below anyway
	if wait > dbCertBackoffMax || wait <= 0 {
		wait = dbCertBackoffMax
	}
	o.dbCertBackoff[key] = dbCertBackoffState{fails: fails, next: now.Add(wait)}
	o.dbCertMu.Unlock()
	o.log.Warn("hot-reload the database external TLS certificate", "org", a.orgID, "service", a.serviceID, "err", err, "retry_in", wait)
	o.serviceEvent(ctx, a.orgID, a.serviceID, a.environmentID,
		fmt.Sprintf("The database's external TLS certificate could not be hot-reloaded on its proxy (%s); it is retried in the background and replaced on the next deployment if the retries do not catch up.", humanize(err)))
}

// serviceEvent writes a timeline entry on the service's current live deployment, for a
// background reconciliation hook that has no deployment of its own (unlike run.event). Nothing
// is written without one (nothing live to show the note against).
func (o *Orchestrator) serviceEvent(ctx context.Context, orgID, serviceID, environmentID, msg string) {
	osx := o.store.Org(orgID)
	live, err := osx.LiveDeployment(ctx, serviceID, environmentID)
	if err != nil || live == nil {
		return
	}
	o.event(ctx, osx, live.ID, live.Status, msg)
}

// rotateDBProxies sends external_tls_rotate to every node running a's proxy, then persists the
// rotated certificate on a's row so ensureProxies' fingerprint comparison (cluster.go) and the
// next deployment agree the proxy is current. All proxies must succeed before the row is
// updated: a partial rotate would otherwise look complete to a later run.
func (o *Orchestrator) rotateDBProxies(ctx context.Context, a platformExternalAccess, certPEM string, keyPEM []byte) error {
	files, err := tlsProxyFiles(a.kind, []byte(certPEM), keyPEM)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(files)
	if err != nil {
		return err
	}
	if len(payload) > 64<<10 {
		return errors.New("certificate files too large for a hot reload")
	}
	for _, inst := range a.proxies {
		cctx, cancel := context.WithTimeout(ctx, controlTimeout)
		_, err := o.call(cctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DatabaseControl{DatabaseControl: &agentpb.DatabaseControl{
			ContainerId: inst.ContainerID, InstanceId: inst.ID, OrgId: inst.OrgID, ServiceId: inst.ServiceID, EnvironmentId: inst.EnvironmentID,
			Kind: a.kind, Op: "external_tls_rotate", Position: string(payload),
		}}})
		cancel()
		if err != nil {
			return fmt.Errorf("node %s: %w", inst.NodeID, err)
		}
	}
	// Without a proxy the dataplane of the database's node serves the port: it takes the
	// certificate from the row with the node's next east-west set (asked for right after).
	defer func() {
		if t, ok := o.router.(interface{ TriggerEastWest() }); ok && len(a.proxies) == 0 {
			t.TriggerEastWest()
		}
		// Multi-ingress listeners carry the certificate from the same row: renew them too.
		if t, ok := o.ingress.(interface{ Trigger() }); ok && a.multiIngress {
			t.Trigger()
		}
	}()
	return o.store.Tx(ctx, func(tx store.Store) error {
		osx := tx.Org(a.orgID)
		latest, err := osx.ExternalAccess(ctx, a.serviceID)
		if err != nil {
			return err
		}
		if !latest.Enabled || latest.TLSIssuer != platformTLSIssuer {
			// Changed since discovery (disabled, or back to self-signed): nothing to persist,
			// not an error - the next reconcile sees the new state.
			return nil
		}
		if err := dbexternal.SealKey(o.secrets, a.orgID, latest, keyPEM); err != nil {
			return err
		}
		latest.TLSCertPEM = certPEM
		return osx.SetExternalAccess(ctx, latest)
	})
}

// DBRecordsWanted implements certs.Config.DBRecordsWanted: the full set of DNS A records
// (hostname under db.<BaseDomain> -> IPv4) every platform-issuer external access currently
// wants. certs.Manager.Sync reconciles the platform's default DNS provider to match it (it owns
// upsert/delete and the provider call); this only computes the wanted state.
func (o *Orchestrator) DBRecordsWanted(ctx context.Context) (map[string]string, error) {
	deps := o.externalTLSDeps
	if deps.baseDomain == "" {
		return nil, nil
	}
	accesses, err := o.platformExternalAccesses(ctx)
	if err != nil {
		return nil, err
	}
	want := map[string]string{}
	for _, a := range accesses {
		osx := o.store.Org(a.orgID)
		org, err := osx.Get(ctx)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			return nil, err
		}
		svc, err := osx.Service(ctx, a.serviceID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			return nil, err
		}
		host, err := dbexternal.PlatformHost(deps.baseDomain, org.Slug, svc.DNSLabel)
		if err != nil {
			continue
		}
		// Multi-ingress (§14): the first ingress node, in the owner's order, that is confirmed
		// listening and passing its end-to-end check; none ready (or no readiness source): the
		// database's own node below, as without the mode. One A record per host, so this is a
		// preference with failover, not load balancing.
		if a.multiIngress && o.ingress != nil {
			if ip := o.firstReadyIngressIP(ctx, a, host); ip != "" {
				want[host] = ip
				continue
			}
		}
		// The external port is published only on ext.NodeID (a cluster's pinned node), not
		// necessarily on proxies[0]: AllLiveInstances can return a clustered database's proxy
		// instances in any order, and a non-pinned member does not listen on the external port
		// at all. a.nodeID carries ext.NodeID straight from platformExternalAccesses.
		node, err := o.store.System().Node(ctx, a.nodeID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if ip := o.nodeDNSIP(a, host, node); ip != "" {
			want[host] = ip
		}
	}
	return want, nil
}

// IngressReadiness says which of a multi-ingress database's ingress nodes are confirmed serving
// (dbingress.Manager.ReadyNodes), in the owner's preference order.
type IngressReadiness interface {
	ReadyNodes(serviceID string) []string
}

// SetIngressReadiness wires the multi-ingress state DBRecordsWanted publishes from; nil: ingress
// nodes are never published (the database's own node is).
func (o *Orchestrator) SetIngressReadiness(r IngressReadiness) { o.ingress = r }

func (o *Orchestrator) firstReadyIngressIP(ctx context.Context, a platformExternalAccess, host string) string {
	for _, id := range o.ingress.ReadyNodes(a.serviceID) {
		node, err := o.store.System().Node(ctx, id)
		if err != nil {
			continue
		}
		if ip := o.nodeDNSIP(a, host, node); ip != "" {
			return ip
		}
	}
	return ""
}

// nodeDNSIP is the IPv4 an A record for a database's host points at node with, "" when there is
// none to write: its admin-set public address when that is an IP, else the one its agent reports.
func (o *Orchestrator) nodeDNSIP(a platformExternalAccess, host string, node *core.Node) string {
	ip := node.PublicIP
	if node.PublicAddress != "" {
		// A domain name, not an IP: there is nothing to write an A record to, and no way to
		// guess one; the operator CNAMEs it themselves (§4.3).
		if net.ParseIP(node.PublicAddress) == nil {
			o.log.Warn("database platform DNS record: node's public address is a hostname, not an IP; CNAME it to the platform ingress yourself",
				"org", a.orgID, "service", a.serviceID, "host", host, "node", node.ID, "public_address", node.PublicAddress)
			return ""
		}
		ip = node.PublicAddress
	}
	return ip
}

// dbCertRetryLoop periodically retries a platform-issuer database's hot reload after it failed
// (reconcileDBProxies skips anything still in backoff, so a short interval here is cheap). A
// panel restart loses the in-memory backoff state - the retry simply starts fresh, and
// ensureProxies' fingerprint comparison is the backstop regardless.
func (o *Orchestrator) dbCertRetryLoop(ctx context.Context) {
	if o.cfg.DBCertRetry < 0 {
		return
	}
	t := time.NewTicker(o.cfg.DBCertRetry)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		o.retryDBCertBackoff(ctx)
	}
}
