package api

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/publictcp"
)

type fakePublicTCPProxy struct {
	syncs atomic.Int32
}

func (f *fakePublicTCPProxy) Sync(context.Context) error {
	f.syncs.Add(1)
	return nil
}
func (f *fakePublicTCPProxy) States() map[string]publictcp.ListenerState {
	return map[string]publictcp.ListenerState{}
}

type fakePublicPortCaps struct {
	udp     bool
	fwd     bool
	proxyV2 bool
}

func (f fakePublicPortCaps) SupportsPublicUDP(string) bool              { return f.udp }
func (f fakePublicPortCaps) SupportsPublicTCPForwarder(string) bool     { return f.fwd }
func (f fakePublicPortCaps) SupportsPublicTCPProxyProtocol(string) bool { return f.proxyV2 }

func TestPublicPortsAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	ftcp := &fakePublicTCPProxy{}
	h.s.d.PublicTCPProxy = ftcp
	h.s.d.PublicPortCaps = fakePublicPortCaps{udp: true, fwd: true, proxyV2: true}
	h.s.d.BaseDomain = "apps.example.com"

	// Ensure a worker/ingress node with ExternalAllowlist is online.
	if err := h.s.d.Store.System().UpsertNode(ctx, &core.Node{
		ID: "nod_1", Name: "ing-1", Status: core.NodeOnline, Worker: true, Ingress: true,
		PublicIP: "203.0.113.10", ExternalAllowlist: true, OfflineState: core.NodeInService,
	}); err != nil {
		t.Fatal(err)
	}

	admin := w.owner // first user in p2Harness is platform admin
	o := "/orgs/" + w.orgA

	// 1. Platform custom port allowlist: valid custom ports accepted, hard-blocked rejected.
	var plat platformPublicPortsView
	admin.must(200, "GET", "/platform/public-ports", nil, &plat)
	admin.must(200, "PUT", "/platform/public-ports", map[string]any{
		"allowed_custom_public_ports": "25565, 1883, 19132",
		"default_udp_rate_limit_pps":  500,
	}, &plat)
	if plat.AllowedCustomPorts != "1883,19132,25565" || plat.DefaultUDPRateLimitPPS != 500 {
		t.Fatalf("saved platform settings = %+v", plat)
	}
	for _, blocked := range []string{"22", "80", "443", "7000", "7001", "8085", "7300", "7301"} {
		admin.must(422, "PUT", "/platform/public-ports", map[string]any{
			"allowed_custom_public_ports": blocked,
		}, nil)
	}
	// Non-admin cannot modify platform settings.
	h.createUser("b@example.com", "b password!")
	other := h.login("b@example.com", "b password!")
	other.must(403, "PUT", "/platform/public-ports", map[string]any{
		"allowed_custom_public_ports": "1883",
	}, nil)

	// 2. Org max_public_ports quota.
	var org core.Org
	admin.must(200, "PATCH", o, map[string]any{"max_public_ports": 2}, &org)
	if org.MaxPublicPorts != 2 {
		t.Fatalf("MaxPublicPorts = %d, want 2", org.MaxPublicPorts)
	}
	var qv quotaView
	admin.must(200, "GET", o+"/quota", nil, &qv)
	if qv.Limits.MaxPublicPorts != 2 || qv.Usage.PublicPorts != 0 {
		t.Fatalf("quotaView = %+v", qv)
	}

	// 3. Create an HTTP multi-replica service and a background single-replica service.
	var web core.Service
	admin.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{
		"name": "broker", "kind": "http", "port": 1883, "replicas": 2,
		"source": map[string]any{"type": "image", "image": "eclipse-mosquitto:2"},
	}, &web)
	var bg core.Service
	admin.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{
		"name": "game", "kind": "background", "replicas": 1,
		"source": map[string]any{"type": "image", "image": "itzg/minecraft-server:latest"},
	}, &bg)
	var dbSvc databaseView
	admin.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{
		"name": "pgdb", "source": map[string]any{"type": "database", "database_kind": "postgres"},
	}, &dbSvc)

	// Database service cannot use /public-ports.
	admin.must(422, "PUT", o+"/services/"+dbSvc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{"container_port": 5432, "protocol": "tcp", "mode": "direct"}},
	}, nil)

	// Multi-replica service rejects direct mode, accepts forwarded TCP + PROXY protocol v2 + custom port 1883!
	admin.must(422, "PUT", o+"/services/"+web.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{"container_port": 1883, "protocol": "tcp", "host_port": 1883, "mode": "direct"}},
	}, nil)
	var webResp publicPortsResponse
	admin.must(200, "PUT", o+"/services/"+web.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{
			"container_port": 1883, "protocol": "tcp", "host_port": 1883,
			"mode": "forwarded", "proxy_protocol": true, "allow_cidrs": []string{"203.0.113.0/24"},
		}},
	}, &webResp)
	if len(webResp.Ports) != 1 || webResp.Ports[0].HostPort != 1883 || !webResp.Ports[0].ProxyProtocol || webResp.Ports[0].ListenerNodeID != "nod_1" {
		t.Fatalf("web public ports = %+v", webResp)
	}
	if ftcp.syncs.Load() == 0 {
		t.Fatal("expected PublicTCPProxy.Sync called for forwarded port")
	}
	if !strings.HasSuffix(webResp.DNSHost, ".tcp.apps.example.com") {
		t.Fatalf("DNSHost = %q", webResp.DNSHost)
	}

	// Unallowed custom port (e.g. 9999) is rejected.
	admin.must(422, "PUT", o+"/services/"+bg.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{"container_port": 9999, "protocol": "udp", "host_port": 9999, "mode": "direct"}},
	}, nil)

	// Direct UDP port on background service succeeds (org now has 2/2 public ports).
	// Pin bg to nod_1 via an existing instance so conflict test below hits nod_1 directly.
	_ = h.s.d.Store.Org(w.orgA).CreateInstance(ctx, &core.Instance{
		ID: "ins_bg", ServiceID: bg.ID, EnvironmentID: w.prod, NodeID: "nod_1", State: core.InstanceHealthy, Weight: 1,
	})
	var bgResp publicPortsResponse
	admin.must(200, "PUT", o+"/services/"+bg.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{
			"container_port": 19132, "protocol": "udp", "host_port": 19132,
			"mode": "direct", "rate_limit_pps": 300,
		}},
	}, &bgResp)
	if len(bgResp.Ports) != 1 || bgResp.Ports[0].HostPort != 19132 || bgResp.Ports[0].Protocol != "udp" || !bgResp.Ports[0].OpenToAll {
		t.Fatalf("bg public ports = %+v", bgResp)
	}

	// Quota exceeded (max_public_ports=2): adding a 3rd port returns 429 quota_exceeded!
	admin.must(429, "PUT", o+"/services/"+bg.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{
			{"container_port": 19132, "protocol": "udp", "host_port": 19132, "mode": "direct"},
			{"container_port": 25565, "protocol": "tcp", "host_port": 25565, "mode": "direct"},
		},
	}, nil)

	// Direct-port service cannot be patched to replicas > 1 or scaled > 1.
	admin.must(422, "PATCH", o+"/services/"+bg.ID, map[string]any{"replicas": 2}, nil)
	admin.must(409, "POST", o+"/services/"+bg.ID+"/scale", map[string]any{"replicas": 2}, nil)

	// Cross-tenant isolation: org B gets 404 on org A's service and 409 without tenant leak on port collision!
	var orgB core.Org
	other.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	other.must(404, "GET", "/orgs/"+orgB.ID+"/services/"+web.ID+"/public-ports", nil, nil)
	var bProj struct {
		Project core.Project `json:"project"`
	}
	other.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]any{"name": "bproj"}, &bProj)
	var bSvc core.Service
	other.must(201, "POST", "/orgs/"+orgB.ID+"/projects/"+bProj.Project.ID+"/services", map[string]any{
		"name": "bsvc", "kind": "http", "port": 1883,
		"source": map[string]any{"type": "image", "image": "eclipse-mosquitto:2"},
	}, &bSvc)
	res := other.must(409, "PUT", "/orgs/"+orgB.ID+"/services/"+bSvc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{
			"container_port": 1883, "protocol": "tcp", "host_port": 1883, "mode": "forwarded",
		}},
	}, nil)
	if strings.Contains(string(res.body), w.orgA) || strings.Contains(string(res.body), web.ID) || strings.Contains(string(res.body), "broker") {
		t.Fatalf("409 response leaked org A tenant details: %s", res.body)
	}
}

