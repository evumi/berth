package objectstorage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestEndpointMigrationWaitsForDeployedCertificate(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	v := f.live(t)
	os := f.st.Org("org1")
	old := v.DefaultDomain
	short := "s3.acme.example.com"
	domain := &core.Domain{ID: "short", ServiceID: v.ServiceID, EnvironmentID: f.prod.ID, Hostname: short, StorageEndpoint: true, CertStatus: "pending"}
	must(t, os.CreateDomain(ctx, domain))
	f.m.EnsureDomain = func(context.Context, string, *core.Service, *core.Environment) (string, error) { return short, nil }
	f.m.reconcileProject(ctx, "org1", "project")
	v, err := f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if v.DefaultDomain != short || v.PrimaryDomain != old || v.Endpoint != "https://"+old {
		t.Fatalf("pending endpoint interrupted clients: %+v", v)
	}
	must(t, f.st.System().UpsertCertificate(ctx, &core.Certificate{ID: "cert", Domains: []string{short}, CertPEM: []byte("certificate"), NotAfter: time.Now().Add(time.Hour)}))
	domain.CertStatus = "deploying"
	must(t, os.UpdateDomain(ctx, domain))
	v, err = f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if v.PrimaryDomain != old {
		t.Fatal("switched before ingress acknowledgement")
	}
	domain.CertStatus = "issued"
	must(t, os.UpdateDomain(ctx, domain))
	v, err = f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if v.PrimaryDomain != short || v.Endpoint != "https://"+short {
		t.Fatalf("ready endpoint not selected: %+v", v)
	}
}

func TestCustomEndpointSelectionScopeAndRuntime(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	v := f.live(t)
	os := f.st.Org("org1")
	bucket, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "assets"}, "user")
	must(t, err)
	svc := &core.Service{ID: "app", ProjectID: "project", Slug: "app"}
	must(t, os.CreateService(ctx, svc))
	_, err = f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: svc.ID, Bucket: bucket.ID, Permission: "read"}, "user")
	must(t, err)
	domain, err := f.m.AddEndpoint(ctx, "org1", "project", "", "files.example.org")
	must(t, err)
	if !domain.StorageEndpoint || !domain.StorageCustom || domain.EnvironmentID != f.prod.ID {
		t.Fatalf("incorrect endpoint: %+v", domain)
	}
	_, err = f.m.SetPrimaryEndpoint(ctx, "org1", "project", "", domain.ID)
	var input *Error
	if !errors.As(err, &input) || input.Status != 409 {
		t.Fatalf("unissued certificate selected: %v", err)
	}
	domain.CertStatus = "issued"
	must(t, os.UpdateDomain(ctx, domain))
	_, err = f.m.SetPrimaryEndpoint(ctx, "org1", "project", "", domain.ID)
	if !errors.As(err, &input) || input.Status != 409 {
		t.Fatalf("missing certificate selected: %v", err)
	}
	must(t, f.st.System().UpsertCertificate(ctx, &core.Certificate{ID: "custom", OrgID: "org1", ProjectID: "project", Domains: []string{domain.Hostname}, CertPEM: []byte("certificate"), NotAfter: time.Now().Add(time.Hour), DNSManaged: true}))
	v, err = f.m.SetPrimaryEndpoint(ctx, "org1", "project", "", domain.ID)
	must(t, err)
	if v.PrimaryDomain != domain.Hostname || v.DefaultDomain == domain.Hostname {
		t.Fatalf("default and custom endpoint conflated: %+v", v)
	}
	_, err = f.m.Enable(ctx, "org1", "project", "", EnableInput{}, "user")
	must(t, err)
	run, err := f.m.PrepareRun(ctx, &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.service": svc.ID, "berth.env": f.prod.ID}})
	must(t, err)
	if run.Env["BERTH_S3_ENDPOINT"] != "https://"+domain.Hostname {
		t.Fatal("runtime binding ignored selected endpoint")
	}
	signed, err := f.m.Presign(ctx, "org1", "project", "", bucket.ID, PresignInput{Key: "object", Method: "GET", ExpiresSeconds: 60})
	must(t, err)
	if !strings.HasPrefix(signed.URL, "https://"+domain.Hostname+"/") {
		t.Fatal("signed URL ignored selected endpoint")
	}
	if err := f.m.DeleteEndpoint(ctx, "org1", "project", "", domain.ID); err == nil {
		t.Fatal("active endpoint deleted")
	}
	alias, err := f.m.AddEndpoint(ctx, "org1", "project", "", "alias.example.org")
	must(t, err)
	otherEnv, err := os.CreateProject(ctx, &core.Project{ID: "other", Slug: "other"})
	must(t, err)
	if err := f.m.DeleteEndpoint(ctx, "org1", "other", "", alias.ID); err == nil {
		t.Fatal("disabled project deleted another project's custom storage endpoint")
	}
	must(t, f.m.DeleteEndpoint(ctx, "org1", "project", "", alias.ID))
	_, err = f.m.SetPrimaryEndpoint(ctx, "org1", "project", otherEnv.ID, domain.ID)
	if !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-project environment selected: %v", err)
	}
	_, err = f.m.SetPrimaryEndpoint(ctx, "org1", "other", "", domain.ID)
	if err == nil {
		t.Fatal("cross-project endpoint selected")
	}
	_, err = f.m.SetPrimaryEndpoint(ctx, "other-org", "project", "", domain.ID)
	if !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org endpoint selected: %v", err)
	}
	_, err = f.m.AddReplica(ctx, "org1", "project", "", ReplicaInput{Mode: "s3", SourceBucket: bucket.ID, Bucket: bucket.Name, Endpoint: "https://" + domain.Hostname, AccessKey: "replica-access", SecretKey: "replica-secret"}, "user")
	if !errors.As(err, &input) || input.Field != "endpoint" {
		t.Fatalf("custom endpoint accepted as its own replica: %v", err)
	}
}
