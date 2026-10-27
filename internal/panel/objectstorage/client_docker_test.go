//go:build docker

package objectstorage

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/panel/ids"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// This test starts only labeled disposable containers on random loopback ports. It exercises
// the actual pinned artifact, S3 signing, browser CORS and the VaultS3 IAM contract together.
func TestVaultS3DockerContract(t *testing.T) {
	image := os.Getenv("BERTH_TEST_S3_IMAGE")
	if image == "" {
		image = Image
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	runtime, err := docker.New(ctx, docker.Options{BackendIP: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	if err = runtime.PullImage(ctx, image, nil); err != nil {
		t.Fatal(err)
	}
	cli := runtime.Client()
	run := ids.Random(8)
	start := func() *s3Client {
		t.Helper()
		port, _ := network.PortFrom(9000, network.TCP)
		access, secret := "berth-"+ids.Random(12), ids.Random(48)
		created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: "berth-test-storage-" + run + "-" + ids.Random(4), Config: &container.Config{Image: image, ExposedPorts: network.PortSet{port: {}}, Env: []string{"VAULTS3_" + "ACCESS_KEY=" + access, "VAULTS3_" + "SECRET_KEY=" + secret, "VAULTS3_DATA_DIR=/data", "VAULTS3_METADATA_DIR=/metadata"}, Labels: map[string]string{"berth.test": "1", "berth.test.run": run}}, HostConfig: &container.HostConfig{PortBindings: network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: ""}}}}})
		must(t, err)
		t.Cleanup(func() {
			_, _ = cli.ContainerRemove(context.Background(), created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		})
		_, err = cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{})
		must(t, err)
		inspect, err := cli.ContainerInspect(ctx, created.ID, client.ContainerInspectOptions{})
		must(t, err)
		address := "127.0.0.1:" + inspect.Container.NetworkSettings.Ports[port][0].HostPort
		c, err := newS3Client(Connection{Endpoint: "http://" + address, Region: Region, AccessKey: access, SecretKey: secret, Transport: fixedTransport(address)})
		must(t, err)
		deadline := time.Now().Add(45 * time.Second)
		for c.Verify(ctx) != nil {
			if time.Now().After(deadline) {
				t.Fatal("VaultS3 did not become ready")
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(200 * time.Millisecond):
			}
		}
		return c.(*s3Client)
	}
	source, target := start(), start()
	t.Run("panel streamed request bodies and directory markers", func(t *testing.T) {
		must(t, source.CreateBucket(ctx, "panel-transfer"))
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer r.Body.Close()
			err := source.Write(r.Context(), "panel-transfer", Object{Key: r.URL.Query().Get("key"), Size: r.ContentLength, ContentType: r.Header.Get("Content-Type")}, r.Body)
			if err != nil {
				http.Error(w, "upload failed", 502)
				return
			}
			w.WriteHeader(204)
		}))
		defer server.Close()
		for _, tc := range []struct {
			key, kind string
			data      []byte
		}{
			{"folder/中文 + #?%.svg", "image/svg+xml", []byte("<svg>bytes</svg>\x00\xff")},
			{"empty/", "application/x-directory", nil},
			{"large.bin", "application/octet-stream", bytes.Repeat([]byte{0, 1, 2, 255}, (17<<20)/4)},
		} {
			req, err := http.NewRequestWithContext(ctx, "PUT", server.URL+"?key="+url.QueryEscape(tc.key), bytes.NewReader(tc.data))
			must(t, err)
			req.Header.Set("Content-Type", tc.kind)
			resp, err := http.DefaultClient.Do(req)
			must(t, err)
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 204 {
				t.Fatalf("stream upload %q: %d", tc.key, resp.StatusCode)
			}
			body, err := source.Read(ctx, "panel-transfer", tc.key)
			must(t, err)
			got, err := io.ReadAll(body)
			body.Close()
			must(t, err)
			if !bytes.Equal(got, tc.data) {
				t.Fatalf("corrupt streamed body %q", tc.key)
			}
		}
		page, err := source.List(ctx, "panel-transfer", "empty/", "", 100, false)
		must(t, err)
		if len(page.Items)+len(page.Prefixes) != 0 {
			t.Fatalf("folder lists itself: %+v", page)
		}
		page, err = source.List(ctx, "panel-transfer", "", "", 100, false)
		must(t, err)
		if len(page.Prefixes) != 2 {
			t.Fatalf("missing folders: %+v", page)
		}
		page, err = source.List(ctx, "panel-transfer", "empty/", "", 100, true)
		must(t, err)
		if len(page.Items) != 1 {
			t.Fatalf("replication lost folder marker: %+v", page)
		}
		// A body shorter than its declared size must never be acknowledged as a completed write.
		err = source.Write(ctx, "panel-transfer", Object{Key: "truncated", Size: 10}, io.LimitReader(strings.NewReader("short"), 5))
		if err == nil {
			t.Fatal("truncated body accepted")
		}
	})
	must(t, source.CreateBucket(ctx, "uploads"))
	must(t, source.CreateBucket(ctx, "other-environment"))
	must(t, target.CreateBucket(ctx, "replica"))
	settings := BucketSettings{Public: true, CORS: []CORSRule{{AllowedOrigins: []string{"https://panel.example.com"}, AllowedMethods: []string{"GET", "HEAD", "PUT", "DELETE"}, AllowedHeaders: []string{"*"}, ExposeHeaders: []string{"ETag", "x-amz-request-id"}, MaxAgeSeconds: 3600}}}
	must(t, source.Settings(ctx, "uploads", settings))
	readSettings, err := source.ReadSettings(ctx, "uploads")
	must(t, err)
	if !readSettings.Public || len(readSettings.CORS) != 1 || len(readSettings.CORS[0].ExposeHeaders) != 2 {
		t.Fatalf("settings roundtrip %+v", readSettings)
	}
	key := "folder/中文 space+%#.txt"
	signed, err := source.Presign(ctx, source.conn.Endpoint, "uploads", PresignInput{Key: key, Method: "PUT", ExpiresSeconds: 300})
	must(t, err)
	req, err := http.NewRequestWithContext(ctx, "PUT", signed, strings.NewReader("hello storage"))
	must(t, err)
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Origin", "https://panel.example.com")
	resp, err := source.http.Do(req)
	must(t, err)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Access-Control-Allow-Origin") != "https://panel.example.com" {
		t.Fatalf("browser PUT status=%d CORS=%q", resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
	}
	get, err := source.Presign(ctx, source.conn.Endpoint, "uploads", PresignInput{Key: key, Method: "GET", ExpiresSeconds: 300})
	must(t, err)
	req, err = http.NewRequestWithContext(ctx, "GET", get, nil)
	must(t, err)
	resp, err = source.http.Do(req)
	must(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello storage" {
		t.Fatalf("signed GET: %d", resp.StatusCode)
	}
	anonymousURL, err := url.Parse(get)
	must(t, err)
	anonymousURL.RawQuery = ""
	req, err = http.NewRequestWithContext(ctx, "GET", anonymousURL.String(), nil)
	must(t, err)
	resp, err = source.http.Do(req)
	must(t, err)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("public GET returned %d", resp.StatusCode)
	}
	settings.Public = false
	must(t, source.Settings(ctx, "uploads", settings))
	req, err = http.NewRequestWithContext(ctx, "GET", anonymousURL.String(), nil)
	must(t, err)
	resp, err = source.http.Do(req)
	must(t, err)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("private anonymous GET returned %d", resp.StatusCode)
	}
	appKey, err := source.Grant(ctx, "bound-app", "bound-app-policy", "uploads", "write")
	must(t, err)
	app, err := newS3Client(Connection{Endpoint: source.conn.Endpoint, Region: Region, AccessKey: appKey.AccessKey, SecretKey: appKey.SecretKey, Transport: source.conn.Transport})
	must(t, err)
	must(t, app.Write(ctx, "uploads", Object{Key: "metadata.txt", Size: 4, ContentType: "text/plain", CacheControl: "public, max-age=60", Metadata: map[string]string{"owner": "berth"}}, strings.NewReader("data")))
	if _, err = app.List(ctx, "other-environment", "", "", 1, true); err == nil {
		t.Fatal("app escaped its bucket")
	}
	if err = app.(*s3Client).s3.SetBucketPolicy(ctx, "uploads", `{"Version":"2012-10-17","Statement":[]}`); err == nil {
		t.Fatal("app could change bucket policy")
	}
	readKey, err := source.Grant(ctx, "read-app", "read-app-policy", "uploads", "read")
	must(t, err)
	reader, err := newS3Client(Connection{Endpoint: source.conn.Endpoint, Region: Region, AccessKey: readKey.AccessKey, SecretKey: readKey.SecretKey, Transport: source.conn.Transport})
	must(t, err)
	if err = reader.Write(ctx, "uploads", Object{Key: "denied", Size: 1}, strings.NewReader("x")); err == nil {
		t.Fatal("read-only key wrote data")
	}
	must(t, source.Revoke(ctx, "read-app", "read-app-policy", readKey.AccessKey))
	if _, err = reader.Stat(ctx, "uploads", key); err == nil {
		t.Fatal("revoked key remained usable")
	}
	if script := os.Getenv("BERTH_TEST_AWS_SDK_SCRIPT"); script != "" {
		cmd := exec.CommandContext(ctx, "node", script)
		cmd.Env = append(os.Environ(), "BERTH_SMOKE_ENDPOINT="+source.conn.Endpoint, "BERTH_SMOKE_ACCESS_KEY="+appKey.AccessKey, "BERTH_SMOKE_SECRET_KEY="+appKey.SecretKey)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("AWS SDK contract failed: %v: %s", err, output)
		}
		t.Log(strings.TrimSpace(string(output)))
	}
	m := &Manager{}
	objects, _, err := m.copyObjects(ctx, source, target, "uploads", "replica", "")
	must(t, err)
	if objects != 2 {
		t.Fatalf("copied %d objects", objects)
	}
	o, err := target.Stat(ctx, "replica", "metadata.txt")
	must(t, err)
	if o.Metadata["owner"] != "berth" || o.CacheControl != "public, max-age=60" {
		t.Fatalf("metadata not preserved %+v", o)
	}
	objects, _, err = m.copyObjects(ctx, source, target, "uploads", "replica", "")
	must(t, err)
	if objects != 0 {
		t.Fatalf("copied %d unchanged objects", objects)
	}
	must(t, source.Write(ctx, "uploads", Object{Key: "metadata.txt", Size: 4, ContentType: "text/plain", Metadata: map[string]string{"owner": "updated"}}, strings.NewReader("next")))
	objects, _, err = m.copyObjects(ctx, source, target, "uploads", "replica", "")
	must(t, err)
	if objects != 1 {
		t.Fatalf("changed object copy count %d", objects)
	}
	updated, err := target.Read(ctx, "replica", "metadata.txt")
	must(t, err)
	newContent, err := io.ReadAll(updated)
	updated.Close()
	must(t, err)
	if string(newContent) != "next" {
		t.Fatal("replica did not overwrite changed object")
	}
	must(t, source.Delete(ctx, "uploads", key))
	_, _, err = m.copyObjects(ctx, source, target, "uploads", "replica", "")
	must(t, err)
	if _, err = target.Stat(ctx, "replica", key); err != nil {
		t.Fatal("replica deleted source-deleted object")
	}
	settings.Public = false
	must(t, source.Settings(ctx, "uploads", settings))
	readSettings, err = source.ReadSettings(ctx, "uploads")
	must(t, err)
	if readSettings.Public {
		t.Fatal("private bucket remained public")
	}
}