type fakePublicPortAllowlists struct {
	calls atomic.Int32
	err   error
}

func (f *fakePublicPortAllowlists) SetPublicPortAllowlist(context.Context, string, string, []core.ServicePublicPort, int, bool) error {
	f.calls.Add(1)
	return f.err
}

type fakeCertsTrigger struct {
	calls atomic.Int32
}

func (f *fakeCertsTrigger) DomainsChanged() { f.calls.Add(1) }

// Regression tests for P0-2, P1-2, P1-3, P1-9, P1-10, P1-11, P1-12, and P2-19.
func TestPublicPortsAPIReviewRegressions(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	ftcp := &fakePublicTCPProxy{}
	fallow := &fakePublicPortAllowlists{}
	fcerts := &fakeCertsTrigger{}
	h.s.d.PublicTCPProxy = ftcp
	h.s.d.PublicPortAllowlists = fallow
	h.s.d.Certs = fcerts
	h.s.d.PublicPortCaps = fakePublicPortCaps{udp: true, fwd: true, proxyV2: true}
	h.s.d.BaseDomain = "apps.example.com"

	// nod_no_fw has ExternalAllowlist=false (ingress), nod_fw has ExternalAllowlist=true (worker).
	_ = h.s.d.Store.System().UpsertNode(ctx, &core.Node{
		ID: "nod_no_fw", Name: "aaa-no-fw", Status: core.NodeOnline, Worker: true, Ingress: true,
		PublicIP: "203.0.113.11", ExternalAllowlist: false, OfflineState: core.NodeInService,
	})
	_ = h.s.d.Store.System().UpsertNode(ctx, &core.Node{
		ID: "nod_fw", Name: "bbb-fw", Status: core.NodeOnline, Worker: true, Ingress: false,
		PublicIP: "203.0.113.12", ExternalAllowlist: true, OfflineState: core.NodeInService,
	})

	admin := w.owner
	o := "/orgs/" + w.orgA
	admin.must(200, "PATCH", o, map[string]any{"max_public_ports": 10}, nil)

	// P0-2 & P2-19: Platform settings reject default_udp_rate_limit_pps > 10000 with field "default_udp_rate_limit_pps"
	// and audit platform.public_ports on success.
	badPlat := admin.must(422, "PUT", "/platform/public-ports", map[string]any{
		"allowed_custom_public_ports": "1883",
		"default_udp_rate_limit_pps":  10001,
	}, nil)
	if !strings.Contains(string(badPlat.body), `"default_udp_rate_limit_pps"`) {
		t.Fatalf("P2-19: expected field default_udp_rate_limit_pps in error, got %s", badPlat.body)
	}
	admin.must(200, "PUT", "/platform/public-ports", map[string]any{
		"allowed_custom_public_ports": "1883,1884,1885",
		"default_udp_rate_limit_pps":  500,
	}, nil)

	var svc core.Service
	admin.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{
		"name": "bgsvc", "kind": "background", "replicas": 1,
		"source": map[string]any{"type": "image", "image": "alpine:3"},
	}, &svc)

	// P0-2: rate_limit_pps > 10000 rejected with 422.
	admin.must(422, "PUT", o+"/services/"+svc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{"container_port": 19132, "protocol": "udp", "mode": "direct", "rate_limit_pps": 10001}},
	}, nil)

	// P1-9: Duplicate (protocol, container_port) across direct and forwarded rejected with 422.
	admin.must(422, "PUT", o+"/services/"+svc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{
			{"container_port": 1883, "protocol": "tcp", "mode": "direct"},
			{"container_port": 1883, "protocol": "tcp", "mode": "forwarded"},
		},
	}, nil)

	// P1-11: Auto-selection with non-empty allow_cidrs skips nod_no_fw (!ExternalAllowlist) and picks nod_fw!
	var resp publicPortsResponse
	admin.must(200, "PUT", o+"/services/"+svc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{
			"container_port": 1883, "protocol": "tcp", "host_port": 1883,
			"mode": "forwarded", "allow_cidrs": []string{"198.51.100.0/24"},
		}},
	}, &resp)
	if len(resp.Ports) != 1 || resp.Ports[0].ListenerNodeID != "nod_fw" {
		t.Fatalf("P1-11: auto-select did not skip !ExternalAllowlist node: %+v", resp.Ports)
	}

	// P1-12: Multi-node dns_address only set on ports matching the DNS A-record node (nod_fw).
	admin.must(200, "PUT", o+"/services/"+svc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{
			{"container_port": 1883, "protocol": "tcp", "host_port": 1883, "mode": "forwarded", "listener_node_id": "nod_fw"},
			{"container_port": 1884, "protocol": "tcp", "host_port": 1884, "mode": "forwarded", "listener_node_id": "nod_no_fw"},
		},
	}, &resp)
	byPort := map[int]publicPortView{}
	for _, p := range resp.Ports {
		byPort[p.ContainerPort] = p
	}
	if byPort[1883].DNSAddress == "" {
		t.Fatalf("P1-12: expected dns_address on primary DNS node port 1883: %+v", byPort[1883])
	}
	if byPort[1884].DNSAddress != "" {
		t.Fatalf("P1-12: port 1884 on different node must NOT advertise mismatched dns_address: %+v", byPort[1884])
	}

	// P1-2: Background service (Port == 0) replacing its first TCP forwarded port (1883 -> 1885) forces redeploy!
	if err := h.s.d.Store.Org(w.orgA).CreateDeployment(ctx, &core.Deployment{
		ID: "dep_bg_1", OrgID: w.orgA, ProjectID: w.project, ServiceID: svc.ID, EnvironmentID: w.prod,
		Status: core.DeployLive, Image: "alpine:3",
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.s.d.Store.Org(w.orgA).CreateInstance(ctx, &core.Instance{
		ID: "ins_bg_1", DeploymentID: "dep_bg_1", ServiceID: svc.ID, EnvironmentID: w.prod, NodeID: "nod_fw", ContainerID: "ctr_bg_1",
		BackendAddr: "100.64.0.1:41883", ExtraBackends: map[int]string{1884: "100.64.0.1:41884"},
		State: core.InstanceHealthy, Weight: 1,
	}); err != nil {
		t.Fatal(err)
	}
	admin.must(200, "PUT", o+"/services/"+svc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{
			{"container_port": 1885, "protocol": "tcp", "host_port": 1885, "mode": "forwarded", "listener_node_id": "nod_fw"},
			{"container_port": 1884, "protocol": "tcp", "host_port": 1884, "mode": "forwarded", "listener_node_id": "nod_fw"},
		},
	}, &resp)
	if !resp.RedeployQueued {
		t.Fatalf("P1-2: replacing first TCP port on background service did not queue redeploy: %+v", resp)
	}

	// P1-10a: Live instance with NO PublicPortHold must queue redeploy instead of calling SetPublicPortAllowlist!
	var dirSvc core.Service
	admin.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{
		"name": "dirsvc", "kind": "background", "replicas": 1,
		"source": map[string]any{"type": "image", "image": "alpine:3"},
	}, &dirSvc)
	if err := h.s.d.Store.Org(w.orgA).CreateDeployment(ctx, &core.Deployment{
		ID: "dep_dir_1", OrgID: w.orgA, ProjectID: w.project, ServiceID: dirSvc.ID, EnvironmentID: w.prod,
		Status: core.DeployLive, Image: "alpine:3",
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.s.d.Store.Org(w.orgA).CreateInstance(ctx, &core.Instance{
		ID: "ins_dir", DeploymentID: "dep_dir_1", ServiceID: dirSvc.ID, EnvironmentID: w.prod, NodeID: "nod_fw", ContainerID: "ctr_dir",
		State: core.InstanceHealthy, Weight: 1,
	}); err != nil {
		t.Fatal(err)
	}
	// Save direct port once (creates config on nod_fw, but ins_dir has NO PublicPortHold yet).
	admin.must(200, "PUT", o+"/services/"+dirSvc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{"container_port": 19132, "protocol": "udp", "host_port": 25132, "mode": "direct"}},
	}, &resp)
	fallow.calls.Store(0)
	// Edit allow_cidrs while ins_dir still has NO PublicPortHold -> must NOT push allowlist, must queue redeploy!
	admin.must(200, "PUT", o+"/services/"+dirSvc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{"container_port": 19132, "protocol": "udp", "host_port": 25132, "mode": "direct", "allow_cidrs": []string{"198.51.100.0/24"}}},
	}, &resp)
	if fallow.calls.Load() != 0 {
		t.Fatalf("P1-10: SetPublicPortAllowlist called %d times for instance without hold", fallow.calls.Load())
	}
	if !resp.RedeployQueued {
		t.Fatalf("P1-10: expected redeploy_queued when live instance has no hold")
	}

	// P1-10b: Once ins_dir holds the port, even if SetPublicPortAllowlist fails, Certs.DomainsChanged
	// and PublicTCPProxy.Sync and audit still execute!
	if err := h.s.d.Store.Org(w.orgA).HoldPublicPort(ctx, &core.PublicPortHold{
		InstanceID: "ins_dir", NodeID: "nod_fw", Protocol: core.PublicPortUDP, HostPort: 25132, ContainerPort: 19132,
	}); err != nil {
		t.Fatal(err)
	}
	fallow.err = errors.New("agent iptables failure")
	certsBefore := fcerts.calls.Load()
	admin.must(500, "PUT", o+"/services/"+dirSvc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{"container_port": 19132, "protocol": "udp", "host_port": 25132, "mode": "direct", "allow_cidrs": []string{"203.0.113.0/24"}}},
	}, nil)
	if fcerts.calls.Load() <= certsBefore {
		t.Fatal("P1-10: Certs.DomainsChanged was skipped after allowlist error")
	}
	fallow.err = nil

	// P1-3: Concurrent quota race on max_public_ports = 1 across two services must allow at most 1!
	var raceOrg core.Org
	admin.must(201, "POST", "/orgs", map[string]string{"name": "QuotaRace"}, &raceOrg)
	admin.must(200, "PATCH", "/orgs/"+raceOrg.ID, map[string]any{"max_public_ports": 1}, nil)
	var rProj struct {
		Project core.Project `json:"project"`
	}
	admin.must(201, "POST", "/orgs/"+raceOrg.ID+"/projects", map[string]any{"name": "rproj"}, &rProj)
	var rs1, rs2 core.Service
	admin.must(201, "POST", "/orgs/"+raceOrg.ID+"/projects/"+rProj.Project.ID+"/services", map[string]any{
		"name": "rs1", "kind": "http", "port": 8080, "source": map[string]any{"type": "image", "image": "nginx:alpine"},
	}, &rs1)
	admin.must(201, "POST", "/orgs/"+raceOrg.ID+"/projects/"+rProj.Project.ID+"/services", map[string]any{
		"name": "rs2", "kind": "http", "port": 8080, "source": map[string]any{"type": "image", "image": "nginx:alpine"},
	}, &rs2)
	var wg sync.WaitGroup
	var okCount, quotaCount atomic.Int32
	for _, sid := range []string{rs1.ID, rs2.ID} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			r := admin.do("PUT", "/orgs/"+raceOrg.ID+"/services/"+id+"/public-ports", map[string]any{
				"ports": []map[string]any{{"container_port": 8080, "protocol": "tcp", "mode": "forwarded", "listener_node_id": "nod_fw"}},
			})
			switch r.status {
			case 200:
				okCount.Add(1)
			case 429:
				quotaCount.Add(1)
			}
		}(sid)
	}
	wg.Wait()
	if okCount.Load() != 1 || quotaCount.Load() != 1 {
		t.Fatalf("P1-3: concurrent quota race got ok=%d quota=%d, want 1 and 1", okCount.Load(), quotaCount.Load())
	}
}

