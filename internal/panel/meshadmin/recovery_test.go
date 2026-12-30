package meshadmin

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/headscale"
	"github.com/evumi/berth/internal/panel/maintenance"
)

// skewed is a clock the test moves.
func (e *env) skewed() *atomic.Int64 {
	var by atomic.Int64
	e.m.cfg.Now = func() time.Time { return time.Now().Add(time.Duration(by.Load())) }
	return &by
}

func (e *env) onBox(f func(*machine)) {
	e.box.mu.Lock()
	defer e.box.mu.Unlock()
	f(e.box)
}

// A set-up started the moment the cancelled one gives the lock back is not taken for it.
func TestSetupRightAfterACancelledOne(t *testing.T) {
	for range 30 {
		e := setupReady(t)
		e.addrs = nil
		if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
			t.Fatal(err)
		}
		first := e.status().Operation.ID
		started := make(chan error, 1)
		go func() {
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
				_, err := e.m.Setup(ctx, "mesh.example.com", "admin")
				if err == nil || !errors.Is(err, core.ErrConflict) {
					started <- err
					return
				}
			}
			started <- errors.New("never accepted")
		}()
		if _, err := e.m.CancelSetup(ctx, "admin"); err != nil {
			t.Fatal(err)
		}
		if err := <-started; err != nil {
			t.Fatal(err)
		}
		e.until("the second one waits for DNS", func() bool {
			o := e.status().Operation
			return o != nil && o.ID != first && o.DNS != nil
		})
		var stored *opRecord
		if err := load(ctx, e.st, keyOperation, &stored); err != nil || stored == nil || stored.ID == first || e.lock.Holder() != maintenance.Headscale {
			t.Fatalf("stored %+v %v, held by %q", stored, err, e.lock.Holder())
		}
		if _, err := e.m.CancelSetup(ctx, "admin"); err != nil {
			t.Fatal(err)
		}
		e.until("it is gone", func() bool { return e.status().Operation == nil && e.lock.Holder() == "" })
	}
}

func TestSetupWithoutAPrivateNetwork(t *testing.T) {
	e := setupReady(t)
	e.st.nodes = append(e.st.nodes, core.Node{ID: "n2", BackendIP: ""}, core.Node{ID: "n3", BackendIP: "127.0.0.1"})
	if s := e.check(); len(s.Setup.Blocked) != 0 {
		t.Fatalf("%+v", s.Setup.Blocked)
	}
}

func TestRefusedKeyAfterARestart(t *testing.T) {
	for _, tt := range []struct {
		name     string
		database bool
	}{{"kept in the database", true}, {"from the environment", false}} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, false)
			e.check()
			e.adopt()
			key := envKey
			if tt.database {
				if _, err := e.m.RotateKey(ctx, "admin"); err != nil {
					t.Fatal(err)
				}
				key = e.m.settings.APIKey
			}
			e.box.key = func() headscale.Key {
				k := "hskey-api-rootrootroot-secretsecret"
				e.hs.mu.Lock()
				defer e.hs.mu.Unlock()
				e.hs.add(k, time.Now().Add(keyValidity))
				return headscale.Key{Key: k, ExpiresAt: time.Now().Add(keyValidity)}
			}
			e.start(false)
			if tt.database && (e.status().APIKey.ExpiresAt == nil || e.status().APIKey.Prefix == "") {
				t.Fatal("what is known of the key is lost with a restart")
			}
			e.hs.keys[key] = time.Now().Add(-time.Hour)
			e.check()
			a := condition(e.m.Alerts(), alerts.KindMeshAPIKeyExpiring)
			if !a.Active || a.Unknown || a.DaysLeft >= 0 || !strings.Contains(a.Detail, "refuses") {
				t.Fatalf("%+v", a)
			}
			e.m.maintain(ctx)
			e.check()
			s, a := e.status(), condition(e.m.Alerts(), alerts.KindMeshAPIKeyExpiring)
			if !tt.database {
				if e.box.count("apikey") != 0 || s.APIKey.Error == "" || !a.Active {
					t.Fatalf("an environment's key is only reported: %+v", s.APIKey)
				}
				return
			}
			if s.APIKey.Error != "" || a.DaysLeft < 80 || a.Detail != "" {
				t.Fatalf("not renewed: %+v, alert %+v", s.APIKey, a)
			}
		})
	}
}

