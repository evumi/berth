//go:build !linux

package docker

import "context"

func (r *Runtime) invalidateCgroupMeta(containerID string) {
	if containerID == "" {
		return
	}
	r.cgroupMu.Lock()
	delete(r.cgroupCache, containerID)
	r.cgroupMu.Unlock()
}

func (r *Runtime) pruneCgroupMeta(live map[string]bool) {
	r.cgroupMu.Lock()
	for id := range r.cgroupCache {
		if !live[id] {
			delete(r.cgroupCache, id)
		}
	}
	r.cgroupMu.Unlock()
}

func (r *Runtime) readCgroupMemoryFast(context.Context, string) (uint64, bool) {
	return 0, false
}

func (r *Runtime) readCgroupStatsFast(context.Context, string) (cgroupSample, bool) {
	return cgroupSample{}, false
}