func TestPublicPortsRBACAndProjectIsolation(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	h.s.d.PublicTCPProxy = &fakePublicTCPProxy{}
	h.s.d.PublicPortCaps = fakePublicPortCaps{udp: true, fwd: true, proxyV2: true}
	if err := h.s.d.Store.System().UpsertNode(ctx, &core.Node{
		ID: "nod_rbac", Name: "ing-rbac", Status: core.NodeOnline, Worker: true, Ingress: true,
		PublicIP: "203.0.113.55", ExternalAllowlist: true, OfflineState: core.NodeInService,
	}); err != nil {
		t.Fatal(err)
	}

	o := "/orgs/" + w.orgA
	// Create a second project B and services in both A and B, plus a static site in A.
	var projBResp struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", o+"/projects", map[string]any{"name": "Project B"}, &projBResp)
	projB := projBResp.Project.ID

	var svcA, svcB, staticSvc core.Service
	w.owner.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{
		"name": "svc-a", "kind": "http", "port": 8080,
		"source": map[string]any{"type": "image", "image": "nginx:alpine"},
	}, &svcA)
	w.owner.must(201, "POST", o+"/projects/"+projB+"/services", map[string]any{
		"name": "svc-b", "kind": "http", "port": 8080,
		"source": map[string]any{"type": "image", "image": "nginx:alpine"},
	}, &svcB)
	w.owner.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{
		"name": "docs-static", "kind": "static",
	}, &staticSvc)

	// Static sites report available=false and reject PUT with 422.
	var stResp publicPortsResponse
	w.owner.must(200, "GET", o+"/services/"+staticSvc.ID+"/public-ports", nil, &stResp)
	if stResp.Available {
		t.Fatalf("static site should not allow public ports: %+v", stResp)
	}
	w.owner.must(422, "PUT", o+"/services/"+staticSvc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{"container_port": 8080, "protocol": "tcp", "mode": "forwarded"}},
	}, nil)

	// Create org-wide qa, viewer, eng, project-admin, and selected_projects users (eng on A, qa on A).
	h.createUser("pp-qa@example.com", "qa password!")
	h.createUser("pp-viewer@example.com", "viewer password!")
	h.createUser("pp-eng@example.com", "eng password!")
	padminU := h.createUser("pp-padmin@example.com", "padmin password!")
	h.createUser("pp-scoped-eng@example.com", "scoped eng password!")
	h.createUser("pp-scoped-qa@example.com", "scoped qa password!")

	w.owner.must(201, "POST", o+"/members", map[string]any{"email": "pp-qa@example.com", "role": "qa"}, nil)
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": "pp-viewer@example.com", "role": "viewer"}, nil)
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": "pp-eng@example.com", "role": "eng"}, nil)
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": "pp-padmin@example.com", "role": "viewer"}, nil)
	w.owner.must(200, "PUT", o+"/projects/"+w.project+"/members/"+padminU.ID, map[string]any{"role": "admin"}, nil)
	w.owner.must(201, "POST", o+"/members", map[string]any{
		"email": "pp-scoped-eng@example.com", "role": "viewer", "access_scope": "selected_projects",
		"project_grants": []map[string]any{{"project_id": w.project, "role": "eng"}},
	}, nil)
	w.owner.must(201, "POST", o+"/members", map[string]any{
		"email": "pp-scoped-qa@example.com", "role": "viewer", "access_scope": "selected_projects",
		"project_grants": []map[string]any{{"project_id": w.project, "role": "qa"}},
	}, nil)

	qa := h.login("pp-qa@example.com", "qa password!")
	viewer := h.login("pp-viewer@example.com", "viewer password!")
	eng := h.login("pp-eng@example.com", "eng password!")
	padmin := h.login("pp-padmin@example.com", "padmin password!")
	scopedEng := h.login("pp-scoped-eng@example.com", "scoped eng password!")
	scopedQA := h.login("pp-scoped-qa@example.com", "scoped qa password!")

	putPayload := map[string]any{
		"ports": []map[string]any{{"container_port": 8080, "protocol": "tcp", "mode": "forwarded", "listener_node_id": "nod_rbac"}},
	}
	clearPayload := map[string]any{"ports": []map[string]any{}}

	// Org-wide QA & viewer: read OK (200), mutate blocked (403).
	qa.must(200, "GET", o+"/services/"+svcA.ID+"/public-ports", nil, nil)
	qa.must(403, "PUT", o+"/services/"+svcA.ID+"/public-ports", putPayload, nil)
	viewer.must(200, "GET", o+"/services/"+svcA.ID+"/public-ports", nil, nil)
	viewer.must(403, "PUT", o+"/services/"+svcA.ID+"/public-ports", putPayload, nil)

	// Org-wide eng and project admin on Project A: read + mutate OK; project admin blocked on Project B (403).
	eng.must(200, "PUT", o+"/services/"+svcA.ID+"/public-ports", putPayload, nil)
	padmin.must(200, "PUT", o+"/services/"+svcA.ID+"/public-ports", clearPayload, nil)
	padmin.must(403, "PUT", o+"/services/"+svcB.ID+"/public-ports", putPayload, nil)

	// selected_projects eng (Project A only): allowed on A (200), hidden on B (404 on both GET and PUT).
	scopedEng.must(200, "GET", o+"/services/"+svcA.ID+"/public-ports", nil, nil)
	scopedEng.must(200, "PUT", o+"/services/"+svcA.ID+"/public-ports", putPayload, nil)
	scopedEng.must(404, "GET", o+"/services/"+svcB.ID+"/public-ports", nil, nil)
	scopedEng.must(404, "PUT", o+"/services/"+svcB.ID+"/public-ports", putPayload, nil)

	// selected_projects qa (Project A only): read A (200), mutate A (403), hidden on B (404 on GET and PUT).
	scopedQA.must(200, "GET", o+"/services/"+svcA.ID+"/public-ports", nil, nil)
	scopedQA.must(403, "PUT", o+"/services/"+svcA.ID+"/public-ports", putPayload, nil)
	scopedQA.must(404, "GET", o+"/services/"+svcB.ID+"/public-ports", nil, nil)
	scopedQA.must(404, "PUT", o+"/services/"+svcB.ID+"/public-ports", putPayload, nil)

	// Project-scoped machine tokens (eng and qa on Project A): isolated from Project B with 404.
	var engTok, qaTok struct {
		Secret string `json:"secret"`
	}
	w.owner.must(201, "POST", o+"/machine-tokens", map[string]any{
		"name": "pp-eng-tok", "role": "eng", "project_id": w.project,
		"scopes": []string{"services:read", "services:write"}, "expires_in_days": 7,
	}, &engTok)
	w.owner.must(201, "POST", o+"/machine-tokens", map[string]any{
		"name": "pp-qa-tok", "role": "qa", "project_id": w.project,
		"scopes": []string{"services:read", "services:write"}, "expires_in_days": 7,
	}, &qaTok)

	engBearer := h.client()
	engBearer.bearer = engTok.Secret
	engBearer.must(200, "GET", o+"/services/"+svcA.ID+"/public-ports", nil, nil)
	engBearer.must(200, "PUT", o+"/services/"+svcA.ID+"/public-ports", clearPayload, nil)
	engBearer.must(404, "GET", o+"/services/"+svcB.ID+"/public-ports", nil, nil)
	engBearer.must(404, "PUT", o+"/services/"+svcB.ID+"/public-ports", putPayload, nil)

	qaBearer := h.client()
	qaBearer.bearer = qaTok.Secret
	qaBearer.must(200, "GET", o+"/services/"+svcA.ID+"/public-ports", nil, nil)
	qaBearer.must(403, "PUT", o+"/services/"+svcA.ID+"/public-ports", putPayload, nil)
	qaBearer.must(404, "GET", o+"/services/"+svcB.ID+"/public-ports", nil, nil)
	qaBearer.must(404, "PUT", o+"/services/"+svcB.ID+"/public-ports", putPayload, nil)
}

