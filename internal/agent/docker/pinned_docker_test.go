//go:build docker

package docker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// A node that cannot reach Docker Hub (a docker:dind on an internal network) with the pinned
// HAProxy image loaded by docker load under another name, as DEPLOYMENT's troubleshooting tells
// an operator to do: Docker itself can neither pull the pinned reference nor resolve it, but the
// panel's pre-pull succeeds without the registry and RunContainer starts the proxy from it.
func TestPinnedImageOnOfflineNode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	host, err := client.New(client.FromEnv)
	if err != nil {
		t.Skip(err)
	}
	const dind = "docker:29-dind"
	for _, img := range []string{dind, core.HAProxyImage} {
		if _, err := host.ImageInspect(ctx, img); err != nil {
			t.Skipf("%s not present: %v", img, err)
		}
	}
	run := fmt.Sprint(time.Now().UnixNano())
	netName, name := "berth-test-offline-"+run, "berth-test-offline-"+run
	if _, err := host.NetworkCreate(ctx, netName, client.NetworkCreateOptions{Internal: true, Labels: map[string]string{"berth.test": "1"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = host.NetworkRemove(context.Background(), netName, client.NetworkRemoveOptions{}) })
	if _, err := host.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name,
		Config:           &container.Config{Image: dind, Env: []string{"DOCKER_TLS_CERTDIR="}, Labels: map[string]string{"berth.test": "1"}},
		HostConfig:       &container.HostConfig{Privileged: true, NetworkMode: container.NetworkMode(netName)},
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{netName: {}}},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = host.ContainerRemove(context.Background(), name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})
	if _, err := host.ContainerStart(ctx, name, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := host.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ip := ins.Container.NetworkSettings.Networks[netName].IPAddress.String()
	t.Setenv("DOCKER_HOST", "tcp://"+ip+":2375")
	node, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if _, err := node.Ping(ctx, client.PingOptions{}); err == nil {
			break
		} else if i > 120 {
			t.Fatalf("dind: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}

	// The image, saved on a machine that has it and loaded on the node under another name.
	tag := "berth-test/haproxy:" + run
	if _, err := host.ImageTag(ctx, client.ImageTagOptions{Source: core.HAProxyImage, Target: tag}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = host.ImageRemove(context.Background(), tag, client.ImageRemoveOptions{}) })
	saved, err := host.ImageSave(ctx, []string{tag}, client.ImageSaveWithPlatforms(ocispec.Platform{OS: "linux", Architecture: "amd64"}))
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := node.ImageLoad(ctx, saved)
	if err != nil {
		t.Fatal(err)
	}
	_ = loaded.Close()
	_ = saved.Close()

	// Docker alone: the pinned reference is neither pullable nor known.
	if resp, err := node.ImagePull(ctx, core.HAProxyImage, client.ImagePullOptions{}); err == nil {
		if err := resp.Wait(ctx); err == nil {
			t.Fatal("the node reached the registry; the test needs an offline node")
		}
	}
	if _, err := node.ImageInspect(ctx, core.HAProxyImage); err == nil {
		t.Fatal("the loaded image resolves under the pinned reference by itself")
	}

	r, err := New(ctx, Options{ExtraLabels: map[string]string{"berth.test": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.PullImage(ctx, core.HAProxyImage, nil); err != nil {
		t.Fatalf("pre-pull on the offline node: %v", err)
	}
	res, err := r.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "offline-" + run, Image: core.HAProxyImage, Name: "berth-test-offline-hap-" + run,
		Command: []string{"sh", "-c", "sleep 60"}, ExecCommand: true,
		Labels: map[string]string{"berth.org": "org_test", "berth.project": "prj_test"}})
	if err != nil {
		t.Fatalf("run on the offline node: %v", err)
	}
	c, err := node.ContainerInspect(ctx, res.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Container.Config.Labels[LabelImageRef]; got != core.HAProxyImage || !strings.HasPrefix(c.Container.Config.Image, "sha256:") {
		t.Fatalf("created from %q, recorded %q", c.Container.Config.Image, got)
	}
}
