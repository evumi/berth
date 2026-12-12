package quota

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

func setup(t *testing.T, org core.Org, existing ...core.Service) (store.OrgStore, string) {
	t.Helper()
	ctx := context.Background()
	ms := memstore.New()
	org.ID = ids.New(ids.Org)
	if err := ms.System().CreateOrg(ctx, &org, "usr_x", &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	os := ms.Org(org.ID)
	p := &core.Project{ID: ids.New(ids.Project)}
	if _, err := os.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	for _, s := range existing {
		s.ID, s.ProjectID = ids.New(ids.Service), p.ID
		if err := os.CreateService(ctx, &s); err != nil {
			t.Fatal(err)
		}
	}
	return os, p.ID
}

func svc(replicas, mem, cpu int) core.Service {
	return core.Service{Replicas: replicas, Resources: core.Resources{MemoryMB: mem, CPUMilli: cpu}}
}

func TestCheckServices(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		org      core.Org
		defaults core.Org
		existing []core.Service
		add      []core.Service
		want     string
	}{
		{"within", core.Org{MaxServices: 3}, core.Org{}, []core.Service{svc(1, 512, 1000)}, []core.Service{svc(1, 512, 1000)}, ""},
		{"count", core.Org{MaxServices: 2}, core.Org{}, []core.Service{svc(1, 1, 1), svc(1, 1, 1)}, []core.Service{svc(1, 1, 1)}, "limit of 2 services"},
		{"batch count", core.Org{MaxServices: 3}, core.Org{}, []core.Service{svc(1, 1, 1)}, []core.Service{svc(1, 1, 1), svc(1, 1, 1), svc(1, 1, 1)}, "limit of 3 services"},
		{"memory is replicas x limit", core.Org{MaxMemoryMB: 2048}, core.Org{}, []core.Service{svc(2, 512, 1)}, []core.Service{svc(3, 512, 1)}, "2560 MB"},
		{"cpu", core.Org{MaxCPUMilli: 2000}, core.Org{}, nil, []core.Service{svc(3, 1, 1000)}, "3000 millicores"},
		{"panel default", core.Org{}, core.Org{MaxServices: 1}, []core.Service{svc(1, 1, 1)}, []core.Service{svc(1, 1, 1)}, "limit of 1 services"},
		{"builtin default", core.Org{}, core.Org{}, nil, []core.Service{svc(1, 32769, 1)}, "32768 MB"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			os, _ := setup(t, c.org, c.existing...)
			ptrs := make([]*core.Service, len(c.add))
			for i := range c.add {
				ptrs[i] = &c.add[i]
			}
			err := Checker{Defaults: c.defaults}.CheckServices(ctx, os, ptrs...)
			if c.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var qe *Error
			if !errors.As(err, &qe) || !errors.Is(err, core.ErrQuotaExceeded) || !strings.Contains(qe.Msg, c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestUpdateDoesNotCountTwice(t *testing.T) {
	ctx := context.Background()
	os, _ := setup(t, core.Org{MaxServices: 1, MaxMemoryMB: 1000}, svc(1, 600, 1))
	list, _ := os.Projects(ctx)
	svcs, _ := os.Services(ctx, list[0].ID)
	cur := svcs[0]
	cur.Resources.MemoryMB = 900
	if err := (Checker{}).CheckServices(ctx, os, &cur); err != nil {
		t.Fatalf("update within limits: %v", err)
	}
	cur.Replicas = 2
	if err := (Checker{}).CheckServices(ctx, os, &cur); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("update over memory: %v", err)
	}
}

func TestCheckDeploymentAndPreview(t *testing.T) {
	ctx := context.Background()
	os, pid := setup(t, core.Org{MaxMemoryMB: 100, MaxPreviews: 1}, svc(1, 512, 1))
	if err := (Checker{}).CheckDeployment(ctx, os, &core.Service{Name: "web"}); err == nil || !strings.Contains(err.Error(), "cannot deploy web") {
		t.Fatalf("deployment over quota: %v", err)
	}
	if err := (Checker{}).CheckPreview(ctx, os); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateEnvironment(ctx, &core.Environment{ID: ids.New(ids.Environment), ProjectID: pid, Kind: core.EnvPreview, Name: "pr-1"}); err != nil {
		t.Fatal(err)
	}
	if err := (Checker{}).CheckPreview(ctx, os); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("second preview: %v", err)
	}
}

func TestDedicatedStorageCountsAgainstQuota(t *testing.T) {
	storage := svc(1, 512, 500)
	storage.Platform = core.PlatformStorage
	shared := svc(1, 64, 100)
	shared.Platform = core.PlatformValkey
	os, _ := setup(t, core.Org{MaxServices: 1}, storage, shared)
	u, err := usage(context.Background(), os, nil)
	if err != nil {
		t.Fatal(err)
	}
	if u.Services != 1 || u.MemoryMB != 512 || u.CPUMilli != 500 {
		t.Fatalf("storage usage: %+v", u)
	}
	if err := (Checker{}).CheckServices(context.Background(), os, &core.Service{Replicas: 1}); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("storage service count bypass: %v", err)
	}
}

func TestCheckPublicPorts(t *testing.T) {
	ctx := context.Background()
	os, pid := setup(t, core.Org{MaxPublicPorts: 3}, svc(1, 128, 100), svc(1, 128, 100))
	svcs, err := os.Services(ctx, pid)
	if err != nil || len(svcs) != 2 {
		t.Fatalf("services: %v (%d)", err, len(svcs))
	}
	// One database external port + 2 service public ports = 3 (at limit).
	if err := os.SetExternalAccess(ctx, &store.ExternalAccess{
		ServiceID: svcs[0].ID, Enabled: true, Port: 25432, NodeID: "n1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := (Checker{}).CheckPublicPorts(ctx, os, svcs[1].ID, 2); err != nil {
		t.Fatalf("1 DB + 2 service ports should fit limit 3: %v", err)
	}
	if err := (Checker{}).CheckPublicPorts(ctx, os, svcs[1].ID, 3); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("1 DB + 3 service ports should exceed limit 3: %v", err)
	}
	// Updating existing service's ports replaces its count rather than double-counting.
	if err := os.SetServicePublicPorts(ctx, svcs[1].ID, []core.ServicePublicPort{
		{ID: "p1", ContainerPort: 25565, Protocol: core.PublicPortTCP, HostPort: 25565, Mode: core.PublicPortDirect, ListenerNodeID: "n1"},
		{ID: "p2", ContainerPort: 19132, Protocol: core.PublicPortUDP, HostPort: 29132, Mode: core.PublicPortDirect, ListenerNodeID: "n1"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := (Checker{}).CheckPublicPorts(ctx, os, svcs[1].ID, 2); err != nil {
		t.Fatalf("updating svcs[1] in place should not double-count: %v", err)
	}
	u, err := ReadUsage(ctx, os)
	if err != nil {
		t.Fatal(err)
	}
	if u.PublicPorts != 3 {
		t.Fatalf("ReadUsage.PublicPorts = %d, want 3", u.PublicPorts)
	}
}

func TestStaticSitesHaveIndependentLimits(t *testing.T) {
	ctx := t.Context()
	site := core.Service{Kind: core.ServiceKindStatic, Resources: core.Resources{CPUMilli: 2000, MemoryMB: 512}}
	web := svc(1, 128, 100)
	q := Checker{Defaults: core.Org{MaxStaticSites: 2, MaxServices: 1, MaxStaticMB: 1}}
	os, project := setup(t, core.Org{}, site, site)
	u, err := ReadUsage(ctx, os)
	if err != nil || u.StaticSites != 2 || u.Services != 0 || u.MemoryMB != 0 || u.CPUMilli != 0 {
		t.Fatalf("usage %+v: %v", u, err)
	}
	if err := q.CheckServices(ctx, os, &web); err != nil {
		t.Fatal(err)
	}
	if err := q.CheckServices(ctx, os, &site); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("third artifact admitted: %v", err)
	}
	sites, err := os.Services(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.CheckServices(ctx, os, &sites[0]); err != nil {
		t.Fatal(err)
	}
	if err := q.CheckStaticStorage(ctx, os, (1<<20)+1); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("storage limit bypassed: %v", err)
	}
	os, project = setup(t, core.Org{MaxStaticSites: 1}, web, site)
	for _, entry := range []core.Service{site, web} {
		if err := q.CheckDeployment(ctx, os, &entry); err != nil {
			t.Fatal(err)
		}
	}
	existing, err := os.Services(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range existing {
		if entry.Kind == core.ServiceKindStatic {
			entry.Kind = core.ServiceHTTP
		} else {
			entry.Kind = core.ServiceKindStatic
		}
		if err := q.CheckServices(ctx, os, &entry); !errors.Is(err, core.ErrQuotaExceeded) {
			t.Fatalf("kind conversion bypassed quota: %v", err)
		}
	}
	os, _ = setup(t, core.Org{MaxServices: 1}, web, web)
	if err := q.CheckServices(ctx, os, &site); err != nil {
		t.Fatal(err)
	}
	if err := q.CheckDeployment(ctx, os, &site); err != nil {
		t.Fatal(err)
	}
	os, _ = setup(t, core.Org{MaxStaticSites: 1}, site, site)
	if err := q.CheckDeployment(ctx, os, &web); err != nil {
		t.Fatal(err)
	}
	if err := q.CheckDeployment(ctx, os, &site); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("lowered static limit bypassed: %v", err)
	}
}