// A direct public port on a container port that is also an extra (internal) port used to be
// accepted and then failed the next deployment; both orders are 422 now and nothing is saved.
func TestPublicPortExtraPortConflict(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.PublicPortCaps = fakePublicPortCaps{udp: true}
	o := "/orgs/" + w.orgA
	admin := w.owner
	admin.must(200, "PATCH", o, map[string]any{"max_public_ports": 10}, nil)
	var svc core.Service
	admin.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{
		"name": "forgejo", "kind": "http", "port": 3000, "extra_ports": []int{2222},
		"source": map[string]any{"type": "image", "image": "nginx:alpine"},
	}, &svc)
	ports := o + "/services/" + svc.ID + "/public-ports"

	r := admin.must(422, "PUT", ports, map[string]any{"ports": []map[string]any{{"container_port": 2222, "protocol": "tcp", "mode": "direct"}}}, nil)
	if !strings.Contains(string(r.body), "extra_ports") || !strings.Contains(string(r.body), "2222") {
		t.Fatalf("message does not say what to change: %s", r.body)
	}
	var got publicPortsResponse
	admin.must(200, "GET", ports, nil, &got)
	if len(got.Ports) != 0 {
		t.Fatalf("a refused PUT saved ports: %+v", got.Ports)
	}
	// UDP on the same number, the service port itself and an unrelated port are fine.
	admin.must(200, "PUT", ports, map[string]any{"ports": []map[string]any{
		{"container_port": 2222, "protocol": "udp", "mode": "direct"},
		{"container_port": 3000, "protocol": "tcp", "mode": "direct"},
		{"container_port": 4444, "protocol": "tcp", "mode": "direct"},
	}}, nil)

	// The other order: a public port exists, then extra_ports is set to it.
	r = admin.must(422, "PATCH", o+"/services/"+svc.ID, map[string]any{"extra_ports": []int{2222, 4444}}, nil)
	if !strings.Contains(string(r.body), "4444") || !strings.Contains(string(r.body), "extra_ports") {
		t.Fatalf("patch message: %s", r.body)
	}
	admin.must(200, "PATCH", o+"/services/"+svc.ID, map[string]any{"extra_ports": []int{2222}}, nil)
}