func TestReplacedKeysAreAllEnded(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	var old []string
	e.hs.keep = true
	for range 3 {
		if _, err := e.m.RotateKey(ctx, "admin"); err != nil {
			t.Fatal(err)
		}
		old = append(old, e.m.settings.APIKey)
	}
	e.hs.keep = false
	e.m.maintain(ctx)
	if !slices.Equal(e.hs.expired, old[:2]) {
		t.Fatalf("ended %v, want %v", e.hs.expired, old[:2])
	}
	e.m.maintain(ctx)
	if len(e.hs.expired) != 2 {
		t.Fatal("ended again")
	}
}

func TestRotationWaitsForAPanelMove(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	e.moving = true
	_, err := e.m.RotateKey(ctx, "admin")
	refusedWith(t, err, "panel_moving")
	// The move is prepared while the machine is looked at.
	var asked atomic.Int32
	e.m.cfg.PanelMoving = func(context.Context) bool { return asked.Add(1) > 1 }
	_, err = e.m.RotateKey(ctx, "admin")
	refusedWith(t, err, "panel_moving")
	if len(e.hs.ids) != 1 || e.lock.Holder() != "" {
		t.Fatalf("keys %v, held by %q", e.hs.ids, e.lock.Holder())
	}
}

// The agent is away when the key is made, as after a restart of the panel at that step.
func TestSetupWaitsForTheAgent(t *testing.T) {
	e := setupReady(t)
	done := e.box.step
	e.box.step = func(m *machine) {
		done(m)
		if m.journal.State == headscale.StateDone {
			m.offline = true
		}
	}
	if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
		t.Fatal(err)
	}
	e.until("it needs a key", func() bool { return e.status().Operation.Step == "api_key" })
	e.onBox(func(m *machine) { m.offline = false })
	e.until("the panel restarts", func() bool { return e.restarts() == 1 })
}

func TestLeftoverIsRemovedLater(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		e := setupReady(t)
		by := e.skewed()
		e.box.step = func(m *machine) {
			ends(1, headscale.StateDone, "fpnew", nil)(m)
			m.offline = true
			m.setup.Blocked = []Reason{why("container_exists", "x")}
		}
		if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
			t.Fatal(err)
		}
		e.until("it needs a key", func() bool { return e.status().Operation.Step == "api_key" })
		if cancel {
			if _, err := e.m.CancelSetup(ctx, "admin"); err != nil {
				t.Fatal(err)
			}
		} else {
			by.Add(int64(2 * agentWait))
		}
		e.until("nobody waits for the agent", func() bool { by.Add(int64(agentWait)); return e.status().Operation.State == OpFailed })
		o := e.ended()
		if !strings.Contains(o.Error, "could not be removed yet") {
			t.Fatalf("%+v", o)
		}
		// Another process of the panel, and the agent is back.
		e.start(true)
		e.onBox(func(m *machine) {
			m.offline, m.calls = false, nil
			m.setup.Blocked = []Reason{}
		})
		e.m.check(ctx, false)
		s := e.status()
		if e.box.calls[0] != "cleanup" || !e.box.in("cleanup").UndoSetup || len(s.Setup.Blocked) != 0 {
			t.Fatalf("calls %v, blocked %+v", e.box.calls, s.Setup.Blocked)
		}
		if cancel != (s.Operation == nil) || (!cancel && strings.Contains(s.Operation.Error, "removed")) {
			t.Fatalf("%+v", s.Operation)
		}
		e.m.lookForSetup(ctx)
		if n := e.box.count("cleanup"); n != 1 {
			t.Fatalf("removed %d times", n)
		}
	}
}

