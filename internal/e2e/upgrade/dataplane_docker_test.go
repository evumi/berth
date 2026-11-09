//go:build docker

package upgrade_test

// TestDataplaneLifecycle: the forwarder's dataplane process (ARCHITECTURE §11 "Dataplane
// process") on one real node (the panel on this host, the agent and the dataplane as root in a
// dind container, no systemd: the agent spawns the dataplane as a detached process). A 3-member
// replicated Redis is reached by an app through the forwarder (an idle SUBSCRIBE and a writer
// INCRing every 200 ms) and by a TLS client on this host through the database's external port.
//
//  1. Migration: the in-agent forwarder of 485c79e self-updates (panel rollout) to this
//     checkout; its listeners and sessions move into the dataplane (memfd, then SCM_RIGHTS).
//  2. External TLS through the dataplane: the panel's certificate verifies, the allowlist
//     admits this host and refuses it once removed (live push), no HAProxy anywhere.
//  3. (a) kill -9 of the agent, (b) agent restart: nothing disconnects.
//  4. (c) agent self-update (which also upgrades the dataplane in place) and (d) a dataplane
//     binary upgrade on its own: east-west connections stay; external TLS sessions reconnect
//     once (their TLS state cannot move).
//  5. Certificate rotation and failover over TLS (a redeploy for a new public host).
//  6. (e) kill -9 of the dataplane: what reconnects and how long until it serves again.
//  7. Rollback: a self-update to the in-agent forwarder binary takes the connections back, the
//     dataplane stops, and the panel brings an HAProxy proxy back for the external port.
//
// Run: GOTOOLCHAIN=auto go test -tags docker -run TestDataplaneLifecycle -count=1 -v -timeout 90m ./internal/e2e/upgrade

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/tools/fwdbench/lab"
)

// inAgentRef is the agent forwarder before the dataplane process (this branch, phase 1).
const inAgentRef = "485c79e"

// tlsSub is an external client on this host: one TLS connection subscribed to a channel,
// reconnecting a second after it closes, like the app's subscriber loop.
type tlsSub struct {
	addr     string
	password string
	cfg      atomic.Pointer[tls.Config]

	mu       sync.Mutex
	connects int
	closes   []string
	msgs     []string
	certs    []string // leaf serial of every connection
	lastErr  string
	stop     chan struct{}
	done     chan struct{}
}

func (s *tlsSub) dial(ctx context.Context) (*lab.Conn, *tls.Conn, error) {
	d := &net.Dialer{Timeout: 5 * time.Second}
	tc, err := tls.DialWithDialer(d, "tcp", s.addr, s.cfg.Load())
	if err != nil {
		return nil, nil, err
	}
	c := lab.NewConn(tc)
	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	v, err := c.Do("AUTH", s.password)
	if err == nil {
		err = v.Err()
	}
	if err != nil {
		tc.Close()
		return nil, nil, err
	}
	_ = tc.SetDeadline(time.Time{})
	return c, tc, nil
}

func (s *tlsSub) run() {
	defer close(s.done)
	for {
		select {
		case <-s.stop:
			return
		default:
		}
		c, tc, err := s.dial(context.Background())
		if err != nil {
			s.mu.Lock()
			s.lastErr = err.Error()
			s.mu.Unlock()
			select {
			case <-s.stop:
				return
			case <-time.After(time.Second):
			}
			continue
		}
		serial := tc.ConnectionState().PeerCertificates[0].SerialNumber.String()
		if err := c.Send("SUBSCRIBE", "upg"); err != nil {
			tc.Close()
			continue
		}
		s.mu.Lock()
		s.connects++
		s.certs = append(s.certs, serial)
		s.mu.Unlock()
		closed := make(chan struct{})
		go func() {
			select {
			case <-s.stop:
				tc.Close()
			case <-closed:
			}
		}()
		for {
			v, err := c.Read()
			if err != nil {
				s.mu.Lock()
				s.closes = append(s.closes, time.Now().Format("15:04:05.000")+" "+err.Error())
				s.mu.Unlock()
				break
			}
			if len(v.Arr) == 3 && v.Arr[0].Str == "message" {
				s.mu.Lock()
				s.msgs = append(s.msgs, v.Arr[2].Str)
				s.mu.Unlock()
			}
		}
		close(closed)
		tc.Close()
		select {
		case <-s.stop:
			return
		case <-time.After(time.Second):
		}
	}
}

