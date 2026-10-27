//go:build docker

package disaster

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// No images are pulled: use an already cached MinIO (preferred) or VaultS3 image.
// BERTH_TEST_DR_S3_IMAGE can select an explicit cached image; an unrecognizable
// image name additionally needs BERTH_TEST_DR_S3_KIND=minio or vaults3.
func cachedRecoveryS3(t *testing.T, cli *client.Client) (string, string) {
	t.Helper()
	kind := func(ref string) string {
		if strings.Contains(strings.ToLower(ref), "minio") {
			return "minio"
		}
		if strings.Contains(strings.ToLower(ref), "vaults3") {
			return "vaults3"
		}
		return ""
	}
	if ref := os.Getenv("BERTH_TEST_DR_S3_IMAGE"); ref != "" {
		_, err := cli.ImageInspect(t.Context(), ref)
		must(t, err)
		k := os.Getenv("BERTH_TEST_DR_S3_KIND")
		if k == "" {
			k = kind(ref)
		}
		if k != "minio" && k != "vaults3" {
			t.Fatal("BERTH_TEST_DR_S3_KIND must be minio or vaults3")
		}
		return ref, k
	}
	images, err := cli.ImageList(t.Context(), client.ImageListOptions{})
	must(t, err)
	var fallback string
	for _, image := range images.Items {
		for _, ref := range append(image.RepoTags, image.RepoDigests...) {
			switch kind(ref) {
			case "minio":
				return image.ID, "minio"
			case "vaults3":
				fallback = image.ID
			}
		}
	}
	if fallback != "" {
		return fallback, "vaults3"
	}
	t.Skip("no cached MinIO or VaultS3 image; set BERTH_TEST_DR_S3_IMAGE to a cached image")
	return "", ""
}

