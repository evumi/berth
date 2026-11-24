package api

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbingress"
)

type fakeDBIngress struct {
	states   map[string][]dbingress.NodeState
	triggers int
}

func (f *fakeDBIngress) States(svc string) []dbingress.NodeState { return f.states[svc] }
func (f *fakeDBIngress) Trigger()                                { f.triggers++ }

type ingressResp struct {
	Ingress  ingressView `json:"ingress"`
	Warnings []hint      `json:"warnings"`
}

func (r ingressResp) has(code string) bool {
	for _, w := range r.Warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}

func TestExternalIngressAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	fake := &fakeHTTPSManager{}
	readyPlatformTLS(t, h, fake)
	fi := &fakeDBIngress{states: map[string][]dbingress.NodeState{}}
	h.s.d.DatabaseIngress = fi
	c := w.owner // platform admin and owner of org A
	ctx := context.Background()
	for _, n := range []core.Node{
		{ID: "nod_ing1", Name: "sg-ingress", Region: "sg", Status: core.NodeOnline, PublicIP: "203.0.113.51", ExternalAllowlist: true},
		{ID: "nod_ing2", Name: "us-ingress", Region: "us", Status: core.NodeOnline, PublicIP: "203.0.113.52", ExternalAllowlist: true},
		{ID: "nod_plain", Name: "plain", Status: core.NodeOnline, PublicIP: "203.0.113.53"},
		{ID: "nod_pod", Name: "pod-ingress", Status: core.NodeOnline, PublicIP: "203.0.113.54", ExternalAllowlist: true, ContainerEngine: core.EnginePodman},
	} {
		n := n
		must(t, h.db.System().UpsertNode(ctx, &n))
	}
	projectBase := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	pg := createDatabase(t, c, projectBase, "pg-ing", "postgres")
	route := "/orgs/" + w.orgA + "/services/" + pg.ID + "/external-access"
	ing := route + "/ingress"

	// External access with the platform certificate first.
	c.must(409, "PUT", ing, map[string]any{"enabled": true, "nodes": []string{"nod_ing1"}}, nil)
	c.must(422, "PUT", ing, map[string]any{"nodes": []string{"nod_ing1"}}, nil) // enabled is required
	var er extResp
	c.must(200, "PUT", route, map[string]any{"enabled": true, "tls_issuer": "platform", "allow_cidrs": []string{"203.0.113.0/24"}}, &er)
	port := er.Connection.External.Port
	if port == 0 {
		t.Fatalf("no port: %+v", er.Connection.External)
	}

	// A node the platform admin did not authorize cannot be selected; nor an unknown one.
	c.must(422, "PUT", ing, map[string]any{"enabled": true, "nodes": []string{"nod_ing1"}}, nil)
	c.must(422, "PUT", ing, map[string]any{"enabled": true, "nodes": []string{"nod_missing"}}, nil)
	c.must(200, "PATCH", "/nodes/nod_ing1", map[string]any{"database_ingress": true}, nil)
	c.must(200, "PATCH", "/nodes/nod_ing2", map[string]any{"database_ingress": true}, nil)
	c.must(200, "PATCH", "/nodes/nod_plain", map[string]any{"database_ingress": false}, nil)
	if n, _ := h.db.System().Node(ctx, "nod_ing1"); !n.DatabaseIngress {
		t.Fatal("PATCH did not authorize the node")
	}
	// The allowlist must be enforced on every selected node.
	c.must(200, "PATCH", "/nodes/nod_plain", map[string]any{"database_ingress": true}, nil)
	c.must(409, "PUT", ing, map[string]any{"enabled": true, "nodes": []string{"nod_plain"}}, nil)
	c.must(200, "PATCH", "/nodes/nod_plain", map[string]any{"database_ingress": false}, nil)
	// A Podman node serves listeners like any other (its dataplane, without the forwarder): once
	// authorized it is offered. Whether its agent can is the sync's call (agent_too_old).
	c.must(200, "PATCH", "/nodes/nod_pod", map[string]any{"database_ingress": true}, nil)
	var pv struct {
		Available []struct {
			NodeID string `json:"node_id"`
		} `json:"available"`
	}
	c.must(200, "GET", ing, nil, &pv)
	offered := false
	for _, a := range pv.Available {
		offered = offered || a.NodeID == "nod_pod"
	}
	if !offered {
		t.Fatal("an authorized Podman node is not offered as a database ingress")
	}
	// Validation of the list.
	c.must(422, "PUT", ing, map[string]any{"enabled": true, "nodes": []string{}}, nil)
	c.must(422, "PUT", ing, map[string]any{"enabled": true, "nodes": []string{"nod_ing1", "nod_ing1"}}, nil)

	// Off by default: the GET shows the offer.
	var v ingressView
	c.must(200, "GET", ing, nil, &v)
	if v.Enabled || len(v.Nodes) != 0 || len(v.Available) != 3 {
		t.Fatalf("initial view %+v", v)
	}

	// Enable: no redeploy, ingress nodes in the owner's order, the manager nudged.
	var ir ingressResp
	before := fi.triggers
	fi.states[pg.ID] = []dbingress.NodeState{
		{NodeID: "nod_ing2", State: "serving", Ready: true, ServingSince: time.Unix(1_700_000_000, 0), CheckedAt: time.Unix(1_700_000_010, 0)},
		{NodeID: "nod_ing1", State: "withheld", Reason: "allowlist_not_enforced"},
	}
	c.must(200, "PUT", ing, map[string]any{"enabled": true, "nodes": []string{"nod_ing2", "nod_ing1"}}, &ir)
	if !ir.Ingress.Enabled || ir.Ingress.Port != port || len(ir.Ingress.Nodes) != 2 || ir.Ingress.Nodes[0].NodeID != "nod_ing2" ||
		!ir.Ingress.Nodes[0].Ready || ir.Ingress.Nodes[0].Host != "203.0.113.52" || ir.Ingress.Nodes[1].State != "withheld" || ir.Ingress.Nodes[1].Ready ||
		!ir.has("dns_follows_ready") || fi.triggers == before {
		t.Fatalf("enable: %+v (triggers %d)", ir, fi.triggers)
	}
	a, err := h.db.Org(w.orgA).ExternalAccess(ctx, pg.ID)
	must(t, err)
	if !a.MultiIngress || a.Port != port || !a.Enabled {
		t.Fatalf("stored access %+v", a)
	}

	// The platform certificate is what ingress nodes serve: it cannot be switched away.
	c.must(409, "PUT", route, map[string]any{"enabled": true, "tls_issuer": "self_signed"}, nil)

	// The same port on a node another database already listens on is refused ("conflict"), and
	// the answer names no other database.
	pg2 := createDatabase(t, c, projectBase, "pg-ing2", "postgres")
	route2 := "/orgs/" + w.orgA + "/services/" + pg2.ID + "/external-access"
	c.must(200, "PUT", route2, map[string]any{"enabled": true, "tls_issuer": "platform", "port": port, "allow_cidrs": []string{"203.0.113.0/24"}}, nil)
	r := c.do("PUT", route2+"/ingress", map[string]any{"enabled": true, "nodes": []string{"nod_ing1"}})
	if r.status != 409 {
		t.Fatalf("port taken on the ingress node: %d %s", r.status, r.body)
	}
	if contains(string(r.body), pg.ID) || contains(string(r.body), "pg-ing") {
		t.Fatalf("the conflict names the other database: %s", r.body)
	}
	// A new database cannot take the first one's port as its own pin on a node it listens on
	// either: covered by the store's cross-tenant tests; here the stored row stays unchanged.
	if a2, _ := h.db.Org(w.orgA).ExternalAccess(ctx, pg2.ID); a2.MultiIngress {
		t.Fatal("a refused change was stored")
	}

	// Unsupported engines.
	my := createDatabase(t, c, projectBase, "my-ing", "mysql")
	c.must(200, "PUT", "/orgs/"+w.orgA+"/services/"+my.ID+"/external-access", map[string]any{"enabled": true, "tls_issuer": "platform"}, nil)
	c.must(422, "PUT", "/orgs/"+w.orgA+"/services/"+my.ID+"/external-access/ingress", map[string]any{"enabled": true, "nodes": []string{"nod_ing1"}}, nil)

	// A change of the external access reaches the ingress nodes at once.
	before = fi.triggers
	c.must(200, "PUT", route, map[string]any{"enabled": true, "allow_cidrs": []string{"198.51.100.0/24"}}, nil)
	if fi.triggers == before {
		t.Fatal("an allowlist change was not pushed to the ingress manager")
	}

	// Off: the setting and the list are kept; nothing is published.
	before = fi.triggers
	c.must(200, "PUT", ing, map[string]any{"enabled": false}, &ir)
	if ir.Ingress.Enabled || len(ir.Ingress.Nodes) != 2 || ir.Ingress.Nodes[0].State != "off" || fi.triggers == before {
		t.Fatalf("disable: %+v", ir)
	}
	if a, _ := h.db.Org(w.orgA).ExternalAccess(ctx, pg.ID); a.MultiIngress {
		t.Fatal("still on")
	}
	// Withdrawing a node's authorization nudges the manager too (it closes the listeners).
	before = fi.triggers
	c.must(200, "PATCH", "/nodes/nod_ing1", map[string]any{"database_ingress": false}, nil)
	if fi.triggers == before {
		t.Fatal("revoking a node's authorization was not pushed")
	}
	// Not a platform admin: 403.
	other := h.login("member@example.com", "member password")
	other.must(403, "PATCH", "/nodes/nod_ing1", map[string]any{"database_ingress": true}, nil)
}

// Another organization's database is "not found" for the ingress routes too, and nothing of it
// changes.
func TestExternalIngressCrossOrg(t *testing.T) {
	h, w, _ := p2Harness(t)
	fake := &fakeHTTPSManager{}
	readyPlatformTLS(t, h, fake)
	h.s.d.DatabaseIngress = &fakeDBIngress{}
	a := w.owner
	oa := "/orgs/" + w.orgA
	db := createDatabase(t, a, oa+"/projects/"+w.project+"/services", "pg-x", "postgres")
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	ob := "/orgs/" + orgB.ID
	b.must(404, "GET", ob+"/services/"+db.ID+"/external-access/ingress", nil, nil)
	b.must(404, "PUT", ob+"/services/"+db.ID+"/external-access/ingress", map[string]any{"enabled": true, "nodes": []string{"nod_x"}}, nil)
	// And not through A's own path either: B is no member of A.
	b.must(404, "GET", oa+"/services/"+db.ID+"/external-access/ingress", nil, nil)
}
