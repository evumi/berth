package routing

import (
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"gopkg.in/yaml.v3"
)

func TestCustomStorageEndpointUsesProjectTLSAndDirectS3Route(t *testing.T) {
	for _, custom := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "custom"}[custom], func(t *testing.T) {
			in := Input{Now: now,
				Services:  map[string]core.Service{"storage": {ID: "storage", OrgID: "org", ProjectID: "project", Public: false, Port: 9000}},
				Instances: []core.Instance{inst("i", "storage", "env", "dep", "127.0.0.1:32000", 100)},
				Domains: []core.Domain{
					{ID: "s3", OrgID: "org", ServiceID: "storage", EnvironmentID: "env", Hostname: "s3.example.com", StorageEndpoint: true, StorageCustom: custom},
					{ID: "app", OrgID: "org", ServiceID: "storage", EnvironmentID: "env", Hostname: "private.example.com"},
				},
				Certs: []core.Certificate{
					{ID: "platform", Domains: []string{"s3.example.com"}, CertPEM: []byte("platform"), NotAfter: now.Add(time.Hour)},
					{ID: "project", OrgID: "org", ProjectID: "project", Domains: []string{"s3.example.com"}, CertPEM: []byte("project"), NotAfter: now.Add(time.Hour), DNSManaged: true},
					{ID: "other", OrgID: "other", ProjectID: "other", Domains: []string{"s3.example.com"}, CertPEM: []byte("other"), NotAfter: now.Add(2 * time.Hour), DNSManaged: true},
				},
			}
			out, err := Render(in, Options{})
			if err != nil {
				t.Fatal(err)
			}
			var parsed doc
			if err = yaml.Unmarshal(out.YAML, &parsed); err != nil {
				t.Fatal(err)
			}
			if got := parsed.HTTP.Routers[DomainRouterPrefix+"s3"].Service; got != ServiceName("storage", "env") {
				t.Fatalf("S3 endpoint does not reach its direct backend: %q", got)
			}
			if _, ok := parsed.HTTP.Routers[DomainRouterPrefix+"app"]; ok {
				t.Fatal("S3 endpoint exposed the private application's hostname")
			}
			want := "platform"
			if custom {
				want = "project"
			}
			if len(out.Certs) != 1 || out.Certs[0].ID != want {
				t.Fatalf("wrong TLS scope: %+v", out.Certs)
			}
		})
	}
}