func TestLostStart(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(*env)
		state string
		err   string
	}{
		{"the answer is lost and the agent away", func(e *env) {
			e.box.lose = map[string]bool{"upgrade": true, "status": true}
			e.box.step = ends(8, headscale.StateDone, "fp2", nil)
			go func() {
				e.until("it asks", func() bool { return e.box.count("status") > 3 })
				e.onBox(func(m *machine) { m.lose["status"] = false })
			}()
		}, OpDone, ""},
		{"sent twice, so refused", func(e *env) {
			e.box.fail["upgrade"] = errors.New("another operation on Headscale is running")
			e.box.step = ends(3, headscale.StateDone, "fp2", nil)
			go func() {
				e.until("it was sent", func() bool { return e.box.count("upgrade") == 1 })
				id := e.box.in("upgrade").ID
				e.onBox(func(m *machine) {
					m.journal = &headscale.Journal{ID: id, State: headscale.StateRunning, Before: "fp1"}
				})
			}()
		}, OpDone, ""},
		{"refused", func(e *env) { e.box.fail["upgrade"] = errors.New("the program differs") }, OpFailed, "the program differs"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, false)
			e.check()
			e.adopt()
			e.m.cfg.Poll = 20 * time.Millisecond
			tt.setup(e)
			if _, err := e.m.Upgrade(ctx, "admin"); err != nil {
				t.Fatal(err)
			}
			if o := e.ended(); o.State != tt.state || !strings.Contains(o.Error, tt.err) {
				t.Fatalf("%+v", o)
			}
		})
	}
}

// Root first settles an operation that a reboot interrupted, which can take minutes.
func TestStartBehindAnEarlierOperation(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	by := e.skewed()
	e.box.dontStart = true
	e.box.journal = &headscale.Journal{ID: "earlier", State: headscale.StateRunning}
	if _, err := e.m.Restart(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		n := e.box.count("status")
		by.Add(int64(notStarted * 3 / 4))
		e.until("it looks again", func() bool { return e.box.count("status") > n+1 })
	}
	if o := e.status().Operation; o.State != OpRunning {
		t.Fatalf("%+v", o)
	}
	e.onBox(func(m *machine) {
		m.journal = &headscale.Journal{ID: m.inputs["restart"].ID, State: headscale.StateDone, After: "fp1"}
	})
	if o := e.ended(); o.State != OpDone {
		t.Fatalf("%+v", o)
	}
}

func TestRecoveryIsRepeated(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	by := e.skewed()
	e.box.step = func(m *machine) { m.journal.Interrupted = true }
	if _, err := e.m.Upgrade(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	for want := 1; want <= 3; want++ {
		e.until("it is asked to recover", func() bool { return e.box.count("recover") == want })
		n := e.box.count("status")
		e.until("it looks again", func() bool { return e.box.count("status") > n+3 })
		if got := e.box.count("recover"); got != want {
			t.Fatalf("asked %d times, want %d", got, want)
		}
		by.Add(int64(recoverEvery))
	}
	e.onBox(func(m *machine) {
		m.step = nil
		m.journal.State, m.journal.Error = headscale.StateFailed, "given up"
	})
	if o := e.ended(); o.State != OpFailed || o.Error != "given up" {
		t.Fatalf("%+v", o)
	}
}

func TestHealthBehindAProxy(t *testing.T) {
	e := newEnv(t, false)
	e.hs.apiOnly = true
	if s := e.check(); s.Health != HealthOK || s.APIKey.Error != "" || s.NodesTotal != 2 {
		t.Fatalf("%s %q %+v", s.Health, s.HealthError, s.APIKey)
	}
	e.hs.down = true
	if s := e.check(); s.Health != HealthDown {
		t.Fatalf("%s", s.Health)
	}
}

func TestCertificateInAnOlderDatabase(t *testing.T) {
	for _, tt := range []struct {
		name   string
		served bool
		sent   int
	}{
		{"served", true, 0},
		{"only on the disk, so Headscale has to load it", false, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, false)
			e.check()
			e.adopt()
			e.certs.c = testPair(t, "mesh.example.com", 90*24*time.Hour)
			sha, _ := leafSHA(e.certs.c.CertPEM)
			if err := e.m.setManaged(ctx, func(r *managedRecord) {
				r.CertMode, r.CertHost, r.Installed = CertBerth, "mesh.example.com", "older"
			}); err != nil {
				t.Fatal(err)
			}
			now := &headscale.Certificate{SHA256: sha, NotAfter: e.certs.c.NotAfter}
			e.box.desc.CertDisk = now
			if tt.served {
				e.box.desc.CertServed = now
			}
			e.window = true
			e.check()
			if got := e.m.managed.Installed; (got == sha) != tt.served {
				t.Fatalf("on record: %q", got)
			}
			e.box.step = ends(1, headscale.StateDone, "fp1", nil)
			e.m.maintain(ctx)
			if tt.sent > 0 {
				e.ended()
			}
			if n := e.box.count("cert"); n != tt.sent || e.m.managed.Installed != sha {
				t.Fatalf("sent %d times, on record %q", n, e.m.managed.Installed)
			}
		})
	}
}

