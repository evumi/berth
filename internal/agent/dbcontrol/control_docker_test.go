//go:build docker

package dbcontrol

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// fakeRedactor records AddRedact calls instead of touching a real *docker.Runtime.
type fakeRedactor struct {
	instance string
	values   []string
}

func (f *fakeRedactor) AddRedact(instanceID string, values []string) {
	f.instance = instanceID
	f.values = append(f.values, values...)
}

// Requires an explicitly supplied, already-cached image with a shell and "sleep" (any small
// image works; the test never runs the image's own entrypoint). Never pulls or reuses
// application containers/data.
func TestDockerExternalTLSRotateAndConfig(t *testing.T) {
	image := os.Getenv("BERTH_TEST_ALPINE_IMAGE")
	if image == "" {
		t.Skip("set BERTH_TEST_ALPINE_IMAGE to an already-cached small image with /bin/sleep")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	res, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: &container.Config{
		Image: image, Entrypoint: []string{"sleep"}, Cmd: []string{"300"},
		Labels: map[string]string{"berth.org": "test-org", "berth.service": "test-service", "berth.env": "test-env", "berth.instance": "test-instance"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		if _, e := cli.ContainerRemove(cleanup, res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); e != nil {
			t.Error(e)
		}
	}()
	if _, err = cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}

	red := &fakeRedactor{}
	r := &Runner{Docker: cli, Redact: red}
	q := &agentpb.DatabaseControl{
		ContainerId: res.ID, InstanceId: "test-instance", OrgId: "test-org", ServiceId: "test-service", EnvironmentId: "test-env",
		Kind: "redis", Op: "external_tls_rotate",
	}
	certPEM := "-----BEGIN CERTIFICATE-----\nZmFrZS1jZXJ0\n-----END CERTIFICATE-----\n"
	keyPEM := "-----BEGIN PRIVATE KEY-----\nZmFrZS1rZXk=\n-----END PRIVATE KEY-----\n"
	files := []*agentpb.ContainerFile{{Path: docker.FilesDir + "/server.pem", Content: []byte(certPEM + keyPEM), Mode: 0o600}}
	payload, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}
	q.Position = string(payload)

	res2, err := r.Control(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	wantFingerprint := sha256Hex(leadingCertPEM([]byte(certPEM + keyPEM)))
	if res2.GetPosition() != wantFingerprint || !res2.GetReady() {
		t.Fatalf("rotate result = %+v, want fingerprint %s", res2, wantFingerprint)
	}
	if red.instance != "test-instance" || len(red.values) != 1 || red.values[0] != certPEM+keyPEM {
		t.Fatalf("redaction not extended: %+v", red)
	}

	// external_tls_rotate replaced this container's process (USR2's default action without a
	// handler terminates it); start a fresh one to read the file back for external_tls_config.
	res3, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: &container.Config{
		Image: image, Entrypoint: []string{"sleep"}, Cmd: []string{"300"},
		Labels: map[string]string{"berth.org": "test-org", "berth.service": "test-service", "berth.env": "test-env", "berth.instance": "test-instance"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		if _, e := cli.ContainerRemove(cleanup, res3.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); e != nil {
			t.Error(e)
		}
	}()
	if _, err = cli.ContainerStart(ctx, res3.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	tarball, err := docker.FilesArchive(files)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.CopyToContainer(ctx, res3.ID, client.CopyToContainerOptions{DestinationPath: "/", Content: tarball, CopyUIDGID: true}); err != nil {
		t.Fatal(err)
	}
	cfgRes, err := r.Control(ctx, &agentpb.DatabaseControl{
		ContainerId: res3.ID, InstanceId: "test-instance", OrgId: "test-org", ServiceId: "test-service", EnvironmentId: "test-env",
		Kind: "redis", Op: "external_tls_config",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfgRes.GetPosition() != wantFingerprint {
		t.Fatalf("external_tls_config fingerprint = %s, want %s", cfgRes.GetPosition(), wantFingerprint)
	}

	// Without the file (old container, env fallback), the fingerprint falls back to the env
	// value the proxy was started with.
	res4, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: &container.Config{
		Image: image, Entrypoint: []string{"sleep"}, Cmd: []string{"300"},
		Env:    []string{"BERTH_EXTERNAL_TLS_FINGERPRINT=legacy-env-fingerprint"},
		Labels: map[string]string{"berth.org": "test-org", "berth.service": "test-service", "berth.env": "test-env", "berth.instance": "test-instance"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		if _, e := cli.ContainerRemove(cleanup, res4.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); e != nil {
			t.Error(e)
		}
	}()
	if _, err = cli.ContainerStart(ctx, res4.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	cfgRes2, err := r.Control(ctx, &agentpb.DatabaseControl{
		ContainerId: res4.ID, InstanceId: "test-instance", OrgId: "test-org", ServiceId: "test-service", EnvironmentId: "test-env",
		Kind: "redis", Op: "external_tls_config",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfgRes2.GetPosition() != "legacy-env-fingerprint" {
		t.Fatalf("fallback fingerprint = %s, want the env value", cfgRes2.GetPosition())
	}
}

// probe_user against a real Redis (BERTH_TEST_REDIS_IMAGE, e.g. an already-cached redis:7):
// the probe user may AUTH with the derived password and run ROLE, and nothing else.
func TestDockerRedisProbeUser(t *testing.T) {
	image := os.Getenv("BERTH_TEST_REDIS_IMAGE")
	if image == "" {
		t.Skip("set BERTH_TEST_REDIS_IMAGE to an already-cached redis image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	const pw = "admin-pw-for-test"
	res, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: &container.Config{
		Image: image, Cmd: []string{"redis-server", "--requirepass", pw},
		Env:    []string{"REDIS_PASSWORD=" + pw},
		Labels: map[string]string{"berth.test": "1", "berth.org": "test-org", "berth.service": "test-service", "berth.env": "test-env", "berth.instance": "test-instance"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		if _, e := cli.ContainerRemove(cleanup, res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); e != nil {
			t.Error(e)
		}
	}()
	if _, err = cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Docker: cli}
	q := &agentpb.DatabaseControl{ContainerId: res.ID, InstanceId: "test-instance", OrgId: "test-org", ServiceId: "test-service", EnvironmentId: "test-env",
		Kind: "redis", Op: "probe_user"}
	for i := 0; ; i++ {
		_, err = r.Control(ctx, q)
		if err == nil {
			break
		}
		if i > 50 {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if _, err := r.Control(ctx, q); err != nil { // idempotent
		t.Fatal(err)
	}
	probe := func(args ...string) string {
		out, err := r.exec(ctx, res.ID, step{argv: append([]string{"redis-cli", "--no-auth-warning", "--user", core.RedisProbeUser}, args...),
			env: []string{"REDISCLI_AUTH=" + core.RedisProbePassword(pw)}, timeout: 5 * time.Second})
		if err != nil {
			return "exec error: " + err.Error()
		}
		return strings.TrimSpace(string(out))
	}
	if got := probe("ROLE"); !strings.HasPrefix(got, "master") {
		t.Fatalf("ROLE as the probe user: %q", got)
	}
	if got := probe("GET", "k"); !strings.Contains(got, "NOPERM") {
		t.Fatalf("GET as the probe user: %q", got)
	}
}
