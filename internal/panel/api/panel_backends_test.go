package api

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/panel/routing"
)

type fakeBackends struct {
	origins []string
	pushErr error
}

func (f *fakeBackends) PanelBackends(context.Context) ([]string, error) {
	if f.origins == nil {
		return []string{}, nil
	}
	return f.origins, nil
}

func (f *fakeBackends) SetPanelBackends(_ context.Context, o []string) ([]string, error) {
	v, err := routing.ValidPanelBackends(o)
	if err != nil {
		return nil, err
	}
	f.origins = v
	return v, f.pushErr
}

func TestPanelBackendsAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	member := h.login("member@example.com", "member password")
	c.must(503, "GET", "/nodes/panel-backends", nil, nil)
	h.s.d.PanelBackends = &fakeBackends{}
	member.must(403, "GET", "/nodes/panel-backends", nil, nil)
	member.must(403, "PUT", "/nodes/panel-backends", map[string]any{"backends": []string{"http://100.64.0.9:7000"}}, nil)
	c.must(422, "PUT", "/nodes/panel-backends", map[string]any{"backends": []string{"ftp://100.64.0.9:7000"}}, nil)
	c.must(422, "PUT", "/nodes/panel-backends", map[string]any{"backends": []string{"http://100.64.0.9:7000/path"}}, nil)
	// Plain http only reaches operator networks: a hostname or a public address must be https.
	c.must(422, "PUT", "/nodes/panel-backends", map[string]any{"backends": []string{"http://standby.example.com:7000"}}, nil)
	c.must(422, "PUT", "/nodes/panel-backends", map[string]any{"backends": []string{"http://203.0.113.9:7000"}}, nil)
	var v panelBackendsView
	c.must(200, "PUT", "/nodes/panel-backends", map[string]any{"backends": []string{"HTTPS://Standby.Example.com:7000", "https://standby.example.com:7000", "http://100.64.0.9:7000"}}, &v)
	if len(v.Origins) != 2 || v.Origins[0] != "https://standby.example.com:7000" || v.Origins[1] != "http://100.64.0.9:7000" {
		t.Fatalf("%+v", v)
	}
	c.must(200, "GET", "/nodes/panel-backends", nil, &v)
	if len(v.Origins) != 2 || v.Origins[0] != "https://standby.example.com:7000" {
		t.Fatalf("%+v", v)
	}
}

func TestPanelBackendsEmptyListIsArray(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.PanelBackends = &fakeBackends{}
	var v panelBackendsView
	w.owner.must(200, "GET", "/nodes/panel-backends", nil, &v)
	if v.Origins == nil {
		t.Fatal("GET returned a null origin list")
	}
	w.owner.must(200, "PUT", "/nodes/panel-backends", map[string]any{"backends": []string{}}, &v)
	if v.Origins == nil {
		t.Fatal("PUT returned a null origin list")
	}
}
