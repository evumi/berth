package docker

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/moby/moby/client"
)

// volumeUsageTTL bounds how often VolumeUsage asks Docker to size every volume on the node
// (Docker walks each volume's files to do it).
const volumeUsageTTL = time.Minute

// volumeUsageTimeout bounds one measurement; it runs detached from the request that started it.
const volumeUsageTimeout = 2 * time.Minute

// maxVolumeUsageNames bounds one request (a database's members in one environment).
const maxVolumeUsageNames = 32

// volumeUsageCache runs at most one measurement at a time. While one runs, requests get the
// previous result if there is one; only the very first requests wait for it.
type volumeUsageCache struct {
	mu     sync.Mutex
	at     time.Time // when the cached measurement started
	sizes  map[string]int64
	flight chan struct{} // closed when the running measurement ends; nil when none runs
	err    error         // the last measurement's error, for requests that waited on it
}

// VolumeUsage reports Docker's size of each named service volume on this node: -1 when Docker
// does not know it, absent when the volume does not exist here. Other names are refused.
func (r *Runtime) VolumeUsage(ctx context.Context, names []string) (map[string]int64, time.Time, error) {
	return r.volUsage.get(ctx, names, time.Now, func(ctx context.Context) (map[string]int64, error) {
		du, err := r.cli.DiskUsage(ctx, client.DiskUsageOptions{Volumes: true})
		if err != nil {
			return nil, fmt.Errorf("volume disk usage: %w", err)
		}
		out := make(map[string]int64, len(du.Volumes.Items))
		for _, v := range du.Volumes.Items {
			size := int64(-1)
			if v.UsageData != nil {
				size = v.UsageData.Size
			}
			out[v.Name] = size
		}
		return out, nil
	})
}

func (c *volumeUsageCache) get(ctx context.Context, names []string, now func() time.Time, measure func(context.Context) (map[string]int64, error)) (map[string]int64, time.Time, error) {
	if len(names) == 0 || len(names) > maxVolumeUsageNames {
		return nil, time.Time{}, invalid("between 1 and %d volumes", maxVolumeUsageNames)
	}
	for _, n := range names {
		if !serviceVolumeRE.MatchString(n) {
			return nil, time.Time{}, invalid("not a service volume")
		}
	}
	c.mu.Lock()
	if c.sizes != nil && now().Sub(c.at) <= volumeUsageTTL {
		defer c.mu.Unlock()
		return c.pick(names), c.at, nil
	}
	if c.flight == nil {
		c.start(now, measure)
	}
	if c.sizes != nil { // stale but usable: never wait on Docker for it
		defer c.mu.Unlock()
		return c.pick(names), c.at, nil
	}
	flight := c.flight
	c.mu.Unlock()
	select {
	case <-flight:
	case <-ctx.Done():
		return nil, time.Time{}, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sizes == nil {
		return nil, time.Time{}, c.err
	}
	return c.pick(names), c.at, nil
}

// start runs one measurement detached from any request, bounded by volumeUsageTimeout. c.mu held.
func (c *volumeUsageCache) start(now func() time.Time, measure func(context.Context) (map[string]int64, error)) {
	done := make(chan struct{})
	c.flight = done
	began := now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), volumeUsageTimeout)
		sizes, err := measure(ctx)
		cancel()
		c.mu.Lock()
		if err == nil {
			c.sizes, c.at = sizes, began
		}
		c.err, c.flight = err, nil
		c.mu.Unlock()
		close(done)
	}()
}

// pick answers the names asked for. c.mu held.
func (c *volumeUsageCache) pick(names []string) map[string]int64 {
	out := make(map[string]int64, len(names))
	for _, n := range names {
		if s, ok := c.sizes[n]; ok {
			out[n] = s
		}
	}
	return out
}
