package routing

import (
	"context"
	"crypto/rand"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

func BenchmarkRoutingRenderLargeCluster(b *testing.B) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	services := make(map[string]core.Service, 100)
	instances := make([]core.Instance, 0, 200)
	domains := make([]core.Domain, 0, 300)
	certs := make([]core.Certificate, 0, 50)

	for s := range 100 {
		svcID := fmt.Sprintf("svc_%03d", s)
		orgID := fmt.Sprintf("org_%02d", s%10)
		projID := fmt.Sprintf("prj_%02d", s%20)
		services[svcID] = core.Service{
			ID: svcID, OrgID: orgID, ProjectID: projID, Slug: svcID, Name: svcID,
			Port: 8080, Public: true,
			Health: core.HealthCheck{Path: "/healthz", TimeoutSeconds: 2},
		}
		for r := range 2 {
			instances = append(instances, core.Instance{
				ID:            fmt.Sprintf("ins_%03d_%d", s, r),
				OrgID:         orgID,
				ServiceID:     svcID,
				EnvironmentID: fmt.Sprintf("env_%02d", s%20),
				DeploymentID:  fmt.Sprintf("dep_%03d", s),
				NodeID:        fmt.Sprintf("nod_%d", r%4),
				BackendAddr:   fmt.Sprintf("100.64.0.%d:%d", (r%4)+1, 30000+s*2+r),
				State:         core.InstanceHealthy,
				Weight:        100,
				CreatedAt:     now.Add(-time.Hour),
			})
		}
	}
	for d := range 300 {
		s := d % 100
		svcID := fmt.Sprintf("svc_%03d", s)
		orgID := fmt.Sprintf("org_%02d", s%10)
		envID := fmt.Sprintf("env_%02d", s%20)
		host := fmt.Sprintf("d%03d.tenant%02d.example.com", d, d%50)
		domains = append(domains, core.Domain{
			ID:            fmt.Sprintf("dom_%03d", d),
			OrgID:         orgID,
			ServiceID:     svcID,
			EnvironmentID: envID,
			Hostname:      host,
			CreatedAt:     now.Add(-2 * time.Hour),
		})
	}
	for c := range 50 {
		certs = append(certs, core.Certificate{
			ID:       fmt.Sprintf("crt_%02d", c),
			Domains:  []string{fmt.Sprintf("*.tenant%02d.example.com", c)},
			CertPEM:  []byte("-----BEGIN CERTIFICATE-----\nBENCHCERT\n-----END CERTIFICATE-----\n"),
			NotAfter: now.Add(30 * 24 * time.Hour),
		})
	}

	in := Input{
		Instances: instances,
		Services:  services,
		Domains:   domains,
		Certs:     certs,
		Now:       now,
		Previews:  map[string]bool{},
		Sleeping:  map[string]bool{},
	}
	opt := Options{
		PanelHost:    "panel.example.com",
		PanelBackend: "http://127.0.0.1:7000",
		NodeTag:      "a1b2c3d4",
		NodeID:       "nod_0",
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rend, err := Render(in, opt)
		if err != nil {
			b.Fatal(err)
		}
		if len(rend.YAML) == 0 {
			b.Fatal("empty YAML")
		}
	}
}

type noopSender struct{}

func (noopSender) Send(_ context.Context, _ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	return &agentpb.CommandResult{
		Ok: true,
		Result: &agentpb.CommandResult_Routes{
			Routes: &agentpb.ApplyRoutesResult{Version: m.GetRoutes().GetVersion(), Confirmed: true},
		},
	}, nil
}

type fixedIngress []core.Node

func (f fixedIngress) IngressNodes(context.Context) ([]core.Node, error) { return f, nil }

