package docker

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/client"
)

func TestVerifyImageRevision(t *testing.T) {
	const revision = "0123456789012345678901234567890123456789"
	pinned := "ghcr.io/example/app@sha256:" + strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, image, expected, body, wantError string
		status                                 int
		wantInspect                            bool
	}{
		{name: "matching", image: pinned, expected: revision, body: `{"Config":{"Labels":{"org.opencontainers.image.revision":"` + revision + `"}}}`, wantInspect: true},
		{name: "mismatch", image: pinned, expected: revision, body: `{"Config":{"Labels":{"org.opencontainers.image.revision":"other-secret-value"}}}`, wantError: "does not match", wantInspect: true},
		{name: "no labels", image: pinned, expected: revision, body: `{"Config":{}}`, wantError: "label is missing", wantInspect: true},
		{name: "no config", image: pinned, expected: revision, body: `{}`, wantError: "label is missing", wantInspect: true},
		{name: "empty label", image: pinned, expected: revision, body: `{"Config":{"Labels":{"org.opencontainers.image.revision":""}}}`, wantError: "label is missing", wantInspect: true},
		{name: "not found", image: pinned, expected: revision, status: 404, body: `{"message":"not found"}`, wantError: "pulled image not found", wantInspect: true},
		{name: "inspect failed", image: pinned, expected: revision, status: 500, body: `{"message":"unavailable"}`, wantError: "inspect image", wantInspect: true},
		{name: "tag rejected", image: "ghcr.io/example/app:latest", expected: revision, wantError: "digest-pinned"},
		{name: "id rejected", image: "sha256:" + strings.Repeat("a", 64), expected: revision, wantError: "image ids"},
		{name: "empty expected", image: pinned, wantError: "revision is required"},
		{name: "prefix rejected", image: pinned, expected: revision[:7], body: `{"Config":{"Labels":{"org.opencontainers.image.revision":"` + revision + `"}}}`, wantError: "does not match", wantInspect: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inspected := false
			cli, err := client.New(client.WithHost("http://docker.invalid"), client.WithAPIVersion("1.52"),
				client.WithHTTPClient(&http.Client{Transport: jobRoundTrip(func(req *http.Request) (*http.Response, error) {
					// Only Docker metadata inspection is permitted; no container execution or filesystem reads.
					if req.Method != http.MethodGet || !strings.Contains(req.URL.Path, "/images/"+tt.image+"/json") {
						t.Fatalf("unexpected Docker request: %s %s", req.Method, req.URL.Path)
					}
					inspected = true
					status := tt.status
					if status == 0 {
						status = http.StatusOK
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
				})}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cli.Close() })
			r := &Runtime{cli: cli}
			err = r.VerifyImageRevision(t.Context(), tt.image, tt.expected)
			if tt.wantError == "" && err != nil || tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("error=%v want %q", err, tt.wantError)
			}
			if err != nil && strings.Contains(err.Error(), "other-secret-value") {
				t.Fatal("untrusted label leaked")
			}
			if inspected != tt.wantInspect {
				t.Fatalf("inspected=%v want %v", inspected, tt.wantInspect)
			}
		})
	}
}

func TestVerifyImageWriter(t *testing.T) {
	const image = "berth/svc:dep1"
	for _, tt := range []struct {
		name, writer, body, wantError string
		status                        int
	}{
		{name: "declared", writer: "lease-v1", body: `{"Config":{"Labels":{"dev.berth.duckdb.writer":"handoff-v1, lease-v1"}}}`},
		{name: "other protocol", writer: "lease-v1", body: `{"Config":{"Labels":{"dev.berth.duckdb.writer":"handoff-v1"}}}`, wantError: "does not declare"},
		{name: "no label", writer: "handoff-v1", body: `{"Config":{"Labels":{"other":"secret-label-value"}}}`, wantError: "does not declare"},
		{name: "no config", writer: "handoff-v1", body: `{}`, wantError: "does not declare"},
		{name: "not found", writer: "handoff-v1", status: 404, body: `{"message":"not found"}`, wantError: "not found"},
		{name: "empty writer", wantError: "required"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cli, err := client.New(client.WithHost("http://docker.invalid"), client.WithAPIVersion("1.52"),
				client.WithHTTPClient(&http.Client{Transport: jobRoundTrip(func(req *http.Request) (*http.Response, error) {
					if req.Method != http.MethodGet || !strings.Contains(req.URL.Path, "/images/"+image+"/json") {
						t.Fatalf("unexpected Docker request: %s %s", req.Method, req.URL.Path)
					}
					status := tt.status
					if status == 0 {
						status = http.StatusOK
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
				})}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cli.Close() })
			err = (&Runtime{cli: cli}).VerifyImageWriter(t.Context(), image, tt.writer)
			if tt.wantError == "" && err != nil || tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("error=%v want %q", err, tt.wantError)
			}
			if err != nil && strings.Contains(err.Error(), "secret-label-value") {
				t.Fatal("image metadata leaked")
			}
		})
	}
}

func TestListsWriter(t *testing.T) {
	for _, tt := range []struct {
		label, writer string
		want          bool
	}{
		{"handoff-v1", "handoff-v1", true},
		{"handoff-v1,lease-v1", "lease-v1", true},
		{" lease-v1 ", "lease-v1", true},
		{"lease-v1x", "lease-v1", false},
		{"", "lease-v1", false},
		{"handoff-v1", "", false},
	} {
		if got := ListsWriter(tt.label, tt.writer); got != tt.want {
			t.Errorf("ListsWriter(%q, %q) = %v", tt.label, tt.writer, got)
		}
	}
}

// createInstance checks the writer label of the image it creates from, under the image lock, so a
// tag moved since VerifyImageWriter never starts as a writer.
func TestCreateInstanceRequiredWriter(t *testing.T) {
	const image = "berth/svc:dep1"
	for _, tt := range []struct {
		name, label, writer string
		wantCreate          bool
	}{
		{name: "declared", label: "handoff-v1", writer: "handoff-v1", wantCreate: true},
		{name: "moved tag", label: "", writer: "handoff-v1"},
		{name: "no writer required", label: "", wantCreate: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			created := false
			cli, err := client.New(client.WithHost("http://docker.invalid"), client.WithAPIVersion("1.52"),
				client.WithHTTPClient(&http.Client{Transport: jobRoundTrip(func(req *http.Request) (*http.Response, error) {
					json := func(body string) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
					}
					switch {
					case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/images/"+image+"/json"):
						return json(`{"Id":"sha256:abc","Config":{"Labels":{"berth.org":"org_a","dev.berth.duckdb.writer":"` + tt.label + `"}}}`)
					case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/containers/create"):
						created = true
						return json(`{"Id":"c1"}`)
					}
					t.Fatalf("unexpected Docker request: %s %s", req.Method, req.URL.Path)
					return nil, nil
				})}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cli.Close() })
			r := &Runtime{cli: cli, pulls: NewPullLedger("", nil)}
			req := &agentpb.RunContainer{InstanceId: "ins_1", Name: "berth-svc-ins_1", Image: image, RequiredWriter: tt.writer,
				Labels: map[string]string{LabelOrg: "org_a"}}
			_, _, err = r.createInstance(t.Context(), req, "", nil, nil)
			if created != tt.wantCreate || (err == nil) != tt.wantCreate {
				t.Fatalf("created=%v err=%v", created, err)
			}
		})
	}
}