// The handover's result arrives after the panel gave up on the agent.
func TestCertificateResultSeenLater(t *testing.T) {
	e := newEnv(t, false)
	e.check()
	e.adopt()
	by := e.skewed()
	e.addrs = []netip.Addr{netip.MustParseAddr("203.0.113.5")}
	e.certs.c = testPair(t, "mesh.example.com", 90*24*time.Hour)
	sha, _ := leafSHA(e.certs.c.CertPEM)
	e.box.step = func(m *machine) { m.fail["status"] = errors.New("not connected") }
	if _, err := e.m.SetCertificate(ctx, CertBerth, "admin"); err != nil {
		t.Fatal(err)
	}
	e.until("it runs", func() bool { return e.box.count("status") > 3 })
	by.Store(int64(time.Hour))
	if o := e.ended(); o.State != OpFailed {
		t.Fatalf("%+v", o)
	}
	e.onBox(func(m *machine) {
		delete(m.fail, "status")
		ends(1, headscale.StateDone, "fp1", nil)(m)
		m.desc.CertDisk = &headscale.Certificate{SHA256: sha, NotAfter: e.certs.c.NotAfter}
	})
	if s := e.check(); s.Operation.State != OpDone || s.CertMode != CertBerth || e.m.managed.Installed != sha {
		t.Fatalf("%+v, record %+v", s.Operation, e.m.managed)
	}
}

func TestOneFailedHandshakeIsNotUrgent(t *testing.T) {
	e := newEnv(t, false)
	e.box.desc.CertServed = nil
	e.check()
	e.adopt()
	if err := e.m.setManaged(ctx, func(r *managedRecord) {
		r.CertMode, r.CertHost, r.Installed = CertBerth, "mesh.example.com", "disk"
	}); err != nil {
		t.Fatal(err)
	}
	e.certs.c = testPair(t, "mesh.example.com", 90*24*time.Hour)
	e.m.maintain(ctx)
	if e.status().Operation != nil {
		t.Fatal("installed outside the window")
	}
	e.box.desc.CertDisk.NotAfter = time.Now().Add(certUrgent / 2)
	e.check()
	e.m.maintain(ctx)
	if e.status().Operation == nil {
		t.Fatal("little time is left")
	}
}

// Clients made before a renewal accept the new certificate, and no other.
func TestTrustedCertificateIsShared(t *testing.T) {
	serve := func(c certs.MeshCertificate) (string, string) {
		pair, err := tls.X509KeyPair(c.CertPEM, c.KeyPEM)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
		srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
		srv.StartTLS()
		t.Cleanup(srv.Close)
		sha, _ := leafSHA(c.CertPEM)
		return srv.Listener.Addr().String(), sha
	}
	st := &fakeStore{kv: map[string][]byte{}}
	addr, sha := serve(testPair(t, "mesh.example.com", time.Hour))
	if err := save(ctx, st, keyConfig, configRecord{Domain: "mesh.example.com", Cert: "older"}); err != nil {
		t.Fatal(err)
	}
	set, err := Load(ctx, st, fakeSealer{}, "", "", false, "k")
	if err != nil {
		t.Fatal(err)
	}
	set.Backend = addr
	hc := set.HTTPClient()
	get := func() error {
		res, err := hc.Get("https://mesh.example.com/")
		if err == nil {
			res.Body.Close()
		}
		return err
	}
	if get() == nil {
		t.Fatal("accepted a certificate nobody installed")
	}
	m := &Manager{cfg: Config{Settings: set, Store: st}}
	if err := m.trust(ctx, sha); err != nil {
		t.Fatal(err)
	}
	if err := get(); err != nil {
		t.Fatal(err)
	}
	if set, _ = Load(ctx, st, fakeSealer{}, "", "", false, "k"); !set.trusts(sha) {
		t.Fatal("forgotten with a restart")
	}
}