func (s *tlsSub) snapshot() (connects, closes int, msgs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connects, len(s.closes), append([]string(nil), s.msgs...)
}

func (s *tlsSub) got(msg string) bool {
	_, _, msgs := s.snapshot()
	for _, m := range msgs {
		if m == msg {
			return true
		}
	}
	return false
}

func (s *tlsSub) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprintf("TLS subscriber: %d connect(s), %d close(s) %v, %d message(s), certs %v, last error %q", s.connects, len(s.closes), s.closes, len(s.msgs), s.certs, s.lastErr)
}

// dpRig is the lifecycle test's state.
type dpRig struct {
	*upg
	node     string
	password string
	extPort  int
	caPool   *x509.CertPool
	bins     map[string][2]string // version -> panel, agent
	inAgent  map[string]string    // version -> 485c79e agent
}

func (d *dpRig) tlsConfig(serverName string, pool *x509.CertPool) *tls.Config {
	return &tls.Config{RootCAs: pool, ServerName: serverName, MinVersion: tls.VersionTLS12}
}

// tlsRole opens a new TLS connection to the external port and runs ROLE.
func (d *dpRig) tlsRole(serverName string, pool *x509.CertPool) (string, error) {
	_, role, err := d.tlsSerialRole(serverName, pool)
	return role, err
}

// tlsSerialRole is tlsRole with the serial of the certificate served.
func (d *dpRig) tlsSerialRole(serverName string, pool *x509.CertPool) (string, string, error) {
	s := &tlsSub{addr: net.JoinHostPort(d.dindIP, fmt.Sprint(d.extPort)), password: d.password}
	s.cfg.Store(d.tlsConfig(serverName, pool))
	c, tc, err := s.dial(context.Background())
	if err != nil {
		return "", "", err
	}
	defer tc.Close()
	serial := tc.ConnectionState().PeerCertificates[0].SerialNumber.String()
	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	v, err := c.Do("ROLE")
	if err != nil {
		return serial, "", err
	}
	if len(v.Arr) == 0 {
		return serial, "", fmt.Errorf("ROLE: %+v", v)
	}
	return serial, v.Arr[0].Str, nil
}

func (d *dpRig) caPEM() []byte {
	d.t.Helper()
	code, body := d.api.call("GET", "/orgs/"+d.org+"/services/"+d.db+"/external-access/ca.pem", nil, nil)
	if code != 200 {
		d.t.Fatalf("ca.pem: %d %s", code, body)
	}
	return []byte(body)
}

