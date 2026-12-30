package docker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/core"
)

// labelBuildkit is build.LabelBuildkit; this package cannot import build (build imports it).
const labelBuildkit = "berth.buildkit"

// kindHeadscale is SystemMemory's own name for the mesh's Headscale; no berth.system value.
const kindHeadscale = "\x00headscale"

// SystemMemory is the memory of Berth's own containers on this node, in bytes, by owner.
type SystemMemory struct {
	Buildkit uint64 // buildkitd daemons
	Ingress  uint64 // Traefik
	Proxies  uint64 // east-west proxies
	Registry uint64 // the panel registry
	Other    uint64 // any other berth.system container

	Headscale    uint64 // the mesh's Headscale
	HasHeadscale bool   // false: none runs here, or its memory could not be read
}

// SetHeadscaleContainer names the Headscale container when it is not core.HeadscaleContainer
// ("" for the default). Safe for concurrent use.
func (r *Runtime) SetHeadscaleContainer(name string) {
	name = strings.TrimPrefix(name, "/")
	r.headscaleName.Store(&name)
}

// memoryKind is whose memory container c is ("" for none of Berth's own).
func (r *Runtime) memoryKind(c *container.Summary) string {
	switch {
	// A system container never carries berth.instance; one that does is counted as a workload
	// by Stats already.
	case c.Labels[LabelInstance] != "":
		return ""
	case c.Labels[labelBuildkit] != "":
		return labelBuildkit
	case c.Labels[LabelSystem] != "":
		return c.Labels[LabelSystem]
	case c.Labels[core.HeadscaleLabel] != "", c.Labels[core.HeadscaleMoveLabel] != "":
		return kindHeadscale
	}
	custom := r.headscaleName.Load()
	if !slices.ContainsFunc(c.Names, func(n string) bool {
		n = strings.TrimPrefix(n, "/")
		return n == core.HeadscaleContainer || (custom != nil && *custom != "" && n == *custom)
	}) {
		return ""
	}
	// Anything can carry the name, so the image has to agree.
	if _, known := core.KnownHeadscale(c.ImageID); known || core.HeadscaleImageName(c.Image) {
		return kindHeadscale
	}
	return ""
}

// SystemMemory sums the memory of running buildkitd, berth.system and Headscale containers in a
// single ContainerList RPC.
func (r *Runtime) SystemMemory(ctx context.Context) (SystemMemory, error) {
	list, err := r.cli.ContainerList(ctx, client.ContainerListOptions{})
	if err != nil {
		return SystemMemory{}, fmt.Errorf("list system containers: %w", err)
	}
	running := make(map[string]bool, len(list.Items))
	for _, c := range list.Items {
		running[c.ID] = true
	}
	r.pruneCgroupMeta(running) // this list is unfiltered, so it covers every cached container
	var out SystemMemory
	var mu sync.Mutex
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, c := range list.Items {
		kind := r.memoryKind(&c)
		if kind == "" {
			continue
		}
		cid := c.ID
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			if mem, ok := r.containerMemory(ctx, cid); ok {
				mu.Lock()
				out.add(kind, mem)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return out, nil
}

// add credits mem to the owner named by kind: labelBuildkit, kindHeadscale or a berth.system
// value.
func (m *SystemMemory) add(kind string, mem uint64) {
	switch kind {
	case labelBuildkit:
		m.Buildkit += mem
	case kindHeadscale:
		m.Headscale += mem
		m.HasHeadscale = true
	case "traefik":
		m.Ingress += mem
	case "envproxy":
		m.Proxies += mem
	case "registry":
		m.Registry += mem
	default:
		m.Other += mem
	}
}

func (r *Runtime) containerMemory(ctx context.Context, id string) (uint64, bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if mem, ok := r.readCgroupMemoryFast(ctx, id); ok {
		return mem, true
	}
	res, err := r.cli.ContainerStats(ctx, id, client.ContainerStatsOptions{})
	if err != nil {
		return 0, false
	}
	defer res.Body.Close()
	mem, err := decodeSlimMemStats(res.Body)
	if err != nil {
		return 0, false
	}
	return mem, true
}