// A cancel accepted at the very last moment is a cancel.
func TestCancelBeforeTheRestart(t *testing.T) {
	e := setupReady(t)
	var cancelled error
	e.st.onPut = func(key string) {
		if key == keyConfig {
			_, cancelled = e.m.CancelSetup(ctx, "admin")
		}
	}
	if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
		t.Fatal(err)
	}
	e.until("no operation is left", func() bool { return e.status().Operation == nil })
	if _, err := e.st.SystemSetting(ctx, keyConfig); cancelled != nil || e.restarts() != 0 || !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cancel %v, %d restarts, config %v", cancelled, e.restarts(), err)
	}
}

func TestWhatIsStoredLastIsWhatHolds(t *testing.T) {
	e := newEnv(t, false)
	e.m.op = &opRecord{Operation: Operation{ID: "mop_1", State: OpRunning}}
	var slow atomic.Int32
	e.st.onPut = func(string) {
		if slow.Add(1)%2 == 1 {
			time.Sleep(time.Millisecond)
		}
	}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() { e.m.step(ctx, strings.Repeat("x", i+1)) })
	}
	wg.Wait()
	var stored *opRecord
	if err := load(ctx, e.st, keyOperation, &stored); err != nil || stored.Step != e.m.current().Step {
		t.Fatalf("stored %q, holds %q (%v)", stored.Step, e.m.current().Step, err)
	}
}

// What was in the way of a set-up that is over is not shown any more.
func TestSetupIsLookedAtAgainAfterOne(t *testing.T) {
	e := setupReady(t)
	e.box.step = func(m *machine) {
		m.setup.Blocked = []Reason{why("container_exists", "x")}
		m.journal.State, m.journal.Error = headscale.StateFailed, "port in use"
		e.m.mu.Lock()
		e.m.v.setup, e.m.v.setupAt = new(m.setup), time.Now()
		e.m.mu.Unlock()
		m.setup.Blocked = []Reason{}
	}
	if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
		t.Fatal(err)
	}
	e.ended()
	e.m.check(ctx, false)
	if s := e.status(); len(s.Setup.Blocked) != 0 {
		t.Fatalf("%+v", s.Setup.Blocked)
	}
}

// The panel stopped between storing the mesh and noting that it restarts into it.
func TestPanelStopsJustBeforeItsRestart(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		e := setupReady(t)
		if _, err := e.m.Setup(ctx, "mesh.example.com", "admin"); err != nil {
			t.Fatal(err)
		}
		e.until("the panel restarts", func() bool { return e.restarts() == 1 })
		e.m.update(ctx, func(o *opRecord) { o.Step, o.Cancel = "api_key", cancel })
		e.start(true)
		e.mesh.setReady(true)
		e.run()
		if !cancel {
			if o := e.ended(); o.State != OpDone || e.restarts() != 1 {
				t.Fatalf("%+v, %d restarts", o, e.restarts())
			}
			continue
		}
		e.until("the panel restarts without it", func() bool { return e.restarts() == 2 })
		if _, err := e.st.SystemSetting(ctx, keyConfig); !errors.Is(err, core.ErrNotFound) || e.status().Operation != nil || !e.box.in("cleanup").UndoSetup {
			t.Fatalf("config %v, operation %+v", err, e.status().Operation)
		}
	}
}
