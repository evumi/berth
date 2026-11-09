//go:build docker

package upgrade_test

// TestAgentNetUpgrade: a fresh single-node install of the released binaries (main at oldRef: the
// panel on this host, the agent in one dind container that is the control node's "host") runs a
// replicated Redis (3 members on the one node) linked to an app; then the agent and the panel are
// replaced by this checkout's binaries on the same data directories, and the test follows the
// documented migration (ARCHITECTURE §11 "Agent forwarder"): legacy containers keep the HAProxy
// proxies, a redeployed app moves to the agent resolver, a redeployed database retires its
// proxies (forwarder mode), a switchover moves clients to the new master, and another project or
// org on the same node can neither resolve the slug nor reach its virtual IP.
//
// Run: GOTOOLCHAIN=auto go test -tags docker -run TestAgentNetUpgrade -count=1 -v -timeout 60m ./internal/e2e/upgrade

import (
	"crypto/x509"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const appImage = "redis:7-alpine" // redis-cli, getent and busybox

var vipRE = regexp.MustCompile(`^198\.1[89]\.\d+\.\d+$`)

type upg struct {
	*rig
	org, project, prod string
	app, db            string
	slug               string
	t0                 time.Time
}

func (u *upg) logf(format string, args ...any) {
	u.t.Helper()
	u.t.Logf("[%6.1fs] %s", time.Since(u.t0).Seconds(), fmt.Sprintf(format, args...))
}

func (u *upg) service(project, name string) string {
	var s struct{ ID string }
	u.api.do("POST", "/orgs/"+u.org+"/projects/"+project+"/services", map[string]any{
		"name": name, "source": map[string]any{"type": "image", "image": appImage}, "command": []string{"sleep", "1000000"},
	}, &s)
	return s.ID
}

func (u *upg) deploy(org, svc, env string) string {
	var d struct{ ID string }
	u.api.do("POST", "/orgs/"+org+"/services/"+svc+"/deployments", map[string]string{"environment_id": env}, &d)
	return d.ID
}

type event struct {
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

// waitLive waits for the deployment and returns its events.
func (u *upg) waitLive(org, dep string, limit time.Duration) []event {
	u.t.Helper()
	deadline := time.Now().Add(limit)
	for {
		var d struct {
			Deployment struct{ Status, Error string } `json:"deployment"`
			Events     []event                        `json:"events"`
		}
		code, body := u.api.call("GET", "/orgs/"+org+"/deployments/"+dep, nil, &d)
		if code == 200 {
			switch d.Deployment.Status {
			case "live":
				return d.Events
			case "failed", "cancelled":
				for _, e := range d.Events {
					u.t.Logf("  event %s %s", e.At.Format("15:04:05.0"), e.Message)
				}
				u.t.Fatalf("deployment %s: %s %s", dep, d.Deployment.Status, d.Deployment.Error)
			}
		} else if code != 0 {
			u.t.Fatalf("deployment %s: %d %s", dep, code, body)
		}
		if time.Now().After(deadline) {
			u.t.Fatalf("deployment %s still %s", dep, d.Deployment.Status)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (u *upg) logEvents(evs []event, match func(string) bool) {
	for _, e := range evs {
		if match == nil || match(e.Message) {
			u.t.Logf("    event %s %s", e.At.Format("15:04:05.0"), e.Message)
		}
	}
}

type member struct {
	Ordinal    int    `json:"ordinal"`
	Role       string `json:"role"`
	InstanceID string `json:"instance_id"`
	Live       *struct {
		Role  string `json:"role"`
		Ready bool   `json:"ready"`
	} `json:"live"`
}

func (u *upg) members() []member {
	var m struct{ Items []member }
	u.api.do("GET", "/orgs/"+u.org+"/services/"+u.db+"/members?environment="+u.prod, nil, &m)
	return m.Items
}

func (u *upg) primary() member {
	u.t.Helper()
	for _, m := range u.members() {
		if m.Role == "primary" {
			return m
		}
	}
	u.t.Fatal("no primary member")
	return member{}
}

func describeMembers(ms []member) string {
	var s []string
	for _, m := range ms {
		live := "?"
		if m.Live != nil {
			live = m.Live.Role
		}
		s = append(s, fmt.Sprintf("m%d %s (live %s, instance %s)", m.Ordinal, m.Role, live, m.InstanceID))
	}
	return strings.Join(s, ", ")
}

// appCtr is the app's single running container in production.
func (u *upg) appCtr() ctr {
	return u.one(map[string]string{"berth.service": u.app, "berth.env": u.prod})
}

// resolve is what the container's resolver answers for name ("" when it does not resolve).
func (u *upg) resolve(id, name string) string {
	out, err := u.in(id, 10*time.Second, "getent", "hosts", name)
	if err != nil || out == "" {
		return ""
	}
	return strings.Fields(out)[0]
}

// redis runs redis-cli in the app container with its REDIS_URL (credentials stay in the
// container's environment), optionally at another host.
func (u *upg) redis(id, host string, args ...string) (string, error) {
	h := ""
	if host != "" {
		h = " -h " + host
	}
	return u.sh(id, 15*time.Second, `timeout 10 redis-cli --no-auth-warning -u "$REDIS_URL"`+h+" "+strings.Join(args, " "))
}

func (u *upg) mustSetGet(id, host, tag string) {
	u.t.Helper()
	val := tag + "-" + randHex(3)
	if out, err := u.redis(id, host, "SET", "upg:"+tag, val); err != nil || out != "OK" {
		u.t.Fatalf("%s: SET: %v %q", tag, err, out)
	}
	if out, err := u.redis(id, host, "GET", "upg:"+tag); err != nil || out != val {
		u.t.Fatalf("%s: GET: %v %q", tag, err, out)
	}
}

// Client loops in the app container. sub keeps one idle SUBSCRIBE open and records every
// (re)connect with what the slug resolved to; writer keeps one connection that INCRs every
// 200 ms (redis-cli -r); a line that is not an integer is an error the client saw.
const subScript = `n=0; while :; do n=$((n+1)); echo "connect $n $(date +%s) $(getent hosts SLUG | cut -d' ' -f1)"; redis-cli --no-auth-warning -u "$REDIS_URL" SUBSCRIBE upg; rc=$?; echo "closed $n $(date +%s) rc=$rc"; sleep 1; done >>/tmp/sub.log 2>&1`
const writerScript = `n=0; while :; do n=$((n+1)); echo "start $n $(date +%s)"; redis-cli --no-auth-warning -u "$REDIS_URL" -r -1 -i 0.2 INCR upg:ctr; rc=$?; echo "exit $n $(date +%s) rc=$rc"; sleep 0.2; done >>/tmp/w.log 2>&1`

func (u *upg) startClients(id string) {
	u.bg(id, strings.ReplaceAll(subScript, "SLUG", u.slug))
	u.bg(id, writerScript)
	for i := 0; ; i++ {
		if out, _ := u.sh(id, 5*time.Second, "cat /tmp/sub.log"); strings.Contains(out, "subscribe") {
			return
		}
		if i > 40 {
			out, _ := u.sh(id, 5*time.Second, "cat /tmp/sub.log")
			u.t.Fatalf("subscriber did not subscribe: %q", out)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// clientLog is a summary of the client loops' logs: subscriber connects/closes, the writer's
// sessions and every non-integer reply.
type clientLog struct {
	subConnects []string // "connect n epoch resolved"
	subCloses   []string
	subMsgs     int
	wSessions   []string
	wErrors     []string
	wOK         int
}

var intRE = regexp.MustCompile(`^\(?integer\)? ?\d+$|^\d+$`)

func (u *upg) clients(id string) clientLog {
	var c clientLog
	sub, _ := u.sh(id, 10*time.Second, "cat /tmp/sub.log")
	lines := strings.Split(sub, "\n")
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "connect "):
			c.subConnects = append(c.subConnects, l)
		case strings.HasPrefix(l, "closed "):
			c.subCloses = append(c.subCloses, l)
		case l == "message" && i+2 < len(lines):
			c.subMsgs++
		}
	}
	w, _ := u.sh(id, 10*time.Second, "cat /tmp/w.log")
	for _, l := range strings.Split(w, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case l == "":
		case strings.HasPrefix(l, "start ") || strings.HasPrefix(l, "exit "):
			c.wSessions = append(c.wSessions, l)
		case intRE.MatchString(l):
			c.wOK++
		default:
			c.wErrors = append(c.wErrors, l)
		}
	}
	return c
}

func (c clientLog) String() string {
	return fmt.Sprintf("subscriber: %d connect(s) %v, %d close(s) %v, %d message(s); writer: %d INCR ok, sessions %v, errors %d %v",
		len(c.subConnects), c.subConnects, len(c.subCloses), c.subCloses, c.subMsgs, c.wOK, c.wSessions, len(c.wErrors), firstN(c.wErrors, 8))
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return append(s[:n:n], fmt.Sprintf("... (+%d)", len(s)-n))
	}
	return s
}

// publish sends a message on the subscriber's channel and returns the number of receivers.
func (u *upg) publish(id, msg string) int {
	out, err := u.redis(id, "", "PUBLISH", "upg", msg)
	n, perr := strconv.Atoi(out)
	if err != nil || perr != nil {
		u.t.Fatalf("PUBLISH: %v %q", err, out)
	}
	return n
}

func (u *upg) subGot(id, msg string) bool {
	out, _ := u.sh(id, 5*time.Second, "cat /tmp/sub.log")
	return strings.Contains(out, "\n"+msg+"\n") || strings.HasSuffix(out, "\n"+msg)
}

// waitSubscribed waits until the subscriber loop has connected n times in total and is
// subscribed again (its last line is the subscribe reply's count).
func (u *upg) waitSubscribed(id string, n int, limit time.Duration) clientLog {
	u.t.Helper()
	deadline := time.Now().Add(limit)
	for {
		c := u.clients(id)
		out, _ := u.sh(id, 5*time.Second, "tail -n 4 /tmp/sub.log")
		if len(c.subConnects) >= n && strings.Contains(out, "subscribe") && !strings.HasPrefix(lastLine(out), "closed") && !strings.HasPrefix(lastLine(out), "connect") {
			return c
		}
		if time.Now().After(deadline) {
			u.t.Fatalf("subscriber not back (%d connects wanted): %s; tail %q", n, c, out)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func lastLine(s string) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return l[len(l)-1]
}

// legacy is what the agent reports in Heartbeat.legacy_resolvers, computed from the same labels
// (eastwest.legacyResolvers): running managed Berth instances/jobs without
// berth.resolver=agent, by environment.
func (u *upg) legacy() map[string][]string {
	out := map[string][]string{}
	for _, c := range u.containers() {
		l := c.Labels
		if l["berth.managed"] != "1" || l["berth.system"] != "" || l["berth.buildkit"] != "" || l["berth.resolver"] == "agent" ||
			(l["berth.instance"] == "" && l["berth.job"] == "") {
			continue
		}
		who := c.Name
		switch {
		case l["berth.service"] == u.db:
			who = "db:" + c.Name
		case l["berth.service"] == u.app:
			who = "app:" + c.Name
		}
		out[l["berth.env"]] = append(out[l["berth.env"]], who)
	}
	return out
}

func (u *upg) haproxyIPs(cs []ctr) map[string]string {
	ips := map[string]string{}
	for _, c := range cs {
		for n, ni := range u.inspect(c.ID).NetworkSettings.Networks {
			if strings.HasPrefix(n, "berth-") {
				ips[ni.IPAddress] = c.Name
			}
		}
	}
	return ips
}

func (u *upg) panelLogLines(substr string) []string {
	b, _ := os.ReadFile(u.panelLog)
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, substr) {
			out = append(out, l)
		}
	}
	return out
}

func TestAgentNetUpgrade(t *testing.T) {
	oldPanel, oldAgent := oldBins(t)
	newPanel, newAgent := newBins(t)
	r := newRig(t, appImage)
	u := &upg{rig: r, t0: time.Now()}
	u.logf("dind %s at %s; panel http %s grpc %s:%s", r.name, r.dindIP, r.http, r.gw, r.grpc)

	// ================= 1. old panel + old agent =================
	r.copyFile(oldAgent, "/usr/local/bin/berth-agent", 0o755)
	r.startPanel(oldPanel, "old")
	const email, password = "owner@example.com", "correct horse battery"
	var s struct {
		Org struct{ ID string } `json:"org"`
	}
	r.api.do("POST", "/setup", map[string]string{"email": email, "password": password, "name": "Owner", "org_name": "Alpha"}, &s)
	u.org = s.Org.ID
	var orgB struct{ ID string }
	r.api.do("POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	r.enroll()
	r.startAgent("old")
	n := r.waitOnline(time.Time{})
	u.logf("1. old node online: version %q, warnings %v", n.Version, n.Warnings)

	var p struct {
		Project struct{ ID string } `json:"project"`
		Env     struct{ ID string } `json:"production_environment"`
	}
	r.api.do("POST", "/orgs/"+u.org+"/projects", map[string]string{"name": "shop"}, &p)
	u.project, u.prod = p.Project.ID, p.Env.ID
	u.app = u.service(u.project, "app")
	var db struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	r.api.do("POST", "/orgs/"+u.org+"/projects/"+u.project+"/services", map[string]any{
		"name": "cache", "source": map[string]any{"type": "database", "database_kind": "redis"}, "replicas": 3, "link_to": []string{u.app},
	}, &db)
	u.db, u.slug = db.ID, db.Slug
	start := time.Now()
	evs := u.waitLive(u.org, u.deploy(u.org, u.db, u.prod), 15*time.Minute)
	u.logf("1. database %s (slug %q, 3 members) live after %v", u.db, u.slug, time.Since(start).Round(time.Second))
	u.logEvents(evs, func(m string) bool {
		return strings.Contains(m, "Warning") || strings.Contains(strings.ToLower(m), "proxy")
	})
	u.logf("1. members: %s", describeMembers(u.members()))
	u.waitLive(u.org, u.deploy(u.org, u.app, u.prod), 5*time.Minute)
	app1 := u.appCtr()
	ins := u.inspect(app1.ID)
	rawURL, _ := u.in(app1.ID, 5*time.Second, "printenv", "REDIS_URL")
	pu, err := url.Parse(rawURL)
	if err != nil || pu.Port() != "6379" {
		t.Fatalf("REDIS_URL is not a redis URL on 6379")
	}
	u.logf("1. app container %s: REDIS_URL host %q, DNS %v, berth.resolver %q", app1.Name, pu.Hostname(), ins.HostConfig.DNS, ins.Config.Labels["berth.resolver"])
	hp1 := r.haproxies()
	if len(hp1) == 0 {
		t.Fatal("old install runs no HAProxy container")
	}
	hpIPs := u.haproxyIPs(hp1)
	u.logf("1. HAProxy containers: %s", describe(hp1))
	got := u.resolve(app1.ID, u.slug)
	if hpIPs[got] == "" {
		t.Fatalf("slug %q resolves to %q, not an HAProxy proxy (%v)", u.slug, got, hpIPs)
	}
	u.logf("1. app: %s -> %s (%s)", u.slug, got, hpIPs[got])
	u.mustSetGet(app1.ID, "", "step1")
	u.mustSetGet(app1.ID, u.slug, "step1-slug")
	if role, _ := u.redis(app1.ID, "", "ROLE"); !strings.HasPrefix(role, "master") {
		t.Fatalf("ROLE through the slug: %q", role)
	}
	u.startClients(app1.ID)
	if n := u.publish(app1.ID, "m1"); n != 1 {
		t.Fatalf("PUBLISH m1 reached %d", n)
	}
	u.logf("1. SET/GET and ROLE=master through the slug; subscriber and writer running; PUBLISH reached 1")

	// External access over TLS, served by the old HAProxy proxy on 6380.
	d := &dpRig{upg: u, extPort: 26380, node: n.ID}
	d.password, _ = pu.User.Password()
	r.api.do("PATCH", "/nodes/"+n.ID, map[string]string{"public_address": r.dindIP}, nil)
	var ext struct {
		Redeploy struct {
			Queued       bool   `json:"queued"`
			DeploymentID string `json:"deployment_id"`
		} `json:"redeploy"`
	}
	r.api.do("PUT", "/orgs/"+u.org+"/services/"+u.db+"/external-access", map[string]any{"enabled": true, "port": d.extPort, "allow_cidrs": []string{r.gw + "/32"}}, &ext)
	if !ext.Redeploy.Queued {
		t.Fatal("enabling external access queued no deployment")
	}
	u.waitLive(u.org, ext.Redeploy.DeploymentID, 15*time.Minute)
	d.caPool = x509.NewCertPool()
	if !d.caPool.AppendCertsFromPEM(d.caPEM()) {
		t.Fatal("ca.pem does not parse")
	}
	serial1, role, err := d.tlsSerialRole(r.dindIP, d.caPool)
	if err != nil || role != "master" {
		t.Fatalf("external TLS through the old HAProxy proxy: %q %v", role, err)
	}
	sub := &tlsSub{addr: net.JoinHostPort(r.dindIP, fmt.Sprint(d.extPort)), password: d.password, stop: make(chan struct{}), done: make(chan struct{})}
	sub.cfg.Store(d.tlsConfig(r.dindIP, d.caPool))
	go sub.run()
	t.Cleanup(func() { close(sub.stop); <-sub.done })
	if !waitFor(20*time.Second, func() bool { c, _, _ := sub.snapshot(); return c == 1 }) {
		t.Fatalf("TLS subscriber: %s", sub)
	}
	// The redeploy switched the primary over: the app's subscriber reconnects once.
	u.waitSubscribed(app1.ID, 2, 90*time.Second)
	time.Sleep(2 * time.Second)
	base1 := u.clients(app1.ID)
	hp1 = r.haproxies()
	hpIPs = u.haproxyIPs(hp1)
	u.logf("1. external TLS port %d through HAProxy (%s): ROLE master, certificate serial %s; TLS subscriber on", d.extPort, describe(hp1), serial1)

	// ================= 2. upgrade: agent, then panel =================
	stopAt := time.Now()
	r.stopAgent()
	u.logf("2. old agent stopped (%v)", time.Since(stopAt).Round(100*time.Millisecond))
	if after := r.haproxies(); describe(after) != describe(hp1) {
		t.Fatalf("HAProxy changed while the agent was down: %s", describe(after))
	}
	u.mustSetGet(app1.ID, "", "agent-down")
	r.copyFile(newAgent, "/usr/local/bin/berth-agent", 0o755)
	since := time.Now()
	r.startAgent("new")
	n = r.waitOnline(since)
	u.logf("2. new agent online (old panel): version %q, warnings %v", n.Version, n.Warnings)
	time.Sleep(5 * time.Second)
	vipLink, _ := r.exec(10*time.Second, nil, "ip", "-o", "addr", "show", "dev", "berth-vip")
	u.logf("2. berth-vip under the old panel: %q", strings.TrimSpace(vipLink))
	if hp := r.haproxies(); describe(hp) != describe(hp1) {
		t.Fatalf("HAProxy changed under new agent + old panel: %s (was %s)", describe(hp), describe(hp1))
	}
	u.mustSetGet(app1.ID, "", "new-agent-old-panel")
	u.logf("2. under new agent + old panel: %s", u.clients(app1.ID))

	r.stopPanel()
	u.logf("2. old panel stopped")
	since = time.Now()
	r.startPanel(newPanel, "new")
	r.api.login(email, password)
	n = r.waitOnline(since)
	u.logf("2. new panel up, node online: version %q, warnings %v", n.Version, n.Warnings)
	// Hello.db_forwarder: the forwarder only runs (and the agent only advertises it) with its
	// interface and DNS listeners; the agent resolver label on new containers is the other half.
	if out, err := r.exec(10*time.Second, nil, "ip", "-o", "link", "show", "dev", "berth-vip"); err != nil {
		t.Fatalf("no berth-vip interface (forwarder not running): %v %s", err, out)
	}
	u.logf("2. legacy containers by environment (Heartbeat.legacy_resolvers): %v", u.legacy())
	// Give the panel's forwarder pass (every 30 s) two rounds: the legacy app must keep the proxies.
	time.Sleep(70 * time.Second)
	hp2 := r.haproxies()
	if describe(hp2) != describe(hp1) {
		t.Fatalf("HAProxy changed while a legacy app runs: %s (was %s)", describe(hp2), describe(hp1))
	}
	got = u.resolve(app1.ID, u.slug)
	if hpIPs[got] == "" {
		t.Fatalf("legacy app: slug resolves to %q", got)
	}
	u.mustSetGet(app1.ID, "", "step2")
	c2 := u.clients(app1.ID)
	u.logf("2. after 70 s: HAProxy unchanged (%s); legacy app %s -> %s; %s", describe(hp2), u.slug, got, c2)
	if len(c2.subCloses) != len(base1.subCloses) || len(c2.wSessions) != len(base1.wSessions) {
		t.Fatalf("subscriber or writer reconnected across the agent/panel upgrade: %s (before: %s)", c2, base1)
	}
	if n := u.publish(app1.ID, "m2"); n != 2 || !waitFor(10*time.Second, func() bool { return u.subGot(app1.ID, "m2") && sub.got("m2") }) {
		t.Fatalf("subscribers after the upgrade: PUBLISH reached %d; %s", n, sub)
	}
	if _, cl, _ := sub.snapshot(); cl != 0 {
		t.Fatalf("the external TLS session closed across the agent/panel upgrade: %s", sub)
	}
	u.logf("2. the subscribers opened before the upgrade (app, external TLS) still receive (PUBLISH m2 reached 2)")
	for _, l := range u.panelLogLines("forwarder") {
		u.logf("   panel: %s", l)
	}

	// ================= 3. redeploy the app =================
	start = time.Now()
	u.waitLive(u.org, u.deploy(u.org, u.app, u.prod), 5*time.Minute)
	app2 := u.appCtr()
	ins = u.inspect(app2.ID)
	var gw string
	for nn, ni := range ins.NetworkSettings.Networks {
		if strings.HasPrefix(nn, "berth-") {
			gw = ni.Gateway
		}
	}
	u.logf("3. app redeployed in %v: %s, berth.resolver %q, DNS %v (bridge gateway %s)", time.Since(start).Round(time.Second), app2.Name, ins.Config.Labels["berth.resolver"], ins.HostConfig.DNS, gw)
	if ins.Config.Labels["berth.resolver"] != "agent" || len(ins.HostConfig.DNS) == 0 || ins.HostConfig.DNS[0] != gw {
		t.Fatalf("redeployed app: label %q DNS %v gateway %s", ins.Config.Labels["berth.resolver"], ins.HostConfig.DNS, gw)
	}
	hp3 := r.haproxies()
	got = u.resolve(app2.ID, u.slug)
	how := "an HAProxy proxy alias (Docker DNS) " + hpIPs[got]
	if vipRE.MatchString(got) {
		how = "a virtual IP (agent DNS)"
	} else if hpIPs[got] == "" {
		t.Fatalf("redeployed app: slug resolves to %q", got)
	}
	u.mustSetGet(app2.ID, "", "step3")
	u.logf("3. redeployed app: %s -> %s, i.e. %s; HAProxy now: %s; legacy: %v", u.slug, got, how, describe(hp3), u.legacy())
	u.startClients(app2.ID)
	_, tlsBefore4, _ := sub.snapshot()

	// ================= 4. redeploy the database: forwarder mode =================
	pBefore := u.primary()
	start = time.Now()
	dep := u.deploy(u.org, u.db, u.prod)
	evs = u.waitLive(u.org, dep, 15*time.Minute)
	u.logf("4. database redeployed in %v (HAProxy before: %s)", time.Since(start).Round(time.Second), describe(hp3))
	u.logEvents(evs, nil)
	retiredAtDeploy := false
	for _, e := range evs {
		// An ordinary proxy "is retired"; the one publishing the external port hands it to the
		// dataplane.
		retiredAtDeploy = retiredAtDeploy || strings.Contains(e.Message, "is retired") || strings.Contains(e.Message, "the agent's dataplane serves it from now on")
	}
	if !retiredAtDeploy {
		t.Errorf("the database's deployment kept its HAProxy proxy (the background pass retires it later, a second reconnect)")
	}
	var hp4 []ctr
	ok := waitFor(3*time.Minute, func() bool { hp4 = r.haproxies(); return len(hp4) == 0 })
	u.logf("4. HAProxy containers %v after the deployment went live: %s", time.Since(start).Round(time.Second), describe(hp4))
	if !ok {
		t.Fatalf("HAProxy containers remain in forwarder mode: %s", describe(hp4))
	}
	for _, l := range u.panelLogLines("forwarder") {
		u.logf("   panel: %s", l)
	}
	got = u.resolve(app2.ID, u.slug)
	if !vipRE.MatchString(got) {
		t.Fatalf("forwarder mode: slug resolves to %q, not a virtual IP", got)
	}
	vip := got
	if out, _ := r.exec(10*time.Second, nil, "ip", "-o", "addr", "show", "dev", "berth-vip"); !strings.Contains(out, vip+"/") {
		t.Fatalf("%s not on berth-vip: %s", vip, out)
	}
	u.mustSetGet(app2.ID, "", "step4")
	u.mustSetGet(app2.ID, vip, "step4-vip")
	if role, _ := u.redis(app2.ID, "", "ROLE"); !strings.HasPrefix(role, "master") {
		t.Fatalf("ROLE through the forwarder: %q", role)
	}
	pAfter := u.primary()
	c4 := u.waitSubscribed(app2.ID, 1, 30*time.Second)
	u.logf("4. app: %s -> %s (VIP on berth-vip); SET/GET/ROLE=master; primary m%d -> m%d; %s", u.slug, vip, pBefore.Ordinal, pAfter.Ordinal, c4)
	// The subscriber must be on the forwarder now (its last connect resolved the VIP); if it
	// reconnected before the proxies went, wait for the next reconnect.
	if !strings.HasSuffix(c4.subConnects[len(c4.subConnects)-1], " "+vip) {
		c4 = u.waitSubscribed(app2.ID, len(c4.subConnects)+1, 60*time.Second)
		if !strings.HasSuffix(c4.subConnects[len(c4.subConnects)-1], " "+vip) {
			t.Fatalf("subscriber not on the forwarder: %s", c4)
		}
	}
	if len(c4.subCloses) != 1 {
		t.Errorf("subscriber reconnected %d times while the proxies retired, want 1: %s", len(c4.subCloses), c4)
	}
	idleFrom := time.Now()
	nConn := len(c4.subConnects)
	u.logf("4. subscriber on the forwarder; idling 2m15s")
	time.Sleep(135 * time.Second)
	c4b := u.clients(app2.ID)
	if len(c4b.subConnects) != nConn {
		t.Fatalf("idle subscriber reconnected: %s", c4b)
	}
	if n := u.publish(app2.ID, "m4"); n != 2 || !waitFor(10*time.Second, func() bool { return u.subGot(app2.ID, "m4") }) {
		t.Fatalf("idle subscriber after %v: PUBLISH reached %d", time.Since(idleFrom).Round(time.Second), n)
	}
	u.logf("4. after %v idle the subscriber is still connected and receives (PUBLISH m4 reached 1); %s", time.Since(idleFrom).Round(time.Second), c4b)
	// The external port: the same port, host and certificate, now served by the dataplane; its
	// clients reconnected once.
	serial4, role4, err := d.tlsSerialRole(r.dindIP, d.caPool)
	if err != nil || role4 != "master" || serial4 != serial1 {
		t.Fatalf("external TLS after forwarder mode: role %q serial %s (was %s): %v", role4, serial4, serial1, err)
	}
	if !sub.got("m4") {
		t.Fatalf("the TLS subscriber does not receive after the move to the dataplane: %s", sub)
	}
	_, tlsAfter4, _ := sub.snapshot()
	u.logf("4. external TLS port %d: no HAProxy, same certificate (serial %s) verifies with the same ca.pem, ROLE master; TLS subscriber closes during step 4: %d; %s",
		d.extPort, serial4, tlsAfter4-tlsBefore4, sub)
	if tlsAfter4-tlsBefore4 > 2 {
		t.Errorf("the external TLS subscriber reconnected %d times during the move (want at most one per reconnect cause)", tlsAfter4-tlsBefore4)
	}

	// ================= 5. switchover =================
	before := u.primary()
	c5a := u.clients(app2.ID)
	start = time.Now()
	evs = u.waitLive(u.org, u.deploy(u.org, u.db, u.prod), 15*time.Minute)
	after := u.primary()
	u.logf("5. database redeployed again in %v: primary m%d (%s) -> m%d (%s); members %s", time.Since(start).Round(time.Second),
		before.Ordinal, before.InstanceID, after.Ordinal, after.InstanceID, describeMembers(u.members()))
	u.logEvents(evs, func(m string) bool {
		m = strings.ToLower(m)
		return strings.Contains(m, "primary") || strings.Contains(m, "failover") || strings.Contains(m, "switch") || strings.Contains(m, "warning")
	})
	if after.Ordinal == before.Ordinal {
		t.Fatalf("the redeploy did not switch the primary (m%d)", after.Ordinal)
	}
	c5 := u.waitSubscribed(app2.ID, len(c5a.subConnects)+1, 60*time.Second)
	if role, _ := u.redis(app2.ID, "", "ROLE"); !strings.HasPrefix(role, "master") {
		t.Fatalf("ROLE through the slug after the switchover: %q", role)
	}
	u.mustSetGet(app2.ID, "", "step5")
	waitFor(30*time.Second, func() bool { c, cl, _ := sub.snapshot(); return c == cl+1 })
	time.Sleep(time.Second)
	if n := u.publish(app2.ID, "m5"); n != 2 || !waitFor(10*time.Second, func() bool { return u.subGot(app2.ID, "m5") }) {
		t.Fatalf("resubscribed subscriber: PUBLISH reached %d", n)
	}
	if hp := r.haproxies(); len(hp) != 0 {
		t.Fatalf("HAProxy came back: %s", describe(hp))
	}
	u.logf("5. after the switchover: ROLE=master through the slug, SET/GET ok, resubscribed subscriber receives (m5); HAProxy: none")
	u.logf("5. clients during step 5: subscriber connects %d -> %d, writer sessions %d -> %d, writer errors %d -> %d (new: %v)",
		len(c5a.subConnects), len(c5.subConnects), len(c5a.wSessions), len(c5.wSessions), len(c5a.wErrors), len(c5.wErrors), firstN(c5.wErrors[len(c5a.wErrors):], 10))
	u.logf("5. subscriber timeline: %v / %v", c5.subConnects, c5.subCloses)

	// ================= 6. isolation =================
	var p2 struct {
		Project struct{ ID string } `json:"project"`
		Env     struct{ ID string } `json:"production_environment"`
	}
	r.api.do("POST", "/orgs/"+u.org+"/projects", map[string]string{"name": "other"}, &p2)
	other := u.service(p2.Project.ID, "spy")
	u.waitLive(u.org, u.deploy(u.org, other, p2.Env.ID), 5*time.Minute)
	var p3 struct {
		Project struct{ ID string } `json:"project"`
		Env     struct{ ID string } `json:"production_environment"`
	}
	r.api.do("POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "bravo"}, &p3)
	var sb struct{ ID string }
	r.api.do("POST", "/orgs/"+orgB.ID+"/projects/"+p3.Project.ID+"/services", map[string]any{
		"name": "spy", "source": map[string]any{"type": "image", "image": appImage}, "command": []string{"sleep", "1000000"},
	}, &sb)
	u.waitLive(orgB.ID, u.deploy(orgB.ID, sb.ID, p3.Env.ID), 5*time.Minute)
	stable := pu.Hostname()
	for _, sp := range []struct{ name, svc, env string }{{"another project of the org", other, p2.Env.ID}, {"another org", sb.ID, p3.Env.ID}} {
		c := u.one(map[string]string{"berth.service": sp.svc, "berth.env": sp.env})
		for _, name := range []string{u.slug, stable} {
			if ip := u.resolve(c.ID, name); ip != "" {
				t.Fatalf("%s resolves %q to %s", sp.name, name, ip)
			}
		}
		if out, err := u.in(c.ID, 10*time.Second, "timeout", "5", "redis-cli", "-h", vip, "-p", "6379", "PING"); err == nil || strings.Contains(out, "PONG") || strings.Contains(out, "NOAUTH") {
			t.Fatalf("%s reached %s:6379: %v %q", sp.name, vip, err, out)
		} else {
			u.logf("6. %s (%s): %q and %q do not resolve; %s:6379: %q (%v)", sp.name, c.Name, u.slug, stable, vip, out, err)
		}
	}
	// ================= 7. agent crash and restart: nothing disconnects =================
	if !waitFor(30*time.Second, func() bool { c, cl, _ := sub.snapshot(); return c == cl+1 }) {
		t.Fatalf("TLS subscriber not connected: %s", sub)
	}
	time.Sleep(2 * time.Second)
	base := u.clients(app2.ID)
	_, tlsBase, _ := sub.snapshot()
	r.stopAgent("-KILL")
	time.Sleep(5 * time.Second)
	d.steady("7. agent killed (-9)", app2.ID, base, sub, tlsBase, true)
	since = time.Now()
	r.startAgent("new-after-kill")
	r.waitOnline(since)
	d.steady("7. agent back after kill -9", app2.ID, base, sub, tlsBase, true)
	since = time.Now()
	r.stopAgent()
	r.startAgent("new-restart")
	r.waitOnline(since)
	d.steady("7. agent restart", app2.ID, base, sub, tlsBase, true)
	if hp := r.haproxies(); len(hp) != 0 {
		t.Fatalf("HAProxy came back: %s", describe(hp))
	}

	// the app itself still works, and the final client summary
	u.mustSetGet(app2.ID, "", "end")
	u.logf("end. %s; %s", u.clients(app2.ID), sub)
}

func waitFor(limit time.Duration, f func() bool) bool {
	deadline := time.Now().Add(limit)
	for {
		if f() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}
