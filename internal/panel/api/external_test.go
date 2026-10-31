package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeAllowlists struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (f *fakeAllowlists) SetExternalAllowlist(_ context.Context, orgID, instanceID string, hostPort, containerPort int, cidrs []string, closed bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if closed {
		f.calls = append(f.calls, strings.Join([]string{orgID, instanceID, strconv.Itoa(hostPort), "closed"}, " "))
		return f.err
	}
	f.calls = append(f.calls, strings.Join(append([]string{orgID, instanceID}, cidrs...), " "))
	return f.err
}

type extResp struct {
	Connection       connectionView `json:"connection"`
	Redeploy         redeployView   `json:"redeploy"`
	AllowlistApplied bool           `json:"allowlist_applied"`
	Warnings         []hint         `json:"warnings"`
}

func (r extResp) has(code string) bool {
	for _, w := range r.Warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}

func TestExternalAccessAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	fa := &fakeAllowlists{}
	h.s.d.ExternalAllowlists = fa
	h.s.d.ExternalReservedPorts = []int{9000}
	h.s.d.RegistryAddr = func() string { return "100.64.0.1:5000" }
	c := w.owner
	ctx := context.Background()
	o := "/orgs/" + w.orgA
	var db databaseView
	c.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{"name": "main-db",
		"source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	put := o + "/services/" + db.ID + "/external-access"

	// Connection info: no secret, a placeholder instead.
	var cv connectionView
	r := c.must(200, "GET", o+"/services/"+db.ID+"/connection", nil, &cv)
	in := cv.Internal
	if in.Host != testServiceHostname(t, h, w.orgA, db.ID, w.prod) || in.Port != 5432 || in.User != "app" || in.Database != "app" || in.PasswordVariable != "POSTGRES_PASSWORD" ||
		in.URLTemplate != "postgres://app:<password>@"+testServiceHostname(t, h, w.orgA, db.ID, w.prod)+":5432/app?sslmode=disable" || in.URLVariable != "POSTGRES_URL" {
		t.Fatalf("internal %+v", in)
	}
	if cv.External.Enabled || !cv.External.Available || cv.External.AllowlistEnforced != nil || cv.EnvironmentID != w.prod {
		t.Fatalf("external %+v", cv.External)
	}
	if strings.Contains(string(r.body), "\"allow_cidrs\":null") {
		t.Fatal("allow_cidrs must be an array")
	}
	c.must(200, "GET", o+"/services/"+db.ID+"/connection?environment="+w.preview, nil, &cv)
	if cv.External.Available || cv.EnvironmentID != w.preview || cv.Internal.Host != testServiceHostname(t, h, w.orgA, db.ID, w.preview) || cv.Internal.Host == in.Host {
		t.Fatalf("preview external %+v", cv.External)
	}

	// Only database services.
	c.must(422, "GET", o+"/services/"+w.svc+"/connection", nil, nil)
	c.must(422, "PUT", o+"/services/"+w.svc+"/external-access", map[string]any{"enabled": true}, nil)

	// Validation.
	for _, port := range []int{22, 80, 443, 1023, 3478, 7000, 7001, 8082, 8085, 9000, 5000, 18080, 18443, 32768, 45000, 60999, 41641, 65536, -1} {
		r := c.do("PUT", put, map[string]any{"enabled": true, "port": port})
		var e errorBody
		_ = json.Unmarshal(r.body, &e)
		if r.status != 422 || e.Error.Field != "port" {
			t.Errorf("port %d: %d %s", port, r.status, r.body)
		}
	}
	for i, bad := range [][]string{{"10.0.0.0/8", "not-a-cidr"}, {"10.0.0.0/33"}, {""}, {"fe80::1%eth0/64"}} {
		r := c.do("PUT", put, map[string]any{"enabled": true, "allow_cidrs": bad})
		var e errorBody
		_ = json.Unmarshal(r.body, &e)
		if r.status != 422 || !strings.HasPrefix(e.Error.Field, "allow_cidrs[") {
			t.Errorf("cidrs %d %v: %d %s", i, bad, r.status, r.body)
		}
	}
	many := make([]string, 51)
	for i := range many {
		many[i] = "10.0.0.1"
	}
	c.must(422, "PUT", put, map[string]any{"enabled": true, "allow_cidrs": many}, nil)
	c.must(422, "PUT", put, map[string]any{"port": 25000}, nil) // enabled is required

	// Viewer: forbidden (also covered by TestViewerCannotWrite); member: allowed.
	member := h.login("member@example.com", "member password")

	// Not deployed yet: an auto port is reserved, nothing is redeployed.
	var er extResp
	member.must(200, "PUT", put, map[string]any{"enabled": true, "port": 0, "allow_cidrs": []string{"203.0.113.9", "10.1.2.3/8", "2001:db8::1", "10.0.0.0/8"}}, &er)
	ext := er.Connection.External
	if !ext.Enabled || ext.Port < 20000 || ext.Port > 29999 || ext.RequestedPort != 0 || er.Redeploy.Queued || !er.has("not_deployed") || er.has("open_to_all") {
		t.Fatalf("auto: %+v", er)
	}
	if strings.Join(ext.AllowCIDRs, ",") != "10.0.0.0/8,203.0.113.9/32,2001:db8::1/128" {
		t.Fatalf("normalized cidrs %v", ext.AllowCIDRs)
	}
	// The panel's --public-ip is the default 127.0.0.1: no usable host, so no URL (the UI says
	// how to set one) instead of a broken one.
	if ext.Host != "" || ext.HostSource != "" || ext.URLTemplate != "" || ext.NodeID != "" {
		t.Fatalf("host before placement %+v", ext)
	}
	h.s.d.PublicIP = "203.0.113.50"
	var cvp connectionView
	c.must(200, "GET", o+"/services/"+db.ID+"/connection", nil, &cvp)
	if e := cvp.External; e.Host != "203.0.113.50" || e.HostSource != "panel" || !strings.Contains(e.URLTemplate, "@203.0.113.50:") {
		t.Fatalf("panel --public-ip before placement %+v", e)
	}
	h.s.d.PublicIP = "127.0.0.1"
	autoPort := ext.Port

	// Not placed: nothing is reserved yet (the port is checked on the node the database lands
	// on), so another unplaced database may name the same port and no org squats it everywhere.
	var db2 databaseView
	c.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{"name": "cache",
		"source": map[string]any{"type": "database", "database_kind": "redis"}}, &db2)
	c.must(200, "PUT", o+"/services/"+db2.ID+"/external-access", map[string]any{"enabled": true, "port": autoPort}, nil)
	c.must(200, "PUT", o+"/services/"+db2.ID+"/external-access", map[string]any{"enabled": true, "port": 26379}, &er)
	if !er.has("open_to_all") || !er.Connection.External.OpenToAll {
		t.Fatalf("empty allowlist must warn: %+v", er)
	}
	c.must(200, "PUT", o+"/services/"+db2.ID+"/external-access", map[string]any{"enabled": true, "port": 26379, "allow_cidrs": []string{"0.0.0.0/0"}}, &er)
	if !er.has("open_to_all") || strings.Join(er.Connection.External.AllowCIDRs, ",") != "0.0.0.0/0" {
		t.Fatalf("explicit 0.0.0.0/0: %+v", er)
	}

	// Deployed on a node: the toggle queues a recreate, the node's public IP is the host, and
	// a node that cannot filter says so.
	sys := h.db.System()
	node := &core.Node{ID: "nod_db1", Name: "db-1", Status: core.NodeOnline, Worker: true, PublicIP: "198.51.100.20",
		ExternalAllowlist: false, ExternalAllowlistError: "the agent does not run as root", ExternalPorts: 1}
	if err := sys.UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	os := h.db.Org(w.orgA)
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual", Status: core.DeployLive}
	if err := os.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	inst := &core.Instance{DeploymentID: dep.ID, NodeID: node.ID, ContainerID: "ctr_db", State: core.InstanceHealthy, CreatedAt: time.Now()}
	if err := os.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	kicks := h.deploys.kickCount()
	c.must(409, "PUT", put, map[string]any{"enabled": true, "port": 25432, "allow_cidrs": []string{"203.0.113.0/24"}}, nil)
	node.ExternalAllowlist, node.ExternalAllowlistError = true, ""
	must(t, sys.UpsertNode(ctx, node))
	c.must(200, "PUT", put, map[string]any{"enabled": true, "port": 25432, "allow_cidrs": []string{"203.0.113.0/24"}}, &er)
	ext = er.Connection.External
	if !er.Redeploy.Queued || er.Redeploy.DeploymentID == "" || !er.has("redeploy_queued") || h.deploys.kickCount() == kicks {
		t.Fatalf("port change must redeploy: %+v", er)
	}
	if ext.Port != 25432 || ext.NodeID != node.ID || ext.Host != "198.51.100.20" ||
		ext.URLTemplate != "postgres://app:<password>@198.51.100.20:25432/app?sslmode=verify-full&sslrootcert=ca.pem" {
		t.Fatalf("placed %+v", ext)
	}
	if ext.AllowlistEnforced == nil || !*ext.AllowlistEnforced || ext.AllowlistError != "" || er.has("allowlist_not_enforced") {
		t.Fatalf("allowlist status %+v", ext)
	}
	d, err := os.Deployment(ctx, er.Redeploy.DeploymentID)
	if err != nil || d.Trigger != "config" || d.Status != core.DeployQueued || d.ServiceID != db.ID || d.EnvironmentID != w.prod {
		t.Fatalf("redeploy %+v %v", d, err)
	}
	// The recreated container publishes 25432 (the orchestrator records it before the start).
	must(t, os.HoldExternalPort(ctx, &store.ExternalHold{InstanceID: inst.ID, NodeID: node.ID, Port: 25432, ContainerPort: 6432}))

	// Same port on the same node in another org: conflict, and nothing about the other org.
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	var projB struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "B"}, &projB)
	var dbB databaseView
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects/"+projB.Project.ID+"/services", map[string]any{"name": "pg",
		"source": map[string]any{"type": "database", "database_kind": "postgres"}}, &dbB)
	osB := h.db.Org(orgB.ID)
	depB := &core.Deployment{ServiceID: dbB.ID, EnvironmentID: projB.Env.ID, Trigger: "manual", Status: core.DeployLive}
	must(t, osB.CreateDeployment(ctx, depB))
	must(t, osB.CreateInstance(ctx, &core.Instance{DeploymentID: depB.ID, NodeID: node.ID, ContainerID: "ctr_b", State: core.InstanceHealthy}))
	r = b.do("PUT", "/orgs/"+orgB.ID+"/services/"+dbB.ID+"/external-access", map[string]any{"enabled": true, "port": 25432})
	if r.status != 409 || strings.Contains(string(r.body), w.orgA) || strings.Contains(string(r.body), db.ID) {
		t.Fatalf("cross-org port: %d %s", r.status, r.body)
	}
	b.must(200, "PUT", "/orgs/"+orgB.ID+"/services/"+dbB.ID+"/external-access", map[string]any{"enabled": true, "port": 25433}, nil)

	// Allowlist only: pushed live, no redeploy.
	c.must(200, "PUT", put, map[string]any{"enabled": true, "port": 25432, "allow_cidrs": []string{"203.0.113.0/24", "198.51.100.0/24"}}, &er)
	if er.Redeploy.Queued || !er.AllowlistApplied || len(fa.calls) != 1 || fa.calls[0] != w.orgA+" "+inst.ID+" 198.51.100.0/24 203.0.113.0/24" {
		t.Fatalf("allowlist push: %+v %v", er, fa.calls)
	}
	// The node cannot be told: a redeploy carries the list instead.
	fa.err = errors.New("node offline")
	c.must(200, "PUT", put, map[string]any{"enabled": true, "port": 25432, "allow_cidrs": []string{"198.51.100.0/24"}}, &er)
	if !er.Redeploy.Queued || er.AllowlistApplied {
		t.Fatalf("failed push must redeploy: %+v", er)
	}
	// Unchanged: nothing happens.
	c.must(200, "PUT", put, map[string]any{"enabled": true, "port": 25432, "allow_cidrs": []string{"198.51.100.0/24"}}, &er)
	if er.Redeploy.Queued || er.AllowlistApplied {
		t.Fatalf("no-op: %+v", er)
	}
	// Off: recreated without the port. Until then the running container still publishes it, so
	// it is closed live and stays reserved ("closing"); the node could not be told here.
	c.must(200, "PUT", put, map[string]any{"enabled": false, "port": 25432, "allow_cidrs": []string{"198.51.100.0/24"}}, &er)
	if x := er.Connection.External; !er.Redeploy.Queued || x.Enabled || x.Port != 0 || x.URLTemplate != "" ||
		x.State != "closing" || fmt.Sprint(x.ClosingPorts) != "[25432]" || !er.has("closing") || !er.has("closing_not_applied") {
		t.Fatalf("disable: %+v", er)
	}
	if last := fa.calls[len(fa.calls)-1]; last != w.orgA+" "+inst.ID+" 25432 closed" {
		t.Fatalf("closed push %q", last)
	}
	b.must(409, "PUT", "/orgs/"+orgB.ID+"/services/"+dbB.ID+"/external-access", map[string]any{"enabled": true, "port": 25432}, nil)
	fa.err = nil
	n0 := len(fa.calls)
	c.must(200, "PUT", put, map[string]any{"enabled": false}, &er)
	if er.has("closing_not_applied") || len(fa.calls) != n0+1 {
		t.Fatalf("closed push retried: %+v %v", er, fa.calls)
	}
	// The container is replaced (stopped): the port is free again.
	inst.State = core.InstanceStopped
	must(t, os.UpdateInstance(ctx, inst))
	c.must(200, "GET", o+"/services/"+db.ID+"/connection", nil, &cv)
	if cv.External.State != "disabled" || len(cv.External.ClosingPorts) != 0 {
		t.Fatalf("after replace %+v", cv.External)
	}
	b.must(200, "PUT", "/orgs/"+orgB.ID+"/services/"+dbB.ID+"/external-access", map[string]any{"enabled": true, "port": 25432}, nil)

	// Audit: settings, never credentials.
	entries, err := os.AuditLog(ctx, 50, store.AuditCursor{})
	must(t, err)
	n := 0
	for _, e := range entries {
		if e.Action != "database.external_access" {
			continue
		}
		n++
		if e.Target != "service:"+db.ID && e.Target != "service:"+db2.ID {
			t.Fatalf("audit target %s", e.Target)
		}
		var m map[string]any
		must(t, json.Unmarshal([]byte(e.Meta), &m))
		for _, k := range []string{"enabled", "port", "allow_cidrs", "requested_port"} {
			if _, ok := m[k]; !ok {
				t.Fatalf("audit meta %s lacks %s", e.Meta, k)
			}
		}
		if strings.Contains(strings.ToLower(e.Meta), "password") {
			t.Fatalf("audit meta mentions a password: %s", e.Meta)
		}
	}
	if n < 8 {
		t.Fatalf("audit entries = %d", n)
	}
	assertNoCredential(t, h, w)
}

// assertNoCredential checks that no response carried a database password: every generated
// password is 32 alphanumerics, and the URL template carries the placeholder only.
func assertNoCredential(t *testing.T, h *harness, w *world) {
	t.Helper()
	box := h.box
	vars, err := h.db.Org(w.orgA).Variables(context.Background(), w.prod)
	must(t, err)
	for _, v := range vars {
		if v.Key != "POSTGRES_PASSWORD" && v.Key != "REDIS_PASSWORD" {
			continue
		}
		vals, _, err := box.Resolve(context.Background(), h.db.Org(w.orgA), w.prod, v.ServiceID)
		must(t, err)
		if p := vals[v.Key]; p == "" || h.rec.contains(p) {
			t.Fatalf("password of %s leaked (or empty)", v.Key)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
