package meshadmin

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/headscale"
	"github.com/evumi/berth/internal/panel/maintenance"
	"github.com/evumi/berth/internal/panel/mesh"
)

var ctx = context.Background()

func TestLoadPrecedence(t *testing.T) {
	stored := func(env string) *fakeStore {
		st := &fakeStore{kv: map[string][]byte{}}
		if err := storeKey(ctx, st, fakeSealer{}, "stored-key", keyRecord{EnvHash: hashKey(env)}); err != nil {
			t.Fatal(err)
		}
		return st
	}
	withConf := stored("")
	if err := save(ctx, withConf, keyConfig, configRecord{Domain: "mesh.example.com", Cert: "ab"}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name                   string
		st                     *fakeStore
		url, login             string
		flagged                bool
		env                    string
		source, wantURL, wantL string
		key, keySource         string
	}{
		{name: "nothing", st: &fakeStore{kv: map[string][]byte{}}},
		{name: "a key alone is no mesh", st: &fakeStore{kv: map[string][]byte{}}, env: "k"},
		{name: "flags", st: &fakeStore{kv: map[string][]byte{}}, url: "http://127.0.0.1:8085", login: "https://m.example.com", flagged: true, env: "k", source: "flags", wantURL: "http://127.0.0.1:8085", wantL: "https://m.example.com", key: "k", keySource: "environment"},
		{name: "login defaults to the URL", st: &fakeStore{kv: map[string][]byte{}}, url: "https://m.example.com", flagged: true, env: "k", source: "flags", wantURL: "https://m.example.com", wantL: "https://m.example.com", key: "k", keySource: "environment"},
		{name: "a rotated key replaces the environment's", st: stored("k"), url: "https://m.example.com", flagged: true, env: "k", source: "flags", wantURL: "https://m.example.com", wantL: "https://m.example.com", key: "stored-key", keySource: "database"},
		{name: "the environment's variable was removed", st: stored("k"), url: "https://m.example.com", flagged: true, source: "flags", wantURL: "https://m.example.com", wantL: "https://m.example.com", key: "stored-key", keySource: "database"},
		{name: "an admin set another key later", st: stored("k"), url: "https://m.example.com", flagged: true, env: "newer", source: "flags", wantURL: "https://m.example.com", wantL: "https://m.example.com", key: "newer", keySource: "environment"},
		{name: "set up from the page", st: withConf, source: "database", wantURL: "https://mesh.example.com", wantL: "https://mesh.example.com", key: "stored-key", keySource: "database"},
		{name: "flags win over the page", st: withConf, url: "https://other.example.com", flagged: true, source: "flags", wantURL: "https://other.example.com", wantL: "https://other.example.com", key: "stored-key", keySource: "database"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, err := Load(ctx, tt.st, fakeSealer{}, tt.url, tt.login, tt.flagged, tt.env)
			if err != nil {
				t.Fatal(err)
			}
			if s.Source != tt.source || s.URL != tt.wantURL || s.LoginServer != tt.wantL || s.APIKey != tt.key || s.KeySource != tt.keySource {
				t.Fatalf("got %+v", s)
			}
		})
	}
}

func TestExternalStatus(t *testing.T) {
	e := newEnv(t, false)
	s := e.check()
	if s.Mode != ModeExternal || s.ConfigSource != "flags" || s.Health != HealthOK || s.Version != "0.29.6" || s.NodesOnline != 2 || s.NodesTotal != 2 || s.MemoryMB == nil || *s.MemoryMB != 41 {
		t.Fatalf("%+v", s)
	}
	if s.Adoption == nil || !s.Adoption.Available || len(s.Adoption.Reasons) != 0 || s.Upgrade.Available || s.APIKey.Source != "environment" || s.APIKey.Rotates || s.APIKey.ExpiresAt == nil {
		t.Fatalf("adoption %+v upgrade %+v key %+v", s.Adoption, s.Upgrade, s.APIKey)
	}
	if len(s.Certificates) != 1 || s.Certificates[0].Host != "mesh.example.com" {
		t.Fatalf("%+v", s.Certificates)
	}
	if got := issueCodes(s); !slices.Equal(got, []string{IssueHoldTailscale, IssueInsecure}) {
		t.Fatalf("issues %v", got)
	}
	// Nothing on an operator's own Headscale is ever changed.
	for name, f := range map[string]func() error{
		"upgrade":  func() error { _, err := e.m.Upgrade(ctx, "a"); return err },
		"rollback": func() error { _, err := e.m.Rollback(ctx, "a"); return err },
		"restart":  func() error { _, err := e.m.Restart(ctx, "a"); return err },
		"cert":     func() error { _, err := e.m.SetCertificate(ctx, CertBerth, "a"); return err },
		"key":      func() error { _, err := e.m.RotateKey(ctx, "a"); return err },
		"release":  func() error { _, err := e.m.Release(ctx, "a"); return err },
	} {
		t.Run(name, func(t *testing.T) { refusedWith(t, f(), "not_managed") })
	}
	for _, c := range e.box.calls {
		if c != "describe" {
			t.Fatalf("unexpected call %q", c)
		}
	}
}