func BenchmarkRoutingRefreshMultiIngress(b *testing.B) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(b.TempDir(), "berth.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })

	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	box, err := secrets.New(kek, db.System())
	if err != nil {
		b.Fatal(err)
	}

	user := &core.User{Email: "bench@example.com", Name: "Bench", PasswordHash: "x"}
	if err := db.System().CreateUser(ctx, user); err != nil {
		b.Fatal(err)
	}
	org := &core.Org{Slug: "benchorg", Name: "Bench"}
	if err := db.System().CreateOrg(ctx, org, user.ID, &core.OrgKey{WrappedDEK: []byte("wrapped-key"), KEKVersion: 1}); err != nil {
		b.Fatal(err)
	}
	os := db.Org(org.ID)
	proj := &core.Project{Slug: "app", Name: "App"}
	env, err := os.CreateProject(ctx, proj)
	if err != nil {
		b.Fatal(err)
	}

	// 4 ingress nodes: 1 control + 3 remote.
	ingressNodes := make([]core.Node, 4)
	for i := range 4 {
		n := core.Node{
			ID:            fmt.Sprintf("nod_ing_%d", i),
			Name:          fmt.Sprintf("ing-%d", i),
			Status:        core.NodeOnline,
			Ingress:       true,
			Worker:        true,
			EdgeProxy:     true,
			BackendIP:     fmt.Sprintf("100.64.0.%d", i+1),
			PublicIP:      fmt.Sprintf("198.51.100.%d", i+1),
			CertSerial:    fmt.Sprintf("ser_%d", i),
			LastSeen:      time.Now().UTC(),
		}
		if err := db.System().UpsertNode(ctx, &n); err != nil {
			b.Fatal(err)
		}
		ingressNodes[i] = n
	}

	// 50 services, 100 domains, 100 live instances, 20 encrypted certs.
	for s := range 50 {
		svc := &core.Service{
			ProjectID: proj.ID,
			Slug:      fmt.Sprintf("svc-%02d", s),
			Name:      fmt.Sprintf("svc-%02d", s),
			Port:      8080,
			Public:    true,
			Health:    core.HealthCheck{Path: "/healthz", TimeoutSeconds: 2},
			Source:    core.Source{Type: core.SourceImage, Image: "nginx:alpine"},
		}
		svc.Defaults()
		if err := os.CreateService(ctx, svc); err != nil {
			b.Fatal(err)
		}
		dep := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID, Trigger: "manual", Image: "nginx:alpine"}
		if err := os.CreateDeployment(ctx, dep); err != nil {
			b.Fatal(err)
		}
		for r := range 2 {
			inst := &core.Instance{
				DeploymentID:  dep.ID,
				ServiceID:     svc.ID,
				EnvironmentID: env.ID,
				NodeID:        ingressNodes[(s+r)%4].ID,
				BackendAddr:   fmt.Sprintf("100.64.0.%d:%d", ((s+r)%4)+1, 30000+s*2+r),
				State:         core.InstanceHealthy,
				Weight:        100,
			}
			if err := os.CreateInstance(ctx, inst); err != nil {
				b.Fatal(err)
			}
			if err := os.CreateDomain(ctx, &core.Domain{
				ServiceID:     svc.ID,
				EnvironmentID: env.ID,
				Hostname:      fmt.Sprintf("d%02d-%d.cert%02d.example.com", s, r, s%20),
			}); err != nil {
				b.Fatal(err)
			}
		}
	}
	now := time.Now().UTC()
	for c := range 20 {
		cid := fmt.Sprintf("crt_%02d", c)
		ct, nonce, err := box.SealCertKey(cid, []byte("-----BEGIN PRIVATE KEY-----\nBENCHKEY\n-----END PRIVATE KEY-----\n"))
		if err != nil {
			b.Fatal(err)
		}
		if err := db.System().UpsertCertificate(ctx, &core.Certificate{
			ID:        cid,
			Domains:   []string{fmt.Sprintf("*.cert%02d.example.com", c)},
			CertPEM:   []byte("-----BEGIN CERTIFICATE-----\nBENCHCERT\n-----END CERTIFICATE-----\n"),
			KeyCipher: ct,
			KeyNonce:  nonce,
			NotAfter:  now.Add(30 * 24 * time.Hour),
		}); err != nil {
			b.Fatal(err)
		}
	}

	ref := NewRefresher(db, noopSender{}, fixedIngress(ingressNodes), box, Options{
		PanelHost:       "panel.example.com",
		PanelBackend:    "http://127.0.0.1:7000",
		RemotePanelPort: 7000,
		Passthrough:     []Passthrough{{Name: "headscale", Host: "mesh.example.com", Backend: "127.0.0.1:8085"}},
	}, nil)
	ref.SetControl(func(n core.Node) bool { return n.ID == ingressNodes[0].ID })

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := ref.snapshot(ctx, ingressNodes); err != nil {
			b.Fatal(err)
		}
	}
}
