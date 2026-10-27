package gate

import (
	"context"
	"net/url"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/panelurl"
)

// After a switch to the panel domain, the gate's login redirects, the edge table's panel_url
// (which the edges use for /gate/authorize) and the toolbar links use the new URL at once.
func TestPanelURLFollowsSwitch(t *testing.T) {
	w := newWorld(t)
	pu := panelurl.New(panelurl.State{Local: "http://203.0.113.7:7000"})
	w.gate.c.PanelURLFunc = pu.URL
	q := url.Values{"host": {w.prHost}, "rd": {"/"}, "state": {state}}
	ctx := context.Background()
	ds, err := w.db.System().AllDomains(ctx)
	must(t, err)

	for _, tc := range []struct {
		st   panelurl.State
		want string
	}{
		{panelurl.State{Local: "http://203.0.113.7:7000"}, "http://203.0.113.7:7000"},
		{panelurl.State{Local: "http://203.0.113.7:7000", Pending: "berth.example.com"}, "http://203.0.113.7:7000"},
		{panelurl.State{Local: "http://203.0.113.7:7000", Active: "berth.example.com"}, "https://berth.example.com"},
	} {
		pu.Set(tc.st)
		rec := w.authorize(t, q, nil)
		loc, _ := url.Parse(rec.Header().Get("Location"))
		if rec.Code != 302 || loc.Scheme+"://"+loc.Host != tc.want || loc.Path != "/login" {
			t.Fatalf("%+v: login redirect %d %s", tc.st, rec.Code, loc)
		}
		in, err := w.gate.EdgeInput(ctx, ds)
		must(t, err)
		if in.PanelURL != tc.want {
			t.Fatalf("%+v: edge panel_url %q", tc.st, in.PanelURL)
		}
		links := 0
		for _, h := range in.Hosts {
			if h.Deployment != nil && h.Deployment.OpenUrl != "" {
				links++
				if u, _ := url.Parse(h.Deployment.OpenUrl); u.Scheme+"://"+u.Host != tc.want {
					t.Fatalf("%+v: toolbar link %s", tc.st, h.Deployment.OpenUrl)
				}
			}
		}
		if links == 0 {
			t.Fatal("no toolbar link checked")
		}
	}
}

func TestStorageDomainsBypassPreviewProtectionAndToolbar(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	domains := []core.Domain{
		{ID: "api_storage", OrgID: w.alpha.ID, ServiceID: w.svc.ID, EnvironmentID: w.pr1.ID, Hostname: "s3.example.com", StorageEndpoint: true},
		{ID: "public_storage", OrgID: w.alpha.ID, ServiceID: w.svc.ID, EnvironmentID: w.pr1.ID, Hostname: "assets.example.com", StorageBucket: "uploads"},
	}
	in, err := w.gate.EdgeInput(ctx, domains)
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Hosts) != 0 {
		t.Fatalf("S3 requests intercepted: %+v", in.Hosts)
	}
}
