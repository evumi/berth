package docker

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/moby/moby/client"
)

// labelBuildkit is build.LabelBuildkit; this package cannot import build (build imports it).
const labelBuildkit = "berth.buildkit"

// SystemMemory is the memory of Berth's own containers on this node, in bytes, by owner.
type SystemMemory struct {
	Buildkit uint64 // buildkitd daemons
	Ingress  uint64 // Traefik
	Proxies  uint64 // east-west proxies
	Registry uint64 // the panel registry
	Other    uint64 // any other berth.system container
}

// SystemMemory sums the memory of running buildkitd and berth.system containers in a single
// ContainerList RPC.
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
		// A system container never carries berth.instance; one that does is counted as a
		// workload by Stats already.
		if c.Labels[LabelInstance] != "" {
			continue
		}
		var kind string
		switch {
		case c.Labels[labelBuildkit] != "":
			kind = labelBuildkit
		case c.Labels[LabelSystem] != "":
			kind = c.Labels[LabelSystem]
		default:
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

// add credits mem to the owner named by kind: labelBuildkit or a berth.system value.
func (m *SystemMemory) add(kind string, mem uint64) {
	switch kind {
	case labelBuildkit:
		m.Buildkit += mem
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
