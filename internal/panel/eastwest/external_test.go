package eastwest

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// extSecrets resolves the database password and seals TLS keys.
type extSecrets struct {
	pw  pwSecrets
	box *secrets.Box
}

func (e extSecrets) Resolve(ctx context.Context, os store.OrgStore, env, svc string) (map[string]string, []string, error) {
	return e.pw.Resolve(ctx, os, env, svc)
}
func (e extSecrets) SealCertKey(id string, key []byte) ([]byte, []byte, error) {
	return e.box.SealCertKey(id, key)
}
func (e extSecrets) OpenCertKey(id string, ct, nonce []byte) ([]byte, error) {
	return e.box.OpenCertKey(id, ct, nonce)
}

type extNodes struct {
	fwNodes
	tls map[string]bool
}

func (n extNodes) SupportsDBForwarderExternalTLS(id string) bool { return n.tls[id] }

// The external TLS port of a replicated Redis goes to the dataplane of its node: in that node's
// set only, with its allowlist, certificate and decrypted key, while no container holds the
// port, and only to an agent that serves external ports. The version never covers the key.
func TestManagerExternalListener(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	o := st.Org("org1")
	if err := o.CreateEnvironment(ctx, &core.Environment{ID: "env_prod", ProjectID: "prj1", Kind: core.EnvProduction}); err != nil {
		t.Fatal(err)
	}
	r := redisSvc("svc_r", "org1", "prj1", "cache")
	if err := o.CreateService(ctx, &r); err != nil {
		t.Fatal(err)
	}
	for _, i := range []core.Instance{member("m0", "org1", "svc_r", "env_prod", "nA", "100.64.0.1:32000", 0, core.InstanceHealthy),
		member("m1", "org1", "svc_r", "env_prod", "nB", "100.64.0.2:32001", 1, core.InstanceHealthy)} {
		if err := o.CreateInstance(ctx, &i); err != nil {
			t.Fatal(err)
		}
	}
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	sec := extSecrets{pw: pwSecrets{"svc_r|env_prod": "db-secret"}, box: box}
	a := &store.ExternalAccess{ServiceID: "svc_r", Enabled: true, TLS: true, Port: 26380, RequestedPort: 26380, NodeID: "nA", AllowCIDRs: []string{"203.0.113.0/24"}}
	if err := dbexternal.EnsureCertificate(sec, "org1", a, []string{"198.51.100.7"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := o.SetExternalAccess(ctx, a); err != nil {
		t.Fatal(err)
	}
	key, err := dbexternal.OpenKey(sec, "org1", a)
	if err != nil {
		t.Fatal(err)
	}
	fs := &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}}
	nd := extNodes{fwNodes: fwNodes{nodes: nodes{"nA", "nB"}, fw: map[string]bool{"nA": true, "nB": true}}, tls: map[string]bool{"nA": true, "nB": true}}
	m := New(st, fs, nd, Config{Log: quiet(), Secrets: sec})
	m.now = func() time.Time { return time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC) }
	ext := func(node string) *agentpb.ExternalTLSListener {
		for _, e := range fs.last(node).GetEnvs() {
			for _, s := range e.GetServices() {
				if x := s.GetRedis().GetExternal(); x != nil {
					return x
				}
			}
		}
		return nil
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	x := ext("nA")
	if x == nil || x.GetPort() != 26380 || strings.Join(x.GetAllowCidrs(), ",") != "203.0.113.0/24" || string(x.GetCertPem()) != a.TLSCertPEM || !bytes.Equal(x.GetKeyPem(), key) {
		t.Fatalf("listener %v", x)
	}
	if ext("nB") != nil {
		t.Fatal("another node got the external port")
	}
	set := fs.last("nA")
	h, _ := hashSet(set.GetEnvs(), false)
	if !strings.HasSuffix(set.GetVersion(), h[:12]) {
		t.Fatalf("version %s is not the hash without secrets", set.GetVersion())
	}
	for _, e := range set.GetEnvs() {
		e = withoutProbePasswords(e)
		for _, s := range e.GetServices() {
			if s.GetRedis().GetExternal().GetKeyPem() != nil {
				t.Fatal("key in the hashed form")
			}
		}
	}

	// A container that publishes the port (a legacy HAProxy proxy): the dataplane stands back.
	p := member("p0", "org1", "svc_r", "env_prod", "nA", "100.64.0.1:32100", -1, core.InstanceHealthy)
	if err := o.CreateInstance(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := o.HoldExternalPort(ctx, &store.ExternalHold{InstanceID: "p0", NodeID: "nA", Port: 26380, ContainerPort: 6380}); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if ext("nA") != nil {
		t.Fatal("listed while a container holds the port")
	}
	p.State = core.InstanceStopped
	if err := o.UpdateInstance(ctx, &p); err != nil {
		t.Fatal(err)
	}
	// An agent whose dataplane does not serve external ports gets none.
	nd.tls["nA"] = false
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if ext("nA") != nil {
		t.Fatal("listed for an agent without external TLS")
	}
	nd.tls["nA"] = true
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if ext("nA") == nil {
		t.Fatal("not listed once the proxy stopped")
	}
	// Turned off: gone at the next sync.
	a.Enabled = false
	if err := o.SetExternalAccess(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if ext("nA") != nil {
		t.Fatal("listed after access was turned off")
	}
	// Router capability passes through.
	if !(Router{EW: m}).SupportsExternalTLS("nA") {
		t.Fatal("router capability")
	}
}