func TestAdoptionReasons(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(*env)
		want  []string
	}{
		{"missing", func(e *env) { e.box.desc = headscale.Description{Container: "berth-headscale"} }, []string{"not_found"}},
		{"stopped", func(e *env) { e.box.desc.Running = false }, []string{"not_running"}},
		{"another instance", func(e *env) { e.box.desc.PublicKey = "mkey:bb" }, []string{"not_same_instance"}},
		{"unknown identity", func(e *env) { e.box.desc.PublicKey = "" }, []string{"identity_unknown"}},
		{"root's findings", func(e *env) { e.box.desc.Problems = []Reason{why("not_sqlite", "x")} }, []string{"not_sqlite"}},
		{"another user", func(e *env) { e.hs.users = append(e.hs.users, mesh.User{ID: "2", Name: "family"}) }, []string{"foreign_users"}},
		{"another node", func(e *env) {
			e.hs.nodes = append(e.hs.nodes, mesh.Node{ID: "9", IPAddresses: []string{"100.64.0.9"}, User: &mesh.User{Name: "family"}})
		}, []string{"foreign_nodes"}},
		{"agent away", func(e *env) { e.box.offline = true }, []string{"agent_offline"}},
		{"old agent", func(e *env) { e.box.old = true }, []string{"agent_too_old"}},
		{"podman", func(e *env) { e.st.nodes[0].ContainerEngine = "podman" }, []string{"podman"}},
		{"no agent there", func(e *env) { e.st.nodes[0].ID = "x" }, []string{"no_control_node"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, false)
			tt.setup(e)
			s := e.check()
			if got := codes(s.Adoption.Reasons); !slices.Equal(got, tt.want) || s.Adoption.Available {
				t.Fatalf("got %v", got)
			}
			_, err := e.m.Adopt(ctx, "admin")
			refusedWith(t, err, tt.want[0])
			if e.status().Mode != ModeExternal {
				t.Fatal("it was taken over")
			}
		})
	}
}

func TestAdoptUpgradeRollbackRelease(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	s := e.status()
	if s.Mode != ModeManaged || s.CertMode != CertFiles || s.Drift != nil || !s.Upgrade.Available || len(s.Upgrade.Blocked) != 0 || len(s.Upgrade.RelayedNodes) != 1 || s.Upgrade.RelayedNodes[0].ID != "n2" {
		t.Fatalf("%+v %+v", s, s.Upgrade)
	}
	if _, err := e.m.Adopt(ctx, "admin"); err == nil {
		t.Fatal("adopted twice")
	}

	e.box.step = ends(3, headscale.StateDone, "fp2", func(j *headscale.Journal) {
		j.From, j.To = "0.29.6", core.HeadscaleVersion
		j.Missing = []headscale.MeshNode{{ID: 2, Name: "w", IPs: []string{"100.64.0.2"}}}
		e.box.desc.Version = core.HeadscaleVersion
		e.box.desc.Previous = &headscale.Previous{Version: "0.29.6", Until: time.Now().Add(time.Hour)}
		e.hs.mu.Lock()
		e.hs.version = core.HeadscaleVersion
		e.hs.nodes[1].Online = false
		e.hs.mu.Unlock()
	})
	if _, err := e.m.Upgrade(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	if e.lock.Holder() != maintenance.Headscale || !e.m.Busy() || e.status().Health != HealthUnknown {
		t.Fatal("the operation holds nothing back")
	}
	_, err := e.m.Restart(ctx, "admin")
	refusedWith(t, err, "operation_running")
	o := e.ended()
	if o.State != OpDone || o.From != "0.29.6" || o.To != core.HeadscaleVersion || len(o.MissingNodes) != 1 || o.MissingNodes[0] != (NodeRef{ID: "n2", Name: "worker"}) {
		t.Fatalf("%+v", o)
	}
	if e.box.in("upgrade").Fingerprint != "fp1" || e.box.in("upgrade").ID != o.ID {
		t.Fatalf("%+v", e.box.in("upgrade"))
	}
	s = e.check()
	if s.Drift != nil || s.Version != core.HeadscaleVersion || s.Upgrade.Available || !slices.Contains(codes(s.Upgrade.Blocked), "already_current") || s.Upgrade.Previous != "0.29.6" || !slices.Contains(issueCodes(s), IssueNodesMissing) {
		t.Fatalf("%+v issues %v", s, issueCodes(s))
	}
	e.hs.nodes[1].Online = true
	if s = e.check(); slices.Contains(issueCodes(s), IssueNodesMissing) {
		t.Fatal("the node is back")
	}
	_, err = e.m.Upgrade(ctx, "admin")
	refusedWith(t, err, "already_current")

	e.box.step = ends(2, headscale.StateDone, "fp1", func(j *headscale.Journal) {
		j.From, j.To = core.HeadscaleVersion, "0.29.6"
		e.box.desc.Version, e.box.desc.Previous = "0.29.6", nil
	})
	if _, err := e.m.Rollback(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	if o := e.ended(); o.State != OpDone || o.Kind != OpRollback || o.To != "0.29.6" {
		t.Fatalf("%+v", o)
	}
	_, err = e.m.Rollback(ctx, "admin")
	refusedWith(t, err, "no_previous")

	if s, err := e.m.Release(ctx, "admin"); err != nil || s.Mode != ModeExternal || s.CertMode != "" {
		t.Fatalf("%+v %v", s, err)
	}
	want := []string{"mesh.adopted", "mesh.upgrade_started", "mesh.upgrade_finished", "mesh.rollback_started", "mesh.rollback_finished", "mesh.released"}
	if got := e.actions(); !slices.Equal(got, want) {
		t.Fatalf("audit %v", got)
	}
}

func TestOperationEndings(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(*env)
		state string
		err   string
	}{
		{"rolled back", func(e *env) {
			e.box.step = ends(2, headscale.StateRolledBack, "fp1", func(j *headscale.Journal) { j.Error = "the nodes did not come back" })
		}, OpRolledBack, "the nodes did not come back"},
		{"failed", func(e *env) {
			e.box.step = ends(2, headscale.StateFailed, "", func(j *headscale.Journal) { j.Error = "no space" })
		}, OpFailed, "no space"},
		{"refused by root", func(e *env) { e.box.fail["upgrade"] = errors.New("the program differs") }, OpFailed, "the program differs"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, false)
			e.check()
			e.adopt()
			tt.setup(e)
			if _, err := e.m.Upgrade(ctx, "admin"); err != nil {
				t.Fatal(err)
			}
			o := e.ended()
			if o.State != tt.state || !strings.Contains(o.Error, tt.err) {
				t.Fatalf("%+v", o)
			}
			if !slices.Contains(issueCodes(e.status()), IssueUpgradeFailed) {
				t.Fatal("no issue")
			}
			if a := condition(e.m.Alerts(), alerts.KindMeshUpgradeFailed); !a.Active {
				t.Fatalf("%+v", a)
			}
			if e.status().Drift != nil {
				t.Fatal("it is still the container on record")
			}
		})
	}
}

