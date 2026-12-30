package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/meshadmin"
)

type fakeMeshAdmin struct {
	calls   []string
	err     error
	running bool
}

func (f *fakeMeshAdmin) do(what string) (*meshadmin.Status, error) {
	f.calls = append(f.calls, what)
	if f.err != nil {
		return nil, f.err
	}
	s := &meshadmin.Status{Mode: meshadmin.ModeManaged}
	if f.running {
		s.Operation = &meshadmin.Operation{ID: "mop_1", State: meshadmin.OpRunning}
	}
	return s, nil
}
func (f *fakeMeshAdmin) Status(context.Context) (*meshadmin.Status, error) { return f.do("status") }
func (f *fakeMeshAdmin) Check(context.Context) (*meshadmin.Status, error)  { return f.do("check") }
func (f *fakeMeshAdmin) Adopt(_ context.Context, a string) (*meshadmin.Status, error) {
	return f.do("adopt")
}
func (f *fakeMeshAdmin) Release(_ context.Context, a string) (*meshadmin.Status, error) {
	return f.do("release")
}
func (f *fakeMeshAdmin) Upgrade(_ context.Context, a string) (*meshadmin.Status, error) {
	return f.do("upgrade")
}
func (f *fakeMeshAdmin) Rollback(_ context.Context, a string) (*meshadmin.Status, error) {
	return f.do("rollback")
}
func (f *fakeMeshAdmin) Restart(_ context.Context, a string) (*meshadmin.Status, error) {
	return f.do("restart")
}
func (f *fakeMeshAdmin) SetCertificate(_ context.Context, mode, a string) (*meshadmin.Status, error) {
	return f.do("certificate " + mode)
}
func (f *fakeMeshAdmin) RotateKey(_ context.Context, a string) (*meshadmin.Status, error) {
	return f.do("rotate")
}
func (f *fakeMeshAdmin) Setup(_ context.Context, domain, a string) (*meshadmin.Status, error) {
	return f.do("setup " + domain)
}
func (f *fakeMeshAdmin) CancelSetup(_ context.Context, a string) (*meshadmin.Status, error) {
	return f.do("cancel")
}

func TestMeshRoutes(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	member := h.login("member@example.com", "member password")
	c.must(503, "GET", "/platform/mesh", nil, nil)
	m := &fakeMeshAdmin{}
	h.s.d.Mesh = m
	routes := []struct {
		method, path string
		body         any
		call         string
	}{
		{"GET", "/platform/mesh", nil, "status"},
		{"POST", "/platform/mesh/check", nil, "check"},
		{"POST", "/platform/mesh/adopt", nil, "adopt"},
		{"POST", "/platform/mesh/release", nil, "release"},
		{"POST", "/platform/mesh/upgrade", map[string]any{}, "upgrade"},
		{"POST", "/platform/mesh/rollback", map[string]any{}, "rollback"},
		{"POST", "/platform/mesh/restart", map[string]any{}, "restart"},
		{"PUT", "/platform/mesh/certificate", map[string]any{"mode": "berth"}, "certificate berth"},
		{"POST", "/platform/mesh/api-key/rotate", map[string]any{}, "rotate"},
		{"POST", "/platform/mesh/setup", map[string]any{"domain": "mesh.example.com"}, "setup mesh.example.com"},
		{"POST", "/platform/mesh/setup/cancel", nil, "cancel"},
	}
	for _, r := range routes {
		if got := member.do(r.method, r.path, r.body); got.status != 403 {
			t.Errorf("member %s %s = %d", r.method, r.path, got.status)
		}
	}
	if len(m.calls) != 0 {
		t.Fatalf("a member reached %v", m.calls)
	}
	for _, running := range []bool{false, true} {
		m.running = running
		for _, r := range routes {
			want := 200
			if running && r.method != "GET" {
				want = 202
			}
			c.must(want, r.method, r.path, r.body, nil)
			if got := m.calls[len(m.calls)-1]; got != r.call {
				t.Errorf("%s %s called %q", r.method, r.path, got)
			}
		}
	}
	m.err = &meshadmin.Error{Kind: core.ErrConflict, Reason: meshadmin.Reason{Code: "drift", Message: "The container was changed outside Berth."}}
	if got := c.do("POST", "/platform/mesh/upgrade", map[string]any{}); got.status != 409 || !strings.Contains(string(got.body), "changed outside Berth") || !strings.Contains(string(got.body), `"reason":{"code":"drift"`) {
		t.Errorf("%d %s", got.status, got.body)
	}
	m.err = &meshadmin.Error{Kind: core.ErrInvalid, Field: "domain", Reason: meshadmin.Reason{Message: "domain is not a valid host name."}}
	if got := c.do("POST", "/platform/mesh/setup", map[string]any{"domain": "x"}); got.status != 422 || !strings.Contains(string(got.body), `"field":"domain"`) {
		t.Errorf("%d %s", got.status, got.body)
	}
}