// rollout swaps the panel for one of version v (serving agent agentBin at v) and rolls the
// node's agent to it through the panel (UpdateAgent: download, verify, swap, exec in place).
func (d *dpRig) rollout(v, panelBin, agentBin string) {
	d.t.Helper()
	d.stopPanel()
	dst := filepath.Join(d.dataDir, "panel", "agent-binaries", "berth-agent-linux-amd64")
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	b, err := os.ReadFile(agentBin)
	if err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(dst+".tmp", b, 0o755); err != nil {
		d.t.Fatal(err)
	}
	if err := os.Rename(dst+".tmp", dst); err != nil {
		d.t.Fatal(err)
	}
	since := time.Now()
	d.startPanel(panelBin, v)
	d.api.login("owner@example.com", "correct horse battery")
	d.waitOnline(since)
	start := time.Now()
	d.api.do("POST", "/updates/agents", map[string]any{"node_ids": []string{d.node}}, nil)
	for i := 0; ; i++ {
		var list struct{ Items []nodeView }
		if code, _ := d.api.call("GET", "/nodes", nil, &list); code == 200 && len(list.Items) == 1 && list.Items[0].Version == v && list.Items[0].Status == "online" {
			d.logf("   rollout to %s done in %v", v, time.Since(start).Round(100*time.Millisecond))
			return
		}
		if i > 240 {
			code, body := d.api.call("GET", "/updates", nil, nil)
			d.t.Fatalf("rollout to %s: node %+v; updates %d %s", v, list.Items, code, body)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// replaceAgentBinary puts bin at /usr/local/bin/berth-agent by rename (a new inode, as an
// operator's package upgrade does), leaving the running processes on the old one.
func (d *dpRig) replaceAgentBinary(bin string) {
	d.copyFile(bin, "/usr/local/bin/berth-agent.new", 0o755)
	d.must(10*time.Second, "mv", "-f", "/usr/local/bin/berth-agent.new", "/usr/local/bin/berth-agent")
}

// steady checks that nothing reconnected since before: the app's subscriber and writer and,
// when sub is set, the TLS subscriber; and that a PUBLISH after the event reaches both.
func (d *dpRig) steady(step, app string, before clientLog, sub *tlsSub, subBefore int, tlsMustStay bool) {
	d.t.Helper()
	c := d.clients(app)
	msg := "steady-" + randHex(3)
	n := d.publish(app, msg)
	gotApp := waitFor(10*time.Second, func() bool { return d.subGot(app, msg) })
	var gotTLS bool
	if sub != nil {
		gotTLS = waitFor(10*time.Second, func() bool { return sub.got(msg) })
	}
	newCloses := len(c.subCloses) - len(before.subCloses)
	newSessions := len(c.wSessions) - len(before.wSessions)
	newErrs := len(c.wErrors) - len(before.wErrors)
	tlsCloses := 0
	if sub != nil {
		_, cl, _ := sub.snapshot()
		tlsCloses = cl - subBefore
	}
	d.logf("%s: app subscriber closes +%d, writer sessions +%d, writer errors +%d (INCR ok %d -> %d), PUBLISH %s reached %d (app %v, TLS %v), TLS closes +%d",
		step, newCloses, newSessions, newErrs, before.wOK, c.wOK, msg, n, gotApp, gotTLS, tlsCloses)
	if newCloses != 0 || newSessions != 0 || newErrs != 0 || !gotApp {
		d.t.Errorf("%s: east-west connections disturbed: %s", step, c)
	}
	if sub != nil && tlsMustStay && (tlsCloses != 0 || !gotTLS) {
		d.t.Errorf("%s: external TLS session disturbed: %s", step, sub)
	}
}

func (d *dpRig) dataplanePIDs() []string { return d.pids("dataplane") }

func (d *dpRig) buildAll() {
	t := d.t
	src := repoRoot(t)
	for _, v := range []string{"v0.99.0", "v0.99.1", "v0.99.2", "v0.99.3"} {
		p, a := goBuildVersion(t, src, t.TempDir(), v)
		d.bins[v] = [2]string{p, a}
	}
	old := archiveRef(t, inAgentRef)
	for _, v := range []string{"v0.98.0", "v0.99.3"} {
		_, a := goBuildVersion(t, old, t.TempDir(), v)
		d.inAgent[v] = a
	}
}

func TestDataplaneLifecycle(t *testing.T) {
	r := newRigOpts(t, true, appImage)
	d := &dpRig{upg: &upg{rig: r, t0: time.Now()}, bins: map[string][2]string{}, inAgent: map[string]string{}, extPort: 26380}
	d.buildAll()
	d.logf("dind %s at %s; panel http %s grpc %s:%s; binaries built", r.name, r.dindIP, r.http, r.gw, r.grpc)

	// ================= 0. the in-agent forwarder (485c79e) =================
	r.copyFile(d.inAgent["v0.98.0"], "/usr/local/bin/berth-agent", 0o755)
	r.startPanel(d.bins["v0.99.0"][0], "v0.99.0")
	const email, password = "owner@example.com", "correct horse battery"
	var s struct {
		Org struct{ ID string } `json:"org"`
	}
	r.api.do("POST", "/setup", map[string]string{"email": email, "password": password, "name": "Owner", "org_name": "Alpha"}, &s)
	d.org = s.Org.ID
	r.enroll()
	r.startAgent("485c79e")
	n := r.waitOnline(time.Time{})
	d.node = n.ID
	d.logf("0. node %s online with the in-agent forwarder: version %q", n.ID, n.Version)
	var p struct {
		Project struct{ ID string } `json:"project"`
		Env     struct{ ID string } `json:"production_environment"`
	}
	r.api.do("POST", "/orgs/"+d.org+"/projects", map[string]string{"name": "shop"}, &p)
	d.project, d.prod = p.Project.ID, p.Env.ID
	d.app = d.service(d.project, "app")
	var db struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	r.api.do("POST", "/orgs/"+d.org+"/projects/"+d.project+"/services", map[string]any{
		"name": "cache", "source": map[string]any{"type": "database", "database_kind": "redis"}, "replicas": 3, "link_to": []string{d.app},
	}, &db)
	d.db, d.slug = db.ID, db.Slug
	d.waitLive(d.org, d.deploy(d.org, d.db, d.prod), 15*time.Minute)
	d.waitLive(d.org, d.deploy(d.org, d.app, d.prod), 5*time.Minute)
	app := d.appCtr()
	if hp := r.haproxies(); len(hp) != 0 {
		t.Fatalf("HAProxy with the in-agent forwarder: %s", describe(hp))
	}
	vip := d.resolve(app.ID, d.slug)
	if !vipRE.MatchString(vip) {
		t.Fatalf("slug resolves to %q, not a virtual IP", vip)
	}
	rawURL, _ := d.in(app.ID, 5*time.Second, "printenv", "REDIS_URL")
	pu, err := url.Parse(rawURL)
	if err != nil || pu.User == nil {
		t.Fatal("REDIS_URL has no password")
	}
	d.password, _ = pu.User.Password()
	d.startClients(app.ID)
	if len(d.dataplanePIDs()) != 0 {
		t.Fatal("a dataplane runs under the in-agent forwarder")
	}
	base := d.waitSubscribed(app.ID, 1, 30*time.Second)
	d.logf("0. app %s -> %s through the in-agent forwarder; %s", d.slug, vip, base)

	// ================= 1. migration: self-update into the dataplane =================
	d.rollout("v0.99.0", d.bins["v0.99.0"][0], d.bins["v0.99.0"][1])
	dp := d.dataplanePIDs()
	if len(dp) != 1 {
		t.Fatalf("dataplane processes after the migration: %v", dp)
	}
	d.logf("1. agent %s, dataplane pid %v", d.agentPID(), dp)
	d.steady("1. migration (in-agent forwarder -> dataplane)", app.ID, base, nil, 0, false)

	// ================= 2. external TLS through the dataplane =================
	r.api.do("PATCH", "/nodes/"+d.node, map[string]string{"public_address": r.dindIP}, nil)
	var ext struct {
		Redeploy struct {
			Queued       bool   `json:"queued"`
			DeploymentID string `json:"deployment_id"`
		} `json:"redeploy"`
		AllowlistApplied bool `json:"allowlist_applied"`
	}
	r.api.do("PUT", "/orgs/"+d.org+"/services/"+d.db+"/external-access", map[string]any{"enabled": true, "port": d.extPort, "allow_cidrs": []string{r.gw + "/32"}}, &ext)
	if !ext.Redeploy.Queued {
		t.Fatal("enabling external access queued no deployment")
	}
	evs := d.waitLive(d.org, ext.Redeploy.DeploymentID, 15*time.Minute)
	d.logEvents(evs, func(m string) bool { return strings.Contains(m, "External") || strings.Contains(m, "proxy") })
	if hp := r.haproxies(); len(hp) != 0 {
		t.Fatalf("HAProxy for the external port: %s", describe(hp))
	}
	d.caPool = x509.NewCertPool()
	if !d.caPool.AppendCertsFromPEM(d.caPEM()) {
		t.Fatal("ca.pem does not parse")
	}
	if role, err := d.tlsRole(r.dindIP, d.caPool); err != nil || role != "master" {
		t.Fatalf("TLS ROLE through the dataplane: %q %v", role, err)
	}
	if _, err := d.tlsRole(r.dindIP, x509.NewCertPool()); err == nil {
		t.Fatal("the external port verified against an empty pool")
	}
	plain, err := lab.DialAuth(context.Background(), net.JoinHostPort(r.dindIP, fmt.Sprint(d.extPort)), d.password, 3*time.Second)
	if err == nil {
		plain.Close()
		t.Fatal("plaintext AUTH accepted on the external port")
	}
	d.logf("2. external TLS port %d served by the dataplane: ROLE master with ca.pem; an untrusted pool and plaintext are refused (%v)", d.extPort, err)
	// The allowlist: refused once this host's address is not on it (pushed live), back after.
	r.api.do("PUT", "/orgs/"+d.org+"/services/"+d.db+"/external-access", map[string]any{"enabled": true, "port": d.extPort, "allow_cidrs": []string{"203.0.113.0/24"}}, &ext)
	if ext.Redeploy.Queued || !ext.AllowlistApplied {
		t.Fatalf("allowlist change: redeploy %v applied %v", ext.Redeploy.Queued, ext.AllowlistApplied)
	}
	if _, err := d.tlsRole(r.dindIP, d.caPool); err == nil {
		t.Fatal("a source outside the allowlist connected")
	} else {
		d.logf("2. allowlist 203.0.113.0/24 (live push, no redeploy): this host is refused (%v)", err)
	}
	r.api.do("PUT", "/orgs/"+d.org+"/services/"+d.db+"/external-access", map[string]any{"enabled": true, "port": d.extPort, "allow_cidrs": []string{r.gw + "/32"}}, &ext)
	if role, err := d.tlsRole(r.dindIP, d.caPool); err != nil || role != "master" {
		t.Fatalf("TLS after restoring the allowlist: %q %v", role, err)
	}
	d.logf("2. allowlist %s/32 again: admitted", r.gw)
	sub := &tlsSub{addr: net.JoinHostPort(r.dindIP, fmt.Sprint(d.extPort)), password: d.password, stop: make(chan struct{}), done: make(chan struct{})}
	sub.cfg.Store(d.tlsConfig(r.dindIP, d.caPool))
	go sub.run()
	t.Cleanup(func() { close(sub.stop); <-sub.done })
	if !waitFor(20*time.Second, func() bool { c, _, _ := sub.snapshot(); return c == 1 }) {
		t.Fatalf("TLS subscriber: %s", sub)
	}
	base = d.waitSubscribed(app.ID, 1, 60*time.Second) // the redeploy switched the primary: one reconnect
	time.Sleep(2 * time.Second)
	_, tlsBase, _ := sub.snapshot()
	d.steady("2. baseline", app.ID, base, sub, tlsBase, true)

	// ================= 3. (a) kill -9 of the agent, (b) restart =================
	base = d.clients(app.ID)
	at := time.Now()
	r.stopAgent("-KILL")
	time.Sleep(5 * time.Second)
	d.logf("3a. agent killed (-9) %v ago; dataplane pids %v", time.Since(at).Round(time.Second), d.dataplanePIDs())
	d.steady("3a. agent down after kill -9", app.ID, base, sub, tlsBase, true)
	since := time.Now()
	r.startAgent("v0.99.0-after-kill")
	r.waitOnline(since)
	d.steady("3a. agent back after kill -9", app.ID, base, sub, tlsBase, true)
	since = time.Now()
	r.stopAgent()
	r.startAgent("v0.99.0-restart")
	r.waitOnline(since)
	d.steady("3b. agent restart (SIGTERM, start)", app.ID, base, sub, tlsBase, true)
	if dp2 := d.dataplanePIDs(); len(dp2) != 1 || dp2[0] != dp[0] {
		t.Fatalf("dataplane pid %v, was %v", dp2, dp)
	}

	// ================= 4. (c) self-update, (d) dataplane binary upgrade =================
	d.rollout("v0.99.1", d.bins["v0.99.1"][0], d.bins["v0.99.1"][1])
	time.Sleep(3 * time.Second)
	dpc := d.dataplanePIDs()
	d.logf("4c. after the self-update: dataplane pids %v (was %v: re-executed in place)", dpc, dp)
	if len(dpc) != 1 || dpc[0] != dp[0] {
		t.Errorf("dataplane after the self-update: %v (was %v)", dpc, dp)
	}
	d.steady("4c. agent self-update + dataplane upgrade", app.ID, base, sub, tlsBase, false)
	_, tlsBase, _ = sub.snapshot()
	d.logf("4c. %s", sub)
	base = d.clients(app.ID)
	d.replaceAgentBinary(d.bins["v0.99.2"][1])
	since = time.Now()
	r.stopAgent()
	r.startAgent("v0.99.2")
	r.waitOnline(since)
	time.Sleep(3 * time.Second)
	d.logf("4d. agent restarted on a new binary: dataplane pids %v", d.dataplanePIDs())
	d.steady("4d. dataplane binary upgrade", app.ID, base, sub, tlsBase, false)
	_, tlsBase, _ = sub.snapshot()
	d.logf("4d. %s", sub)

	// ================= 5. certificate rotation and failover over TLS =================
	base = d.clients(app.ID)
	before := d.primary()
	r.api.do("PATCH", "/nodes/"+d.node, map[string]string{"public_address": "db.berth.test"}, nil)
	evs = d.waitLive(d.org, d.deploy(d.org, d.db, d.prod), 15*time.Minute)
	d.logEvents(evs, func(m string) bool { return strings.Contains(m, "certificate") || strings.Contains(m, "External") })
	after := d.primary()
	newPool := x509.NewCertPool()
	newPool.AppendCertsFromPEM(d.caPEM())
	sub.cfg.Store(d.tlsConfig("db.berth.test", newPool))
	if role, err := d.tlsRole("db.berth.test", newPool); err != nil || role != "master" {
		t.Fatalf("TLS with the rotated certificate: %q %v", role, err)
	}
	if _, err := d.tlsRole(r.dindIP, d.caPool); err == nil {
		t.Fatal("the old certificate is still served")
	}
	tlsConnects, _, _ := sub.snapshot()
	if !waitFor(30*time.Second, func() bool {
		c, cl, _ := sub.snapshot()
		return cl > tlsBase && c == cl+1 // closed by the failover, subscribed again
	}) {
		t.Fatalf("TLS subscriber after the failover (%d connects before): %s", tlsConnects, sub)
	}
	d.waitSubscribed(app.ID, len(base.subConnects)+1, 60*time.Second)
	msg := "after-failover-" + randHex(2)
	time.Sleep(2 * time.Second)
	d.publish(app.ID, msg)
	okTLS := waitFor(15*time.Second, func() bool { return sub.got(msg) })
	d.logf("5. primary m%d -> m%d; rotated certificate served, old one refused; TLS subscriber after the failover receives %v; %s", before.Ordinal, after.Ordinal, okTLS, sub)
	if !okTLS {
		t.Errorf("TLS subscriber does not receive after the failover")
	}

	// ================= 6. (e) kill -9 of the dataplane =================
	base = d.clients(app.ID)
	_, tlsBase, _ = sub.snapshot()
	dpPID := d.dataplanePIDs()
	at = time.Now()
	r.must(10*time.Second, "kill", "-KILL", dpPID[0])
	var back, tlsBack time.Duration
	for i := 0; i < 600 && (back == 0 || tlsBack == 0); i++ {
		if back == 0 {
			if out, err := d.redis(app.ID, "", "PING"); err == nil && out == "PONG" {
				back = time.Since(at)
			}
		}
		if tlsBack == 0 {
			if role, err := d.tlsRole("db.berth.test", newPool); err == nil && role == "master" {
				tlsBack = time.Since(at)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	c6 := d.waitSubscribed(app.ID, len(base.subConnects)+1, 60*time.Second)
	_, tlsCl, _ := sub.snapshot()
	d.logf("6e. dataplane killed (-9): new east-west connections work after %v, the external port after %v; app subscriber reconnected (closes +%d), TLS subscriber closes +%d; new dataplane pids %v",
		back.Round(10*time.Millisecond), tlsBack.Round(10*time.Millisecond), len(c6.subCloses)-len(base.subCloses), tlsCl-tlsBase, d.dataplanePIDs())
	if back == 0 || tlsBack == 0 {
		t.Fatalf("not back after a dataplane kill: east-west %v, TLS %v", back, tlsBack)
	}

	// ================= 7. rollback to the in-agent forwarder =================
	time.Sleep(3 * time.Second)
	base = d.clients(app.ID)
	d.rollout("v0.99.3", d.bins["v0.99.3"][0], d.inAgent["v0.99.3"])
	time.Sleep(3 * time.Second)
	if dps := d.dataplanePIDs(); len(dps) != 0 {
		t.Errorf("dataplane still running after the rollback: %v", dps)
	}
	d.steady("7. rollback (dataplane -> in-agent forwarder)", app.ID, base, nil, 0, false)
	start := time.Now()
	ok := waitFor(6*time.Minute, func() bool {
		if len(r.haproxies()) == 0 {
			return false
		}
		role, err := d.tlsRole("db.berth.test", newPool)
		return err == nil && role == "master"
	})
	d.logf("7. external port back through HAProxy after %v (%v): %s; %s", time.Since(start).Round(time.Second), ok, describe(r.haproxies()), sub)
	if !ok {
		t.Errorf("the external port did not come back through an HAProxy proxy after the rollback")
	}
	d.logf("end. %s", d.clients(app.ID))
}