// fast is a clock on which every look takes a second.
func fast() func() time.Time {
	var n atomic.Int64
	return func() time.Time { return time.Now().Add(time.Duration(n.Add(1)) * time.Second) }
}

func condition(cs []alerts.MeshCondition, kind string) alerts.MeshCondition {
	for _, c := range cs {
		if c.Kind == kind {
			return c
		}
	}
	return alerts.MeshCondition{Kind: "missing"}
}

func TestOperationThatNeverStarted(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	e.box.dontStart = true
	e.m.cfg.Now = fast()
	if _, err := e.m.Restart(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	if o := e.ended(); o.State != OpFailed || !strings.Contains(o.Error, "did not start") {
		t.Fatalf("%+v", o)
	}
}

func TestPanelRestartsDuringAnUpgrade(t *testing.T) {
	e := newEnv(t, false)
	e.run()
	e.until("the first check", func() bool { return e.status().Adoption.Available })
	e.adopt()
	if _, err := e.m.Upgrade(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	e.until("it runs", func() bool { return e.box.count("status") > 2 })
	e.start(false)
	if e.lock.Holder() != maintenance.Headscale {
		t.Fatal("the new process does not hold the lock from the start")
	}
	if e.status().Operation.State != OpRunning {
		t.Fatal("the operation was forgotten")
	}
	e.box.mu.Lock()
	e.box.step = ends(1, headscale.StateDone, "fp2", nil)
	e.box.mu.Unlock()
	e.run()
	if o := e.ended(); o.State != OpDone {
		t.Fatalf("%+v", o)
	}
	if n := e.box.count("upgrade"); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	if s := e.check(); s.Drift != nil {
		t.Fatalf("%+v", s.Drift)
	}
}

func TestInterruptedOperationIsRecoveredOnce(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	n := 0
	e.box.step = func(m *machine) {
		m.journal.Interrupted = true
		if n++; n > 5 {
			m.journal.State, m.journal.Interrupted, m.journal.Error = headscale.StateRolledBack, false, "it was interrupted"
		}
	}
	if _, err := e.m.Upgrade(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	if o := e.ended(); o.State != OpRolledBack {
		t.Fatalf("%+v", o)
	}
	if n := e.box.count("recover"); n != 1 {
		t.Fatalf("recovered %d times", n)
	}
}

// The panel gave up on an agent that was away; the machine finished meanwhile.
func TestResultSeenLater(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	var skew atomic.Int64
	e.m.cfg.Now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	e.box.step = func(m *machine) { m.fail["status"] = errors.New("not connected") }
	if _, err := e.m.Upgrade(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	e.until("it runs", func() bool { return e.box.count("status") > 3 })
	skew.Store(int64(time.Hour))
	if o := e.ended(); o.State != OpFailed || !strings.Contains(o.Error, "unknown") {
		t.Fatalf("%+v", o)
	}
	e.box.mu.Lock()
	delete(e.box.fail, "status")
	ends(1, headscale.StateDone, "fp2", nil)(e.box)
	e.box.mu.Unlock()
	if s := e.check(); s.Drift != nil || s.Operation.State != OpDone {
		t.Fatalf("drift %+v operation %+v", s.Drift, s.Operation)
	}
}

func TestDrift(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	e.box.desc.Fingerprint = "other"
	_, err := e.m.Upgrade(ctx, "admin")
	refusedWith(t, err, "drift")
	s := e.status()
	if s.Drift == nil || s.Drift.Code != "drift" || !slices.Contains(codes(s.Upgrade.Blocked), "drift") || e.box.count("upgrade") != 0 {
		t.Fatalf("%+v", s)
	}
	e.adopt()
	if s := e.status(); s.Drift != nil || s.Mode != ModeManaged {
		t.Fatalf("%+v", s)
	}
}

func TestMaintenanceExcludes(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	for holder, code := range map[string]string{maintenance.PanelUpgrade: "panel_updating", maintenance.Agents: "agents_updating", maintenance.PanelMove: "panel_moving"} {
		release, err := e.lock.Acquire(holder)
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.m.Upgrade(ctx, "a")
		refusedWith(t, err, code)
		if !slices.Contains(codes(e.status().Upgrade.Blocked), code) {
			t.Fatalf("%s is not shown", code)
		}
		release()
	}
	e.moving = true
	_, err := e.m.Upgrade(ctx, "a")
	refusedWith(t, err, "panel_moving")
	if e.lock.Holder() != "" {
		t.Fatal("the lock was kept")
	}
}

func TestRotateKey(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	s, err := e.m.RotateKey(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if s.APIKey.Source != "database" || !s.APIKey.Rotates || !strings.HasPrefix(s.APIKey.Prefix, "hskey-api-made") {
		t.Fatalf("%+v", s.APIKey)
	}
	// A panel put back to its former configuration still needs the environment's key.
	if len(e.hs.expired) != 0 {
		t.Fatalf("expired %v", e.hs.expired)
	}
	if raw := string(e.st.kv[keyAPIKey]); strings.Contains(raw, "secretsecret") {
		t.Fatal("the key is stored in the clear")
	}
	if !slices.Contains(issueCodes(s), IssueEnvKeyUnused) {
		t.Fatal("the unused variable is not pointed out")
	}
	first := e.m.settings.APIKey
	if _, err := e.m.RotateKey(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.hs.expired, []string{first}) {
		t.Fatalf("expired %v", e.hs.expired)
	}
	e.start(false)
	if s := e.check(); s.Health != HealthOK || s.APIKey.Source != "database" || s.APIKey.Error != "" {
		t.Fatalf("after a restart: %+v", s.APIKey)
	}
	for _, a := range e.audit {
		for _, v := range a.meta {
			if s, ok := v.(string); ok && strings.Contains(s, "secret") {
				t.Fatal("the audit log has the key")
			}
		}
	}
}

func TestRotateKeyWhenTheOldOneIsDead(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	e.hs.keys[envKey] = time.Now().Add(-time.Hour)
	if s := e.check(); s.Health != HealthOK || s.APIKey.Error == "" {
		t.Fatalf("a refused key is not an outage: %+v", s)
	}
	e.box.key = func() headscale.Key {
		k := "hskey-api-rootrootroot-secretsecret"
		e.hs.mu.Lock()
		defer e.hs.mu.Unlock()
		e.hs.add(k, time.Now().Add(time.Hour))
		return headscale.Key{Key: k, ExpiresAt: time.Now().Add(time.Hour)}
	}
	// Adoption compares users; that needs a key. The guard only compares the container.
	if _, err := e.m.RotateKey(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	if s := e.check(); s.APIKey.Error != "" || s.APIKey.Source != "database" {
		t.Fatalf("%+v", s.APIKey)
	}
}

func TestKeyRenewsByItself(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	e.m.maintain(ctx)
	if len(e.hs.ids) != 1 {
		t.Fatal("a key from the environment was replaced without being asked")
	}
	if _, err := e.m.RotateKey(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	e.m.maintain(ctx)
	if len(e.hs.ids) != 2 {
		t.Fatal("renewed too early")
	}
	e.m.cfg.Now = func() time.Time { return time.Now().Add(65 * 24 * time.Hour) }
	e.m.maintain(ctx)
	if len(e.hs.ids) != 3 || len(e.hs.expired) != 1 {
		t.Fatalf("keys %v expired %v", e.hs.ids, e.hs.expired)
	}
}

// An upgrade restarts the panel and the agent, so the first look often fails.
func TestAFailedLookIsRepeatedSoon(t *testing.T) {
	e := newEnv(t, false)
	at := time.Now()
	e.m.cfg.Now = func() time.Time { return at }
	e.box.offline = true
	e.m.check(ctx, false)
	at = at.Add(freshFor / 2)
	e.m.check(ctx, false)
	looks := e.box.count("describe")
	e.box.offline = false
	e.m.check(ctx, false) // the agent is back
	if n := e.box.count("describe"); n != looks+1 {
		t.Fatalf("%d looks, want %d", n, looks+1)
	}
	at = at.Add(2 * freshFor)
	e.m.check(ctx, false)
	if n := e.box.count("describe"); n != looks+1 {
		t.Fatalf("a look that worked was repeated (%d)", n)
	}
}

// An order can take minutes. Headscale serves all that time, so the mesh goes on.
func TestWaitingForACertificateIsNotBusy(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	e.addrs = []netip.Addr{netip.MustParseAddr("203.0.113.5")}
	if _, err := e.m.SetCertificate(ctx, CertBerth, "admin"); err != nil {
		t.Fatal(err)
	}
	e.check()
	if s := e.status(); e.m.Busy() || s.Health != HealthOK || s.Operation.State != OpRunning {
		t.Fatalf("busy %v, %+v", e.m.Busy(), s)
	}
}

func TestCertificateHandover(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	e.addrs = []netip.Addr{netip.MustParseAddr("198.51.100.7")}
	_, err := e.m.SetCertificate(ctx, CertBerth, "admin")
	refusedWith(t, err, "dns_not_here")
	e.addrs = []netip.Addr{netip.MustParseAddr("203.0.113.5")}

	e.certs.c.Error = "the CA refused"
	if _, err := e.m.SetCertificate(ctx, CertBerth, "admin"); err != nil {
		t.Fatal(err)
	}
	if o := e.ended(); o.State != OpFailed || !strings.Contains(o.Error, "the CA refused") || e.status().CertMode != CertFiles || e.box.count("cert") != 0 {
		t.Fatalf("%+v", o)
	}

	e.certs.next = new(testPair(t, "mesh.example.com", 90*24*time.Hour))
	e.box.step = ends(2, headscale.StateDone, "fp1", nil)
	if _, err := e.m.SetCertificate(ctx, CertBerth, "admin"); err != nil {
		t.Fatal(err)
	}
	if got := e.m.MeshHosts(); !slices.Equal(got, []string{"mesh.example.com"}) {
		t.Fatalf("hosts %v", got)
	}
	if o := e.ended(); o.State != OpDone {
		t.Fatalf("%+v", o)
	}
	if in := e.box.in("cert"); in.KeyPEM == "" || in.InstalledCert != "" {
		t.Fatalf("%+v", in)
	}
	first, _ := leafSHA(e.certs.c.CertPEM)
	if s := e.status(); s.CertMode != CertBerth || !slices.Equal(e.m.MeshHosts(), []string{"mesh.example.com"}) {
		t.Fatalf("%+v", s)
	}
	if strings.Contains(string(e.st.kv[keyOperation]), "PRIVATE") {
		t.Fatal("the private key is in the stored operation")
	}

	// A renewal waits for the update window…
	e.check()
	e.certs.c = testPair(t, "mesh.example.com", 90*24*time.Hour)
	e.m.maintain(ctx)
	if n := e.box.count("cert"); n != 1 {
		t.Fatalf("installed outside the window (%d)", n)
	}
	// …but not when little time is left. Something else changed the file meanwhile.
	e.box.desc.CertServed.NotAfter = time.Now().Add(5 * 24 * time.Hour)
	e.check()
	e.box.step = ends(1, headscale.StateFailed, "", func(j *headscale.Journal) { j.Error, j.ErrorCode = "it was replaced", "cert_overwritten" })
	e.m.maintain(ctx)
	if o := e.ended(); o.State != OpFailed || e.box.in("cert").InstalledCert != first {
		t.Fatalf("%+v", o)
	}
	if !slices.Contains(issueCodes(e.status()), IssueCertOverwritten) {
		t.Fatal("not pointed out")
	}
	e.m.certTry = time.Time{}
	e.check()
	e.m.maintain(ctx)
	if n := e.box.count("cert"); n != 2 {
		t.Fatal("it fights with the other tool")
	}
	if s, err := e.m.SetCertificate(ctx, CertFiles, "admin"); err != nil || s.CertMode != CertFiles || slices.Contains(issueCodes(s), IssueCertOverwritten) {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestCertificateCannotBeTakenOver(t *testing.T) {
	for name, tt := range map[string]struct {
		code string
		f    func(*env)
	}{
		"derp":        {"derp_host", func(e *env) { e.m.cfg.PublicHosts = []string{"mesh.example.com", "derp.example.com"} }},
		"single file": {"single_file_mount", func(e *env) { e.box.desc.CertSingleFile = true }},
		"no acme":     {"no_acme", func(e *env) { e.m.cfg.Certs = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			tt.f(e)
			e.check()
			e.adopt()
			if s := e.status(); s.CertBerthBlocked == nil || s.CertBerthBlocked.Code != tt.code {
				t.Fatalf("%+v", s.CertBerthBlocked)
			}
			_, err := e.m.SetCertificate(ctx, CertBerth, "a")
			refusedWith(t, err, tt.code)
		})
	}
}

func TestRefusedKeyAndFailedRollbackAreIssues(t *testing.T) {
	e := newEnv(t, false)
	e.hs.keys[envKey] = time.Now().Add(-time.Hour)
	if s := e.check(); s.Health != HealthOK || !slices.Contains(issueCodes(s), IssueKeyRefused) {
		t.Fatalf("%s %v", s.Health, issueCodes(s))
	}
	e.hs.keys[envKey] = time.Now().Add(90 * 24 * time.Hour)
	if s := e.check(); slices.Contains(issueCodes(s), IssueKeyRefused) {
		t.Fatalf("%v", issueCodes(s))
	}
	at := time.Now()
	e.m.mu.Lock()
	e.m.op = &opRecord{Operation: Operation{Kind: OpRollback, State: OpFailed, From: "0.29.9", To: "0.29.6", FinishedAt: &at}}
	e.m.mu.Unlock()
	if got := issueCodes(e.status()); !slices.Contains(got, IssueRollbackFailed) || slices.Contains(got, IssueUpgradeFailed) {
		t.Fatalf("%v", got)
	}
}

func TestPreviousVersionIsRemovedInTime(t *testing.T) {
	e := newEnv(t, false)
	e.box.desc.Previous = &headscale.Previous{Version: "0.29.5", Until: time.Now().Add(time.Hour)}
	e.check()
	e.adopt()
	e.m.maintain(ctx)
	if e.box.count("cleanup") != 0 {
		t.Fatal("too early")
	}
	e.box.desc.Previous.Until = time.Now().Add(-time.Minute)
	e.check()
	e.m.maintain(ctx)
	if e.box.count("cleanup") != 1 || e.box.in("cleanup").UndoSetup {
		t.Fatal("not removed")
	}
}

func TestIssuesAndAlerts(t *testing.T) {
	e := newEnv(t, false)
	for _, c := range e.m.Alerts() {
		if !c.Unknown && c.Kind != alerts.KindMeshUpgradeFailed {
			t.Fatalf("before the first check: %+v", c)
		}
	}
	e.st.nodes[1].TailscaleVersion = "1.106.0"
	e.certEnd = time.Now().Add(2*24*time.Hour + time.Hour)
	e.hs.keys[envKey] = time.Now().Add(5*24*time.Hour + time.Hour)
	s := e.check()
	if got, want := issueCodes(s), []string{IssueVersionConflict, IssueInsecure, IssueCertExpiring, IssueKeyExpiring}; !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
	if s.Issues[0].Severity != SeverityCritical || s.Issues[0].Nodes[0].ID != "n2" || s.Issues[2].Severity != SeverityCritical || s.Issues[2].Params["days"] != "2" || s.Issues[3].Params["days"] != "5" {
		t.Fatalf("%+v", s.Issues)
	}
	as := e.m.Alerts()
	if c := condition(as, alerts.KindMeshVersionConflict); !c.Active || !slices.Equal(c.Nodes, []string{"worker"}) {
		t.Fatalf("%+v", c)
	}
	if c := condition(as, alerts.KindMeshCertExpiring); !c.Active || c.Host != "mesh.example.com" || int(c.DaysLeft) != 2 {
		t.Fatalf("%+v", c)
	}
	e.hs.down = true
	s = e.check()
	if s.Health != HealthDown || s.HealthSince == nil || !slices.Contains(issueCodes(s), IssueDown) || s.Version != "0.29.6" {
		t.Fatalf("%+v", s)
	}
	since := *s.HealthSince
	if s = e.check(); !s.HealthSince.Equal(since) {
		t.Fatal("the outage starts anew with every check")
	}
	if c := condition(e.m.Alerts(), alerts.KindMeshControlDown); !c.Active || !c.Since.Equal(since) {
		t.Fatalf("%+v", c)
	}
	e.hs.down = false
	e.check()
	if c := condition(e.m.Alerts(), alerts.KindMeshControlDown); c.Active || c.Unknown {
		t.Fatalf("the recovery is not told: %+v", c)
	}
	if got := newEnv(t, true).m.Alerts(); got == nil || len(got) != 0 {
		t.Fatalf("without a mesh: %v", got)
	}
}

func setupReady(t *testing.T) *env {
	e := newEnv(t, true)
	e.certs.next = new(testPair(t, "mesh.example.com", 90*24*time.Hour))
	e.addrs = []netip.Addr{netip.MustParseAddr("203.0.113.5")}
	e.box.desc = headscale.Description{Container: "berth-headscale"}
	e.box.key = func() headscale.Key {
		k := "hskey-api-setupsetup12-secretsecret"
		e.hs.mu.Lock()
		defer e.hs.mu.Unlock()
		e.hs.add(k, time.Now().Add(90*24*time.Hour))
		return headscale.Key{Key: k, ExpiresAt: time.Now().Add(90 * 24 * time.Hour)}
	}
	e.box.step = ends(2, headscale.StateDone, "fpnew", func(j *headscale.Journal) {
		j.PublicKey = "mkey:aa"
		e.box.desc = desc(core.HeadscaleVersion, "fpnew")
		e.hs.version = core.HeadscaleVersion
	})
	e.mesh.ready = false
	return e
}

func (e *env) restarts() int { e.mu.Lock(); defer e.mu.Unlock(); return e.restart }

func TestSetup(t *testing.T) {
	e := setupReady(t)
	s := e.check()
	if s.Mode != ModeDisabled || s.Setup == nil || s.Setup.Domain != "mesh.example.com" || s.Setup.PublicIP != "203.0.113.5" || len(s.Setup.Blocked) != 0 || s.Setup.TailscaleCommand != "" {
		t.Fatalf("%+v", s.Setup)
	}
	if _, err := e.m.Setup(ctx, "Mesh.Example.com.", "admin"); err != nil {
		t.Fatal(err)
	}
	e.until("the panel restarts", func() bool { return e.restarts() == 1 })
	if in := e.box.in("install"); in.Domain != "mesh.example.com" || in.KeyPEM == "" {
		t.Fatalf("%+v", in)
	}
	if o := e.status().Operation; o.State != OpRunning || o.Step != "restart" {
		t.Fatalf("%+v", o)
	}
	_, err := e.m.CancelSetup(ctx, "admin")
	refusedWith(t, err, "not_cancellable")

	e.start(true)
	if e.cfg.Settings.Source != "database" || e.cfg.Settings.Backend != "127.0.0.1:8085" || e.cfg.Settings.APIKey == "" {
		t.Fatalf("%+v", e.cfg.Settings)
	}
	e.run()
	e.until("it waits for the machine to join", func() bool { return e.status().Operation.Step == "join" })
	e.mesh.setReady(true)
	if o := e.ended(); o.State != OpDone {
		t.Fatalf("%+v", o)
	}
	if !e.box.in("cleanup").SetupDone {
		t.Fatal("the machine can still undo it")
	}
	s = e.check()
	if s.Mode != ModeManaged || s.CertMode != CertBerth || s.Drift != nil || !s.APIKey.Rotates || s.ConfigSource != "database" {
		t.Fatalf("%+v", s)
	}
}

func TestSetupIsTakenBack(t *testing.T) {
	gone := func(t *testing.T, e *env) {
		t.Helper()
		if !e.box.in("cleanup").UndoSetup {
			t.Fatal("what was installed is still there")
		}
		for _, k := range []string{keyConfig, keyManaged, keyAPIKey} {
			if _, ok := e.st.kv[k]; ok {
				t.Fatalf("%s is still stored", k)
			}
		}
	}
	t.Run("no certificate", func(t *testing.T) {
		e := setupReady(t)
		e.certs.next = &certs.MeshCertificate{Error: "port 80 is closed"}
		if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
			t.Fatal(err)
		}
		if o := e.ended(); o.State != OpFailed || !strings.Contains(o.Error, "port 80 is closed") || e.box.count("install") != 0 {
			t.Fatalf("%+v", o)
		}
		gone(t, e)
	})
	t.Run("cancelled while it waits for DNS", func(t *testing.T) {
		e := setupReady(t)
		e.addrs = nil
		if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
			t.Fatal(err)
		}
		e.until("the record is shown", func() bool { return e.status().Operation.DNS != nil })
		if d := e.status().Operation.DNS; *d != (DNSRecord{Name: "mesh.example.com", Type: "A", Value: "203.0.113.5"}) {
			t.Fatalf("%+v", d)
		}
		if _, err := e.m.CancelSetup(ctx, "admin"); err != nil {
			t.Fatal(err)
		}
		e.until("no operation is left", func() bool { return e.status().Operation == nil })
		if _, err := e.st.SystemSetting(ctx, keyOperation); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("still stored: %v", err)
		}
		gone(t, e)
		if _, err := e.m.CancelSetup(ctx, "admin"); !errors.Is(err, core.ErrConflict) {
			t.Fatal(err)
		}
	})
	t.Run("install fails", func(t *testing.T) {
		e := setupReady(t)
		e.box.step = ends(2, headscale.StateFailed, "", func(j *headscale.Journal) { j.Error = "port in use" })
		if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
			t.Fatal(err)
		}
		if o := e.ended(); o.State != OpFailed || e.restarts() != 0 {
			t.Fatalf("%+v", o)
		}
		gone(t, e)
	})
	t.Run("the machine does not join", func(t *testing.T) {
		e := setupReady(t)
		if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
			t.Fatal(err)
		}
		e.until("the panel restarts", func() bool { return e.restarts() == 1 })
		e.mesh.joinErr = "tailscaled is not running"
		e.start(true)
		e.m.cfg.Now = fast()
		e.run()
		e.until("the panel restarts without it", func() bool { return e.restarts() == 2 })
		if o := e.status().Operation; o.State != OpFailed || !strings.Contains(o.Error, "tailscaled is not running") {
			t.Fatalf("%+v", o)
		}
		gone(t, e)
		e.start(true)
		if s := e.check(); s.Mode != ModeDisabled || s.Operation.State != OpFailed || len(s.Setup.Blocked) != 0 {
			t.Fatalf("%+v", s)
		}
	})
	t.Run("nodes joined, so it stays", func(t *testing.T) {
		e := setupReady(t)
		if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
			t.Fatal(err)
		}
		e.until("the panel restarts", func() bool { return e.restarts() == 1 })
		e.mesh.joinErr = "tailscaled is not running"
		e.start(true)
		e.box.fail["cleanup"] = errors.New("nodes already joined this Headscale")
		e.m.cfg.Now = fast()
		e.run()
		if o := e.ended(); o.State != OpFailed || !strings.Contains(o.Error, "left in place") {
			t.Fatalf("%+v", o)
		}
		if _, ok := e.st.kv[keyConfig]; !ok || e.restarts() != 1 {
			t.Fatal("it was taken away")
		}
	})
}

func TestSetupCreatesTheRecord(t *testing.T) {
	e := setupReady(t)
	e.addrs = nil
	e.m.cfg.DNSManaged = func(context.Context, string) bool { return true }
	e.m.cfg.EnsureDNS = func(_ context.Context, host, ip string) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.dns, e.addrs = append(e.dns, host+"="+ip), []netip.Addr{netip.MustParseAddr(ip)}
		return nil
	}
	if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
		t.Fatal(err)
	}
	e.until("the panel restarts", func() bool { return e.restarts() == 1 })
	if !slices.Equal(e.dns, []string{"mesh.example.com=203.0.113.5"}) {
		t.Fatalf("%v", e.dns)
	}
}

func TestSetupBlocked(t *testing.T) {
	for name, tt := range map[string]struct {
		code string
		f    func(*env)
	}{
		"not an ingress": {"not_ingress", func(e *env) { e.st.nodes[0].Ingress = false }},
		"private only":   {"no_public_ip", func(e *env) { e.st.nodes[0].PublicIP = "10.0.0.4" }},
		"tailscale":      {"tailscale_missing", func(e *env) { e.box.setup.Tailscale = "" }},
		"in the way":     {"container_exists", func(e *env) { e.box.setup.Blocked = []Reason{why("container_exists", "x")} }},
		"agent away":     {"agent_offline", func(e *env) { e.box.offline = true }},
		"no acme":        {"no_acme", func(e *env) { e.m.cfg.Certs = nil }},
		"flags":          {"flags_set", func(e *env) { e.m.settings.Source = "flags" }},
		"a LAN":          {"private_network", func(e *env) { e.st.nodes[0].BackendIP = "10.10.0.10" }},
		"a LAN worker": {"private_network", func(e *env) {
			e.st.nodes = append(e.st.nodes, core.Node{ID: "n2", Name: "worker", BackendIP: "10.10.0.11"})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := setupReady(t)
			tt.f(e)
			_, err := e.m.Setup(ctx, "mesh.example.com", "a")
			refusedWith(t, err, tt.code)
			if e.box.count("install") != 0 || e.lock.Holder() != "" {
				t.Fatal("something was started")
			}
		})
	}
	e := setupReady(t)
	e.m.cfg.Reserved = func(context.Context, string) (string, error) { return "the panel uses this name", nil }
	_, err := e.m.Setup(ctx, "panel.example.com", "a")
	refusedWith(t, err, "domain_used")
	_, err = e.m.Setup(ctx, "not a name", "a")
	if !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("%v", err)
	}
	_, err = newEnv(t, false).m.Setup(ctx, "mesh.example.com", "a")
	refusedWith(t, err, "already_configured")
	// An address left from an earlier mesh is no private network.
	e = setupReady(t)
	e.st.nodes[0].BackendIP = "100.64.0.1"
	if _, err := e.m.Setup(ctx, "mesh.example.com", "a"); err != nil {
		t.Fatal(err)
	}
}
