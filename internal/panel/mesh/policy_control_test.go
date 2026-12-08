package mesh

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// Control plane over the mesh (docs/CONTROL-PLANE-OVER-MESH.md): every node in the policy,
// whatever its role, may reach the control node's gRPC port over the mesh, and nothing else
// on the control node beyond the configured control ports; the agent's strict check against
// the certificate is the other half of that trust.
func TestPolicyOpensControlGRPCToEveryNode(t *testing.T) {
	nodes := []PolicyNode{
		{ID: "node_wrk", IP: "100.64.0.3", Worker: true},
		{ID: "node_ing", IP: "100.64.0.2", Ingress: true, Worker: true},
		{ID: "node_bld", IP: "100.64.0.4"}, // builder only: neither worker nor ingress
		{ID: "control", IP: "100.64.0.1", Control: true}, // the panel host without an agent
	}
	got, err := RenderPolicy(nodes, PolicyOptions{ControlPorts: []int{7001}, IngressControlPorts: []int{7000}})
	if err != nil {
		t.Fatal(err)
	}
	var doc policyDoc
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Hosts["berth-control"] != "100.64.0.1/32" {
		t.Fatalf("control host %q", doc.Hosts["berth-control"])
	}
	for _, id := range []string{"node_wrk", "node_ing", "node_bld", "control"} {
		alias := hostAlias(id)
		grpc, other := false, []string{}
		for _, r := range doc.ACLs {
			if !slices.Contains(r.Src, alias) {
				continue
			}
			for _, d := range r.Dst {
				switch {
				case d == "berth-control:7001":
					grpc = true
				case strings.HasPrefix(d, "berth-control:") && (d == "berth-control:7000") == (id == "node_ing"):
				case strings.HasPrefix(d, "berth-control:"):
					other = append(other, d)
				}
			}
		}
		if !grpc {
			t.Errorf("%s may not reach the control node's gRPC port", id)
		}
		if len(other) > 0 {
			t.Errorf("%s may reach %v on the control node", id, other)
		}
	}
	// Without a control node in the mesh there is nothing to open: the stream stays public.
	got, _ = RenderPolicy(nodes[:3], PolicyOptions{ControlPorts: []int{7001}})
	if strings.Contains(string(got), "berth-control") {
		t.Fatal("control rule without a control node")
	}
}

// TestPolicyOpensControlWorkerToIngress pins the rule the ingress backend verification relies
// on: the control node, when it is also a worker (the usual single-server-turned-cluster), is
// in the workers destination of the ingress rule, so a promoted ingress node may dial the
// published port range of containers running on the control node over the mesh. Without it a
// new ingress could never serve an app that runs on the control node.
func TestPolicyOpensControlWorkerToIngress(t *testing.T) {
	nodes := []PolicyNode{
		{ID: "node_ctl", IP: "100.64.0.1", Ingress: true, Worker: true, Control: true},
		{ID: "node_ing", IP: "100.64.0.2", Ingress: true, Worker: true},
		{ID: "node_wrk", IP: "100.64.0.3", Worker: true},
	}
	got, err := RenderPolicy(nodes, PolicyOptions{ControlPorts: []int{7001}, IngressControlPorts: []int{7000}})
	if err != nil {
		t.Fatal(err)
	}
	var doc policyDoc
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	want := hostAlias("node_ctl") + ":" + DefaultPublishedPorts
	for _, src := range []string{"node_ing", "node_ctl"} {
		ok := false
		for _, r := range doc.ACLs {
			if slices.Contains(r.Src, hostAlias(src)) && slices.Contains(r.Dst, want) {
				ok = true
			}
		}
		if !ok {
			t.Errorf("%s may not reach the control node's published port range: %s", src, got)
		}
	}
	// A builder-only control node (no workloads) opens no published range.
	nodes[0].Worker = false
	got, _ = RenderPolicy(nodes, PolicyOptions{ControlPorts: []int{7001}})
	if strings.Contains(string(got), want) {
		t.Fatalf("published range opened on a control node that runs no workloads:\n%s", got)
	}
}

// TestPolicyOpensIngressHTTPSToControlOnly ensures the panel host can dial managed integrations
// through any ingress node's HTTPS port over the mesh without exposing :443 to workers/builders.
func TestPolicyOpensIngressHTTPSToControlOnly(t *testing.T) {
	nodes := []PolicyNode{
		{ID: "node_ctl", IP: "100.64.0.1", Control: true},
		{ID: "node_ing", IP: "100.64.0.2", Ingress: true, Worker: true},
		{ID: "node_wrk", IP: "100.64.0.3", Worker: true},
	}
	got, err := RenderPolicy(nodes, PolicyOptions{ControlPorts: []int{7001}, IngressControlPorts: []int{7000}})
	if err != nil {
		t.Fatal(err)
	}
	var doc policyDoc
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	foundControlRule := false
	for _, r := range doc.ACLs {
		for _, d := range r.Dst {
			if !strings.HasSuffix(d, ":443") {
				continue
			}
			if d != "berth-node-ing:443" {
				t.Fatalf("unexpected :443 destination %q (non-ingress node)", d)
			}
			if len(r.Src) != 1 || r.Src[0] != controlAlias {
				t.Fatalf(":443 rule has unexpected src %v, want [%s]", r.Src, controlAlias)
			}
			foundControlRule = true
		}
	}
	if !foundControlRule {
		t.Fatalf("missing control -> ingress:443 rule:\n%s", got)
	}
}
