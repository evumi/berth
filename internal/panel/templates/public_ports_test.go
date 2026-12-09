package templates

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/compose"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/store"
)

// A template's x-berth-public-ports creates public port rows and reports the host ports.
func TestTemplatePublicPorts(t *testing.T) {
	tpl, err := loadOne(t, "  services:\n    dns:\n      image: example/dns:1\n      ports: ['3000']\n      x-berth-public-ports: ['53/udp', '2222']\n", "")
	if err != nil {
		t.Fatal(err)
	}
	ms, org, p, _, in := setup(t)
	in.Importer.CheckPublicPorts = func(context.Context, store.OrgStore, *compose.Plan) error { return nil }
	in.Importer.AssignPublicPorts = func(ctx context.Context, tx store.Store, orgID string, svc *core.Service, ports []core.ServicePublicPort) ([]core.ServicePublicPort, error) {
		return dbexternal.AssignServicePublicPorts(ctx, tx, orgID, svc.ID, ports, dbexternal.Policy{}, nil)
	}
	res, err := in.Install(context.Background(), org, p.ID, "usr_x", tpl, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.PublicPorts) != 2 {
		t.Fatalf("reported: %+v", res.PublicPorts)
	}
	stored, err := ms.Org(org).ServicePublicPorts(context.Background(), res.Services[0].ID)
	if err != nil || len(stored) != 2 {
		t.Fatalf("stored: %v %+v", err, stored)
	}
	for _, rp := range res.PublicPorts {
		if rp.HostPort < dbexternal.AutoMin || rp.HostPort > dbexternal.AutoMax || rp.Mode != core.PublicPortDirect || rp.Service != "dns" {
			t.Fatalf("reported port: %+v", rp)
		}
		found := false
		for _, sp := range stored {
			found = found || (sp.HostPort == rp.HostPort && sp.ContainerPort == rp.ContainerPort && sp.Protocol == rp.Protocol)
		}
		if !found {
			t.Fatalf("reported %+v not stored: %+v", rp, stored)
		}
	}
}

// Without the hooks (a panel that cannot create public ports) the install is refused clearly.
func TestTemplatePublicPortsNeedHooks(t *testing.T) {
	tpl, err := loadOne(t, "  services:\n    dns:\n      image: example/dns:1\n      ports: ['3000']\n      x-berth-public-ports: ['2222']\n", "")
	if err != nil {
		t.Fatal(err)
	}
	_, org, p, _, in := setup(t)
	if _, err := in.Install(context.Background(), org, p.ID, "usr_x", tpl, nil, false, nil); err == nil {
		t.Fatal("install without public port support succeeded")
	}
}