// The host_port error states the rule the service API enforces, not the database one.
func TestPublicPortHostPortMessage(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.PublicPortCaps = fakePublicPortCaps{udp: true}
	o := "/orgs/" + w.orgA
	var svc core.Service
	w.owner.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{
		"name": "dns", "kind": "background", "source": map[string]any{"type": "image", "image": "alpine:3"},
	}, &svc)
	for _, hp := range []int{53, 5000} {
		r := w.owner.must(422, "PUT", o+"/services/"+svc.ID+"/public-ports", map[string]any{"ports": []map[string]any{{"container_port": 53, "protocol": "udp", "host_port": hp}}}, nil)
		body := string(r.body)
		if !strings.Contains(body, "20000-29999") || strings.Contains(body, "between 1024 and 65535") {
			t.Fatalf("host_port %d: %s", hp, body)
		}
	}
}

// x-berth-public-ports creates the same public port rows as the API, with allocated host ports
// reported in the import result.
func TestComposeImportPublicPorts(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.PublicPortCaps = fakePublicPortCaps{udp: true}
	o := "/orgs/" + w.orgA
	w.owner.must(200, "PATCH", o, map[string]any{"max_public_ports": 2}, nil)
	path := o + "/projects/" + w.project + "/compose"
	doc := "services:\n  adguard:\n    image: adguard/adguardhome:v0.107.0\n    ports: [\"3000\"]\n    x-berth-public-ports: [\"53/udp\", \"2222/tcp\"]\n"
	var res importResult
	w.owner.must(201, "POST", path, map[string]string{"compose_yaml": doc}, &res)
	if len(res.PublicPorts) != 2 {
		t.Fatalf("public ports: %+v", res.PublicPorts)
	}
	for _, p := range res.PublicPorts {
		if p.HostPort < 20000 || p.HostPort > 29999 || p.Service != "adguard" || p.Mode != core.PublicPortDirect {
			t.Fatalf("allocated: %+v", p)
		}
	}
	var got publicPortsResponse
	w.owner.must(200, "GET", o+"/services/"+res.Services[0].ID+"/public-ports", nil, &got)
	if len(got.Ports) != 2 {
		t.Fatalf("stored ports: %+v", got.Ports)
	}
	// The org quota (2) is enforced for the import as for the API.
	doc2 := strings.Replace(strings.Replace(doc, "adguard", "second", 2), "\"2222/tcp\"", "\"2223/tcp\"", 1)
	r := w.owner.must(422, "POST", path, map[string]string{"compose_yaml": doc2}, nil)
	if !strings.Contains(string(r.body), "limit") {
		t.Fatalf("quota: %s", r.body)
	}
}
