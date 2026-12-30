package main

// ---------- the mesh's Headscale (internal/panel/meshadmin) ----------

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/maintenance"
	"github.com/evumi/berth/internal/panel/meshadmin"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/updates"
)

// applyMeshSettings makes c the panel's effective mesh configuration: the start-up flags, or
// without them the mesh set up from the page. Everything after it reads c.
func applyMeshSettings(ctx context.Context, c *config, st meshadmin.Store, box *secrets.Box) error {
	flagged := c.multi.headscaleURL != "" || c.multi.loginServer != "" || c.edge.headscaleHost != "" || c.edge.derpHost != "" || c.edge.headscaleBackend != ""
	set, err := meshadmin.Load(ctx, st, box, c.multi.headscaleURL, c.multi.loginServer, flagged, os.Getenv("BERTH_HEADSCALE_API_KEY"))
	if err != nil {
		return err
	}
	if set.Source == "database" {
		c.multi.headscaleURL, c.multi.loginServer = set.URL, set.LoginServer
		c.edge.headscaleHost, c.edge.headscaleBackend = set.Domain, set.Backend
	}
	c.mesh = set
	return nil
}

// programSHA256 hashes the panel's program again only when the file changed: a running operation
// asks every two seconds, and the program is large.
func programSHA256(path string) func() (string, error) {
	var mu sync.Mutex
	var last os.FileInfo
	var sum string
	return func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		// Before the content: a file replaced meanwhile is hashed again the next time.
		st, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		if last != nil && os.SameFile(last, st) && last.ModTime().Equal(st.ModTime()) && last.Size() == st.Size() {
			return sum, nil
		}
		if sum, err = fileSHA256(path); err != nil {
			last = nil
			return "", err
		}
		last = st
		return sum, nil
	}
}

type meshAdminDeps struct {
	db         *sqlite.DB
	box        *secrets.Box
	reg        *agentsrv.Registry
	mn         *multiNode
	metrics    meshadmin.Metrics
	certs      *certs.Manager // nil: --no-acme
	lock       *maintenance.Lock
	updates    *updates.Manager
	moving     func(context.Context) bool
	panelHosts func() []string
	exe        string
	restart    func()
	log        *slog.Logger
}

func newMeshAdmin(ctx context.Context, c config, d meshAdminDeps) (*meshadmin.Manager, error) {
	st := d.db.System()
	cfg := meshadmin.Config{
		Settings: c.mesh, Container: c.edge.container(), PublicHosts: nonEmpty(c.edge.headscaleHost, c.edge.derpHost), BaseDomain: c.baseDomain,
		PrivateNetwork: func(nodes []core.Node) bool { return len(nodes) > 1 },
		HTTPClient:     c.mesh.HTTPClient(), Store: st, Metrics: d.metrics, Seal: d.box, Agents: d.reg, IsControlNode: isControlNode,
		ProgramSHA256: programSHA256(d.exe),
		Maintenance:   d.lock, PanelMoving: d.moving,
		Window: func(ctx context.Context) bool {
			start, end := d.updates.Window(ctx)
			return updates.InWindow(time.Now(), start, end)
		},
		Reserved: func(ctx context.Context, host string) (string, error) {
			for _, h := range d.panelHosts() {
				if strings.EqualFold(h, host) {
					return "the panel already uses this name", nil
				}
			}
			domains, err := st.AllDomains(ctx)
			if err != nil {
				return "", fmt.Errorf("read the platform's domains: %w", err)
			}
			for _, dom := range domains {
				if strings.EqualFold(dom.Hostname, host) {
					return "a service already uses this name", nil
				}
			}
			return "", nil
		},
		Audit: platformAudit(d.db, d.log), Restart: d.restart, Log: d.log.With("component", "meshadmin"),
	}
	if d.mn.mesh != nil {
		cfg.Mesh = d.mn.mesh // not a nil pointer in an interface
	}
	resolver, err := certs.ResolverFromSpec(c.dnsCheckResolvers)
	if err != nil {
		return nil, err
	}
	cfg.Resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
		ans, err := resolver.Resolve(ctx, host, "A")
		if err != nil {
			return nil, err
		}
		return ans.Addrs, nil
	}
	if d.certs != nil {
		cfg.Certs, cfg.DNSManaged, cfg.EnsureDNS = d.certs, d.certs.MeshRecordManaged, d.certs.EnsureMeshRecord
	}
	m, err := meshadmin.New(ctx, cfg)
	if err != nil {
		return nil, errors.Join(errors.New("mesh settings"), err)
	}
	return m, nil
}
