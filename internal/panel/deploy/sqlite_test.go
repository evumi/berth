package deploy

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// newSQLiteEnv runs the orchestrator against the real SQLite store and secrets box, so the
// state machine is checked against the store's actual CAS, instance and route-table semantics.
func newSQLiteEnv(t *testing.T) *tenv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := sqlite.Open(testDBPathAt(t, filepath.Join(dir, "berth.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	box, err := secrets.New(bytes.Repeat([]byte{9}, 32), db.System())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.System().CreateUser(ctx, &core.User{ID: "usr_1", Email: "a@example.org", Name: "A", PasswordHash: "x"}); err != nil {
		t.Fatal(err)
	}
	key, err := box.NewOrgKey("org_1")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.System().CreateOrg(ctx, &core.Org{ID: "org_1", Slug: "acme", Name: "Acme"}, "usr_1", key); err != nil {
		t.Fatal(err)
	}
	os := db.Org("org_1")
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj_1", Slug: "shop", Name: "Shop"})
	if err != nil {
		t.Fatal(err)
	}
	v := &core.Variable{ID: "var_1", OrgID: "org_1", ProjectID: "prj_1", EnvironmentID: env.ID, Key: "DB_PASSWORD"}
	if err := box.EncryptVariable(ctx, v, []byte(secretValue)); err != nil {
		t.Fatal(err)
	}
	if err := os.SetVariable(ctx, v); err != nil {
		t.Fatal(err)
	}
	for i, n := range []string{"node1", "node2"} {
		if err := db.System().UpsertNode(ctx, &core.Node{ID: n, Name: n, Status: core.NodeOnline, Worker: true, Ingress: n == "node1", MemoryMB: 8000, BackendIP: fmt.Sprintf("10.0.0.%d", i+1)}); err != nil {
			t.Fatal(err)
		}
	}
	e := &tenv{t: t, st: db, secrets: box, agents: newFakeAgents(t), org: "org_1", proj: "prj_1", env: env.ID, dir: dir}
	e.agents.nodes = db.System()
	e.start()
	return e
}

func TestSQLiteStore(t *testing.T) {
	e := newSQLiteEnv(t)
	e.service("svc_web", func(s *core.Service) { s.Replicas = 2 })

	d1 := e.queue("svc_web", nil)
	e.wait(d1.ID, core.DeployLive)
	run := e.agents.cmds("run")[0].msg.GetRun()
	if run.Env["DB_PASSWORD"] != secretValue || !contains(run.Redact, secretValue) {
		t.Fatalf("secrets box values not passed: %v / %v", run.Env, run.Redact)
	}
	d2 := e.queue("svc_web", nil)
	e.wait(d2.ID, core.DeployLive)
	e.settle()
	if e.supersededStatus(d1.ID) != core.DeploySuperseded {
		t.Fatal("d1 not superseded")
	}
	for _, i := range e.instances(d1.ID) {
		if i.State != core.InstanceStopped {
			t.Fatalf("old %+v", i)
		}
	}
	if r := e.routed("svc_web"); len(r) != 1 || r[d2.ID] != 2 {
		t.Fatalf("routed = %v", r)
	}
	routes := e.agents.cmds("routes")
	y := string(routes[len(routes)-1].msg.GetRoutes().TraefikYaml)
	var document struct {
		HTTP struct {
			Routers map[string]struct {
				Rule    string
				Service string
			}
			Services map[string]struct {
				LoadBalancer struct {
					Servers []struct{ URL string }
				} `yaml:"loadBalancer"`
			}
		}
	}
	if err := yaml.Unmarshal([]byte(y), &document); err != nil {
		t.Fatal(err)
	}
	serviceName := routing.ServiceName("svc_web", e.env)
	var webRoute bool
	for _, route := range document.HTTP.Routers {
		if route.Rule == "Host(`web.example.org`)" && route.Service == serviceName {
			webRoute = true
		}
	}
	if !webRoute {
		t.Fatalf("missing web route to %s:\n%s", serviceName, y)
	}
	backends := map[string]bool{}
	for _, server := range document.HTTP.Services[serviceName].LoadBalancer.Servers {
		backends[server.URL] = true
	}
	if len(backends) != 2 {
		t.Fatalf("web backends = %v", backends)
	}
	for _, instance := range e.instances(d2.ID) {
		if !backends["http://"+instance.BackendAddr] {
			t.Fatalf("live instance missing from web backends: %+v / %v", instance, backends)
		}
	}
	evs, _ := e.st.Org(e.org).DeployEvents(context.Background(), d2.ID)
	if len(evs) < 5 {
		t.Fatalf("events = %v", evs)
	}

	// A failing deploy is reverted through the real store too, and the error is scrubbed.
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil {
			r := okRes(m)
			r.Result = &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: false, Detail: "env dump: " + secretValue}}
			return r, nil, true
		}
		return nil, nil, false
	})
	d3 := e.queue("svc_web", nil)
	f := e.wait(d3.ID, core.DeployFailed)
	if strings.Contains(f.Error, secretValue) {
		t.Fatalf("secret leaked: %q", f.Error)
	}
	if r := e.routed("svc_web"); len(r) != 1 || r[d2.ID] != 2 {
		t.Fatalf("routed after failure = %v", r)
	}
	for _, i := range e.instances(d3.ID) {
		if i.State != core.InstanceFailed || i.Weight != 0 {
			t.Fatalf("failed deploy instance %+v", i)
		}
	}
}
