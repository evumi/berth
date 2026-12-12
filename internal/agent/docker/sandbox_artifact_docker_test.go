//go:build docker

package docker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestSandboxPublishArtifactDocker(t *testing.T) {
	image := os.Getenv("BERTH_TEST_SANDBOX_IMAGE")
	if image == "" {
		image = "debian:bookworm-slim"
	}
	r, run := newTestRuntime(t, image)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	opts, err := sandboxCreateOptions(&agentpb.CreateSandbox{
		SandboxId: "sbx_" + run, OrgId: "org_" + run, Image: image,
		NetworkMode: string(core.SandboxNetworkIsolated), ReadonlyRootfs: true,
		HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
		Env:              map[string]string{"TAR_OPTIONS": "--invalid-option"},
	}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := r.create(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, err := r.cli.ContainerRemove(context.Background(), c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		if err != nil {
			t.Error(err)
		}
	})
	if err := r.startContainer(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	exec := func(argv ...string) {
		t.Helper()
		if _, code, err := execIO(ctx, r.cli, c.ID, SandboxUser, argv, nil, 4096); err != nil || code != 0 {
			t.Fatalf("%q: exit %d, %v", argv, code, err)
		}
	}
	const project = SandboxHomeDir + "/web[1]"
	const dist = project + "/build*/out?"
	const file = dist + "/-index.html"
	exec("mkdir", "-p", "--", dist, project+"/build2/out3", project+"/node_modules")
	if _, code, err := execIO(ctx, r.cli, c.ID, SandboxUser, []string{"tee", "--", file}, strings.NewReader("site"), 4096); err != nil || code != 0 {
		t.Fatalf("write fixture: exit %d, %v", code, err)
	}
	exec("touch", "--", project+"/build2/out3/wrong.html")
	version, _, _ := execIO(ctx, r.cli, c.ID, SandboxUser, []string{"find", "--version"}, nil, 4096)
	gnu := bytes.Contains(version, []byte("GNU findutils"))
	if gnu {
		// A sparse sibling exceeds the entire raw stream budget without
		// consuming any workspace blocks.
		exec("truncate", "-s", "1073741825", "--", project+"/node_modules/cache")
	}
	var dst bytes.Buffer
	archive, err := exportArtifact(ctx, r.cli, c.ID, file, &dst, nil)
	if err != nil || archive || dst.String() != "site" {
		t.Fatalf("nested file: archive=%t, bytes=%d, err=%v", archive, dst.Len(), err)
	}
	dst.Reset()
	archive, err = exportArtifact(ctx, r.cli, c.ID, dist, &dst, nil)
	if err != nil || !archive {
		t.Fatalf("nested directory: archive=%t, err=%v", archive, err)
	}
	gz, err := gzip.NewReader(&dst)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	if h, err := tr.Next(); err != nil || h.Name != "-index.html" {
		t.Fatalf("archive root: %v, %v", h, err)
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatalf("extra entry: %v", err)
	}
	if gnu {
		// Swap an ancestor after the canonical path check but before find.
		exec("mv", "--", project+"/build*", SandboxHomeDir+"/moved")
		exec("ln", "-s", "--", SandboxHomeDir+"/moved", project+"/build*")
		argv := artifactFindCommand(file, "web[1]")
		if n, err := execStreamOutLimited(ctx, r.cli, c.ID, SandboxUser, argv, io.Discard, 1<<20, nil); err != nil || n != 0 {
			t.Fatalf("swapped ancestor: bytes=%d, err=%v", n, err)
		}
	}
}
