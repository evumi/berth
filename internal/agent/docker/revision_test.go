package docker

import (
	"io"
	"net/http"
	"strings"
	"testing"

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
