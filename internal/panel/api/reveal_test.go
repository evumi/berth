package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

func TestRevealDatabaseCredentials(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.Credentials = h.box
	c := w.owner
	ctx := context.Background()
	o := "/orgs/" + w.orgA
	var pg, rd, mg databaseView
	c.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{"name": "main-db",
		"source": map[string]any{"type": "database", "database_kind": "postgres"}}, &pg)
	c.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{"name": "cache",
		"source": map[string]any{"type": "database", "database_kind": "redis"}}, &rd)
	c.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{"name": "docs",
		"source": map[string]any{"type": "database", "database_kind": "mongodb"}}, &mg)
	reveal := func(id string) string { return o + "/services/" + id + "/connection/reveal" }

	vals, _, err := h.box.Resolve(ctx, h.db.Org(w.orgA), w.prod, pg.ID)
	must(t, err)
	password := vals["POSTGRES_PASSWORD"]
	if len(password) != 32 {
		t.Fatalf("generated password %d chars", len(password))
	}

	// GET /connection stays value-free.
	r := c.must(200, "GET", o+"/services/"+pg.ID+"/connection", nil, nil)
	if strings.Contains(string(r.body), password) {
		t.Fatal("GET /connection carries the password")
	}

	// Roles: viewers cannot reveal; members can. CSRF applies (POST).
	h.createUser("viewer@example.com", "viewer password")
	c.must(201, "POST", o+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	viewer := h.login("viewer@example.com", "viewer password")
	viewer.must(403, "POST", reveal(pg.ID), nil, nil)
	member := h.login("member@example.com", "member password")
	member.noCSRF = true
	member.must(403, "POST", reveal(pg.ID), nil, nil)
	member.noCSRF = false

	var v revealView
	r = member.must(200, "POST", reveal(pg.ID), nil, &v)
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control %q", r.header.Get("Cache-Control"))
	}
	if v.User != "app" || v.Database != "app" || v.Password != password || v.EnvironmentID != w.prod ||
		v.InternalURL != "postgres://app:"+password+"@"+testServiceHostname(t, h, w.orgA, pg.ID, w.prod)+":5432/app?sslmode=disable" || v.ExternalURL != "" {
		t.Fatalf("reveal %+v", v)
	}

	// A replaced credential is still the credential: the current value is revealed.
	member.must(200, "PUT", "/orgs/"+w.orgA+"/environments/"+w.prod+"/variables",
		map[string]any{"items": []map[string]any{{"service_id": pg.ID, "key": "POSTGRES_PASSWORD", "value": "my-own-password-1234"}}}, nil)
	member.must(200, "POST", reveal(pg.ID), nil, &v)
	if v.Password != "my-own-password-1234" || !strings.Contains(v.InternalURL, ":my-own-password-1234@") {
		t.Fatalf("replaced password %+v", v)
	}

	// External URL once access is on and the node's host is known; IPv6 is bracketed.
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_r1", Name: "r1", ShortEnvironmentDNS: true, Status: core.NodeOnline, Worker: true, PublicIP: "2001:db8:42::7"}))
	os := h.db.Org(w.orgA)
	dep := &core.Deployment{ServiceID: pg.ID, EnvironmentID: w.prod, Trigger: "manual", Status: core.DeployLive}
	must(t, os.CreateDeployment(ctx, dep))
	must(t, os.CreateInstance(ctx, &core.Instance{DeploymentID: dep.ID, NodeID: "nod_r1", ContainerID: "ctr", State: core.InstanceHealthy, CreatedAt: time.Now()}))
	member.must(200, "PUT", o+"/services/"+pg.ID+"/external-access", map[string]any{"enabled": true, "port": 25432}, nil)
	member.must(200, "POST", reveal(pg.ID), nil, &v)
	if v.ExternalURL != "postgres://app:my-own-password-1234@[2001:db8:42::7]:25432/app?sslmode=verify-full&sslrootcert=ca.pem" {
		t.Fatalf("external url %q", v.ExternalURL)
	}

	// Redis and MongoDB URL shapes.
	member.must(200, "POST", reveal(rd.ID), nil, &v)
	if v.User != "default" || v.Database != "0" || !strings.HasPrefix(v.InternalURL, "redis://default:") || !strings.HasSuffix(v.InternalURL, "@"+testServiceHostname(t, h, w.orgA, rd.ID, w.prod)+":6379/0") {
		t.Fatalf("redis %+v", v)
	}
	// A MongoDB created now names its application database; the URL keeps authSource and the set.
	member.must(200, "POST", reveal(mg.ID), nil, &v)
	if v.User != "root" || v.Database != "app" || !strings.HasPrefix(v.InternalURL, "mongodb://root:") || !strings.HasSuffix(v.InternalURL, "@"+testServiceHostname(t, h, w.orgA, mg.ID, w.prod)+":27017/app?authSource=admin&replicaSet=rs0") {
		t.Fatalf("mongodb %+v", v)
	}
	var conn struct {
		Internal struct {
			Database    string `json:"database"`
			URLTemplate string `json:"url_template"`
		} `json:"internal"`
	}
	c.must(200, "GET", o+"/services/"+mg.ID+"/connection", nil, &conn)
	// The name is an encrypted service variable: the view points at it instead of guessing.
	if conn.Internal.Database != "" || !strings.Contains(conn.Internal.URLTemplate, ":27017/"+databases.MongoDatabasePlaceholder+"?authSource=admin") {
		t.Fatalf("mongodb connection %+v", conn)
	}
	// A name the user chose is what link variables and the reveal use; the view never says "app".
	member.must(200, "PUT", o+"/environments/"+w.prod+"/variables", map[string]any{"items": []map[string]any{
		{"key": databases.MongoDatabaseKey, "value": "shop", "service_id": mg.ID}}}, nil)
	member.must(200, "POST", reveal(mg.ID), nil, &v)
	if v.Database != "shop" || !strings.Contains(v.InternalURL, ":27017/shop?authSource=admin") {
		t.Fatalf("named mongodb reveal %+v", v)
	}
	c.must(200, "GET", o+"/services/"+mg.ID+"/connection", nil, &conn)
	if strings.Contains(conn.Internal.URLTemplate, "/app") || conn.Internal.Database == "app" {
		t.Fatalf("named mongodb connection %+v", conn)
	}
	// A MongoDB from before the marker keeps the URL it always had.
	vars, err := h.db.Org(w.orgA).Variables(ctx, w.prod)
	must(t, err)
	for _, x := range vars {
		if x.ServiceID == mg.ID && x.Key == databases.MongoDatabaseKey {
			must(t, h.db.Org(w.orgA).DeleteVariable(ctx, x.ID))
		}
	}
	c.must(200, "GET", o+"/services/"+mg.ID+"/connection", nil, &conn)
	if conn.Internal.Database != "admin" || !strings.Contains(conn.Internal.URLTemplate, ":27017/?authSource=admin") {
		t.Fatalf("legacy mongodb connection %+v", conn)
	}

	// Only database services; other orgs' ids are not found; environments of other projects too.
	member.must(422, "POST", reveal(w.svc), nil, nil)
	member.must(404, "POST", reveal("svc_doesnotexist"), nil, nil)
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	r = b.do("POST", "/orgs/"+orgB.ID+"/services/"+pg.ID+"/connection/reveal", nil)
	if r.status != 404 || strings.Contains(string(r.body), password) {
		t.Fatalf("cross-org: %d %s", r.status, r.body)
	}
	b.must(404, "POST", reveal(pg.ID), nil, nil) // not a member of org A

	// Audit: who revealed which database, never the values.
	entries, err := os.AuditLog(ctx, 100, store.AuditCursor{})
	must(t, err)
	n := 0
	for _, e := range entries {
		if e.Action != "database.credentials_revealed" {
			continue
		}
		n++
		var m map[string]any
		must(t, json.Unmarshal([]byte(e.Meta), &m))
		if m["environment_id"] != w.prod || !strings.HasPrefix(e.Target, "service:") || e.ActorID == "" {
			t.Fatalf("audit %+v", e)
		}
		if strings.Contains(e.Meta, password) || strings.Contains(e.Meta, "my-own-password") || strings.Contains(e.Meta, "://") {
			t.Fatalf("audit carries a credential: %s", e.Meta)
		}
	}
	if n != 6 {
		t.Fatalf("reveal audit entries = %d, want 6", n)
	}
	// Nothing else ever carried a value: every response with the password was a reveal.
	if strings.Contains(string(h.rawDB()), "my-own-password") {
		t.Fatal("password stored in plain text")
	}

	// Rate limit per user: the member has used 6 of revealLimit.
	for i := 6; i < revealLimit; i++ {
		member.must(200, "POST", reveal(pg.ID), nil, nil)
	}
	r = member.do("POST", reveal(pg.ID), nil)
	if r.status != 429 || r.errCode() != codeRateLimited || r.header.Get("Retry-After") == "" || strings.Contains(string(r.body), "my-own-password") {
		t.Fatalf("rate limit: %d %s", r.status, r.body)
	}
	c.must(200, "POST", reveal(pg.ID), nil, nil) // another user is not limited
}

