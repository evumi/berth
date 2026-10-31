//go:build docker

package volcopy

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/client"
)

// TestVolumeDockerRoundtrip uses no executable image and starts no containers. It proves
// Docker's created-container volume mounts and archive ownership behavior, including data/.
func TestVolumeDockerRoundtrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if _, err := cli.Ping(ctx, client.PingOptions{}); err != nil {
		t.Fatalf("Docker is required for this tagged test: %v", err)
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(nonce[:])
	source := "berth-org_" + suffix + "-svc_source-env_test-data"
	target := "berth-org_" + suffix + "-svc_target-env_test-data"
	r := &Runner{Docker: cli}
	image, err := r.image(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: source, Driver: "local"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, name := range []string{source, target} {
			_, _ = cli.VolumeRemove(context.Background(), name, client.VolumeRemoveOptions{})
		}
	})
	helper, err := r.helper(ctx, source, image, "seed", false)
	if err != nil {
		t.Fatal(err)
	}
	seed := tarData(t, ".", []byte("owned by uid 999\n"))
	_, copyErr := cli.CopyToContainer(ctx, helper, client.CopyToContainerOptions{DestinationPath: "/data", Content: bytes.NewReader(seed), CopyUIDGID: true})
	removeErr := r.removeHelper(helper)
	if copyErr != nil || removeErr != nil {
		t.Fatalf("seed: %v %v", copyErr, removeErr)
	}
	s := &sender{}
	exported, err := r.Export(ctx, &agentpb.ExportVolume{Volume: source, TransferId: "roundtrip", Token: "secret"}, func(context.Context) (Sender, error) { return s, nil })
	if err != nil {
		t.Fatal(err)
	}
	imported, err := r.Import(ctx, &agentpb.ImportVolume{Volume: target, TransferId: "roundtrip", Token: "secret"}, func(context.Context) (Receiver, error) { return &receiver{chunks: s.chunks[1:]}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if exported.SizeBytes != imported.SizeBytes || exported.Sha256 != imported.Sha256 {
		t.Fatalf("mismatched result %v %v", exported, imported)
	}
	helper, err = r.helper(ctx, target, image, "verify", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := r.removeHelper(helper); err != nil {
			t.Error(err)
		}
	}()
	state, err := cli.ContainerInspect(ctx, helper, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if state.Container.State == nil || state.Container.State.Running || state.Container.State.Status != "created" {
		t.Fatal("helper was started")
	}
	archive, err := cli.CopyFromContainer(ctx, helper, client.CopyFromContainerOptions{SourcePath: "/data/."})
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Content.Close()
	tr := tar.NewReader(archive.Content)
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if h.Name != "secret" && h.Name != "./secret" && h.Name != "data/secret" {
				t.Fatalf("nested archive directory: %q", h.Name)
			}
			if h.Uid != 999 || h.Gid != 999 || h.Mode != 0600 {
				t.Fatalf("ownership lost: %+v", h)
			}
			data, err := io.ReadAll(tr)
			if err != nil || string(data) != "owned by uid 999\n" {
				t.Fatalf("file mismatch %q %v", data, err)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("file missing")
	}
}