func recoveryS3Server(t *testing.T) (*minio.Client, Target) {
	t.Helper()
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	must(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	image, kind := cachedRecoveryS3(t, cli)
	t.Logf("S3 backend: %s (%s)", kind, image)
	var random [16]byte
	_, err = rand.Read(random[:])
	must(t, err)
	user, secret := "berth-dr-test", hex.EncodeToString(random[:])
	port, _ := network.PortFrom(9000, network.TCP)
	config := &container.Config{Image: image, Labels: map[string]string{"berth.test": "control-plane-s3"}, ExposedPorts: network.PortSet{port: {}}}
	if kind == "minio" {
		config.Entrypoint = []string{"minio"}
		config.Cmd = []string{"server", "/data"}
		config.Env = []string{"MINIO_ROOT_USER=" + user, "MINIO_ROOT_PASSWORD=" + secret}
	} else {
		config.Cmd = []string{"-config", "/tmp/berth-dr-test.yaml"}
	}
	created, err := cli.ContainerCreate(t.Context(), client.ContainerCreateOptions{
		Config:     config,
		HostConfig: &container.HostConfig{PortBindings: network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1")}}}},
	})
	must(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, err := cli.ContainerRemove(ctx, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		if err != nil {
			t.Errorf("remove isolated S3 test container: %v", err)
		}
	})
	if kind == "vaults3" {
		// The file contains only fresh test credentials, and is copied into this
		// disposable container. No host directories or existing volumes are mounted.
		payload := []byte(fmt.Sprintf("server:\n  address: 0.0.0.0\n  port: 9000\nstorage:\n  data_dir: /data\n  metadata_dir: /metadata\nauth:\n  admin_access_key: %s\n  admin_secret_key: %s\n", user, secret))
		var archive bytes.Buffer
		tw := tar.NewWriter(&archive)
		must(t, tw.WriteHeader(&tar.Header{Name: "berth-dr-test.yaml", Mode: 0644, Size: int64(len(payload))}))
		_, err = tw.Write(payload)
		must(t, err)
		must(t, tw.Close())
		_, err = cli.CopyToContainer(t.Context(), created.ID, client.CopyToContainerOptions{DestinationPath: "/tmp", Content: &archive})
		must(t, err)
	}
	_, err = cli.ContainerStart(t.Context(), created.ID, client.ContainerStartOptions{})
	must(t, err)
	ins, err := cli.ContainerInspect(t.Context(), created.ID, client.ContainerInspectOptions{})
	must(t, err)
	bindings := ins.Container.NetworkSettings.Ports[port]
	if len(bindings) != 1 {
		t.Fatal("missing isolated S3 published port")
	}
	addr := "127.0.0.1:" + bindings[0].HostPort
	s3, err := minio.New(addr, &minio.Options{Creds: credentials.NewStaticV4(user, secret, ""), Region: "us-east-1"})
	must(t, err)
	target := Target{Endpoint: "http://" + addr, Bucket: "berth-recovery-test", Region: "us-east-1", AccessKey: user, SecretKey: secret, AllowHTTP: true}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	for {
		err = s3.MakeBucket(ctx, target.Bucket, minio.MakeBucketOptions{Region: target.Region})
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("S3 test service did not become ready: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return s3, target
}

// S3 does not expose an API to backdate LastModified. Only the timestamps of
// seeded objects are advanced here; listing, uploads, verification and removals
// still use the real server. This exercises retention without waiting a day.
type agedRecoveryObjects struct {
	Remote
	keys map[string]bool
}

func (r agedRecoveryObjects) List(ctx context.Context, prefix string) ([]Object, error) {
	objects, err := r.Remote.List(ctx, prefix)
	for i := range objects {
		if r.keys[objects[i].Key] {
			objects[i].Modified = time.Now().Add(-48 * time.Hour)
		}
	}
	return objects, err
}

func TestControlPlaneS3BackupRestoreAndRetention(t *testing.T) {
	s3, target := recoveryS3Server(t)
	f := fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	keyFile := filepath.Join(t.TempDir(), "recovery.key")
	must(t, os.WriteFile(keyFile, f.key, 0600))
	remote, err := NewS3(target)
	must(t, err)
	c := Config{DataDir: f.dir, KeyFile: keyFile, Version: "s3-integration", Prefix: "recovery", Interval: time.Hour, Retention: 24 * time.Hour, Remote: remote}
	first, err := c.BackupOnce(ctx)
	must(t, err)
	obj, err := s3.GetObject(ctx, target.Bucket, first, minio.GetObjectOptions{})
	must(t, err)
	payload, err := io.ReadAll(obj)
	must(t, err)
	must(t, obj.Close())
	if !bytes.HasPrefix(payload, archiveMagic) || bytes.Contains(payload, []byte("private-restored-value")) {
		t.Fatal("uploaded object is not an encrypted recovery archive")
	}
	archive := filepath.Join(t.TempDir(), "downloaded.bdr")
	must(t, os.WriteFile(archive, payload, 0600))
	dest := filepath.Join(t.TempDir(), "restored")
	manifest, err := Restore(ctx, archive, dest, f.key)
	must(t, err)
	if manifest.Version != c.Version {
		t.Fatalf("restored version: %q", manifest.Version)
	}
	db, err := sqlite.Open(filepath.Join(dest, "berth.db"))
	must(t, err)
	defer db.Close()
	box, err := secrets.Open(filepath.Join(dest, "master.key"), db.System())
	must(t, err)
	values, _, err := box.Resolve(ctx, db.Org(f.org), f.env, "")
	must(t, err)
	if values["API_TOKEN"] != "private-restored-value" {
		t.Fatal("downloaded archive did not restore a decryptable organization secret")
	}

	// Back up a second real control plane into the same bucket and root prefix.
	// Its CA identity must keep its archive outside the first panel's retention.
	other := fixture(t)
	otherKeyFile := filepath.Join(t.TempDir(), "other-recovery.key")
	must(t, os.WriteFile(otherKeyFile, other.key, 0600))
	otherConfig := c
	otherConfig.DataDir, otherConfig.KeyFile = other.dir, otherKeyFile
	foreign, err := otherConfig.BackupOnce(ctx)
	must(t, err)
	if path.Dir(foreign) == path.Dir(first) {
		t.Fatal("independent control planes used the same CA namespace")
	}
	// Nested archives and non-archive files are also outside this retention set.
	prefix := path.Dir(first) + "/"
	preserved := []string{foreign, prefix + "nested/old.bdr", prefix + "keep.txt"}
	aged := map[string]bool{first: true, foreign: true}
	for _, key := range preserved[1:] {
		_, err = s3.PutObject(ctx, target.Bucket, key, bytes.NewReader(payload), int64(len(payload)), minio.PutObjectOptions{})
		must(t, err)
		aged[key] = true
	}
	c.Remote = agedRecoveryObjects{Remote: remote, keys: aged}
	second, err := c.BackupOnce(ctx)
	must(t, err)
	if second == first || !strings.HasPrefix(second, prefix) {
		t.Fatal("backup did not preserve CA scope with a fresh object identity")
	}
	if _, err = s3.StatObject(ctx, target.Bucket, first, minio.StatObjectOptions{}); err == nil {
		t.Fatal("expired archive was not removed")
	} else if code := minio.ToErrorResponse(err).Code; code != "NoSuchKey" && code != "NotFound" {
		t.Fatalf("cannot confirm expired object deletion: %v", err)
	}
	for _, key := range append(preserved, second) {
		st, err := s3.StatObject(ctx, target.Bucket, key, minio.StatObjectOptions{})
		must(t, err)
		if st.Size <= 0 {
			t.Fatalf("missing preserved object %s", key)
		}
	}
}