func TestRevealLimiterWindow(t *testing.T) {
	var l revealLimiter
	now := time.Unix(1_800_000_000, 0)
	for i := range revealLimit {
		if ok, _ := l.allow("u", now.Add(time.Duration(i)*time.Second)); !ok {
			t.Fatalf("call %d refused", i)
		}
	}
	ok, wait := l.allow("u", now.Add(time.Minute))
	if ok || wait <= 0 || wait > revealWindow {
		t.Fatalf("over the limit: %v %v", ok, wait)
	}
	if ok, _ := l.allow("u", now.Add(revealWindow+time.Second)); !ok {
		t.Fatal("the window must slide")
	}
}

func TestNodePublicAddress(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_p1", Name: "p1", Status: core.NodeOnline, Worker: true, PublicIP: ""}))
	c := w.owner
	member := h.login("member@example.com", "member password")
	member.must(403, "PATCH", "/nodes/nod_p1", map[string]any{"public_address": "203.0.113.10"}, nil)
	c.must(404, "PATCH", "/nodes/nod_nope", map[string]any{"public_address": "203.0.113.10"}, nil)
	for _, bad := range []string{"not an address", "0.0.0.0", "fe80::1%eth0", "http://x.example.com", "localhost"} {
		c.must(422, "PATCH", "/nodes/nod_p1", map[string]any{"public_address": bad}, nil)
	}
	c.must(422, "PATCH", "/nodes/nod_p1", map[string]any{}, nil)
	var n core.Node
	c.must(200, "PATCH", "/nodes/nod_p1", map[string]any{"public_address": " DB.Example.com. "}, &n)
	if n.PublicAddress != "db.example.com" {
		t.Fatalf("stored %q", n.PublicAddress)
	}
	// Agents never overwrite it.
	got, _ := h.db.System().Node(ctx, "nod_p1")
	got.PublicIP = "198.51.100.30"
	must(t, h.db.System().UpdateNodeIfSerial(ctx, got, got.CertSerial))
	must(t, h.db.System().UpsertNode(ctx, got))
	got, _ = h.db.System().Node(ctx, "nod_p1")
	if got.PublicAddress != "db.example.com" || got.PublicIP != "198.51.100.30" {
		t.Fatalf("after agent writes %+v", got)
	}

	// The host shown for external access: admin address, else node IP, else the panel's
	// --public-ip unless it is loopback (the default), else unknown.
	for _, c := range []struct {
		node         *core.Node
		panel        string
		host, source string
	}{
		{&core.Node{PublicAddress: "db.example.com", PublicIP: "198.51.100.30"}, "203.0.113.1", "db.example.com", "admin"},
		{&core.Node{PublicIP: "198.51.100.30"}, "203.0.113.1", "198.51.100.30", "node"},
		{&core.Node{}, "203.0.113.1", "203.0.113.1", "panel"},
		{nil, "203.0.113.1", "203.0.113.1", "panel"},
		{&core.Node{}, "127.0.0.1", "", ""},
		{nil, "0.0.0.0", "", ""},
	} {
		h.s.d.PublicIP = c.panel
		if host, src := h.s.externalHost(c.node); host != c.host || src != c.source {
			t.Errorf("%+v %s: %s %s", c.node, c.panel, host, src)
		}
	}
	h.s.d.PublicIP = "127.0.0.1"

	// Audited in the platform org.
	entries, err := h.db.Org(w.orgA).AuditLog(ctx, 50, store.AuditCursor{})
	must(t, err)
	found := false
	for _, e := range entries {
		found = found || (e.Action == "node.public_address" && e.Target == "node:nod_p1")
	}
	if !found {
		t.Fatal("no audit entry")
	}
	c.must(200, "PATCH", "/nodes/nod_p1", map[string]any{"public_address": ""}, &n)
	if n.PublicAddress != "" {
		t.Fatal("clear")
	}
}
