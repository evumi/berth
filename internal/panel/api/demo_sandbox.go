package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/demo"
	"github.com/evumi/berth/internal/panel/sandboxes"
	"github.com/evumi/berth/internal/panel/store"
)

// demoSandboxRestricted reports whether demo mode's sandbox limits apply to this request. A
// platform admin can exempt an organization; that holds for its members and machine tokens, whose
// scopes and quotas are still checked. The shared demo organization never is exempt: anyone can
// sign in to it, and its sweeper deletes sandboxes.
func (s *server) demoSandboxRestricted(r *http.Request) bool {
	if !s.demoRestricted(r) {
		return false
	}
	m := membership(r)
	if m == nil || s.d.Demo.IsDemoOrg(m.OrgID) {
		return true
	}
	o, err := s.d.Store.Org(m.OrgID).Get(r.Context())
	return err != nil || !o.DemoSandboxExempt
}

// demoLimit is a request above demo mode's limits. It is refused, not reduced: a caller that
// asked for a persistent volume must not get a sandbox that loses its files.
func demoLimit(field, msg string) error {
	return &Error{Status: http.StatusUnprocessableEntity, Code: codeDemoLimit, Message: msg, Field: field}
}

// demoDisabled is a sandbox feature demo mode turns off as a whole.
func demoDisabled(msg string) error {
	return &Error{Status: http.StatusForbidden, Code: codeDemoLimit, Message: msg}
}

func checkDemoMax(field string, got, limit int) error {
	if got > limit {
		return demoLimit(field, fmt.Sprintf("demo mode limits %s to %d", field, limit))
	}
	return nil
}

func checkDemoModes(storage core.SandboxStorageMode, lifecycle core.SandboxLifecycleMode, idle core.SandboxIdleAction) error {
	switch {
	case storage != "" && storage != core.SandboxStorageTmpfs:
		return demoLimit("storage_mode", "demo mode allows only storage_mode tmpfs")
	case lifecycle != "" && lifecycle != core.SandboxLifecycleEphemeral:
		return demoLimit("lifecycle_mode", "demo mode allows only lifecycle_mode ephemeral")
	case idle != "" && idle != core.SandboxIdleKill:
		return demoLimit("idle_action", "demo mode allows only idle_action kill")
	}
	return nil
}

func demoMaxIdleSeconds() int { return int(demo.MaxSandboxTTL.Seconds()) }

// limitDemoCreate refuses values above the demo limits and fills in the ones left out, which would
// otherwise come from a larger template. The response shows what was used.
func limitDemoCreate(in *sandboxes.CreateInput) error {
	if strings.TrimSpace(in.FromSnapshotID) != "" {
		return demoDisabled("sandbox snapshots are disabled in demo mode")
	}
	for _, c := range []struct {
		field      string
		got, limit int
	}{
		{"cpu_milli", in.CPUMilli, demo.MaxSandboxCPUMilli},
		{"memory_mb", in.MemoryMB, demo.MaxSandboxMemoryMB},
		{"disk_mb", in.DiskMB, demo.MaxSandboxDiskMB},
		{"pids_limit", in.PidsLimit, demo.MaxSandboxPids},
		{"idle_timeout_seconds", in.IdleTimeoutSeconds, demoMaxIdleSeconds()},
	} {
		if err := checkDemoMax(c.field, c.got, c.limit); err != nil {
			return err
		}
	}
	if err := checkDemoModes(in.StorageMode, in.LifecycleMode, in.IdleAction); err != nil {
		return err
	}
	if in.RuntimeMode != "" && in.RuntimeMode != core.SandboxRuntimeRunsc {
		return demoLimit("runtime_mode", "demo mode allows only runtime_mode runsc")
	}
	// A template made for a volume cannot quietly run without one.
	if t, ok := sandboxes.LookupTemplate(strings.TrimSpace(in.Template)); ok && in.StorageMode == "" && t.DefaultStorageMode == core.SandboxStorageVolume {
		return demoLimit("template", "template "+t.Key+" needs a persistent volume, which demo mode does not allow")
	}

	setDefault(&in.IdleTimeoutSeconds, demoMaxIdleSeconds())
	setDefault(&in.MemoryMB, demo.MaxSandboxMemoryMB)
	setDefault(&in.CPUMilli, demo.MaxSandboxCPUMilli)
	setDefault(&in.DiskMB, demoDefaultDiskMB(in.MemoryMB))
	setDefault(&in.PidsLimit, demo.MaxSandboxPids)
	in.StorageMode = core.SandboxStorageTmpfs
	in.LifecycleMode = core.SandboxLifecycleEphemeral
	in.IdleAction = core.SandboxIdleKill
	in.RuntimeMode = core.SandboxRuntimeRunsc
	return nil
}

// limitDemoFork is limitDemoCreate for a fork, whose omitted values come from the source.
func limitDemoFork(in *sandboxes.ForkInput, src *core.Sandbox) error {
	if src != nil && src.RuntimeMode == core.SandboxRuntimeStandard {
		return demoDisabled("standard runtime sandboxes are disabled in demo mode")
	}
	for _, c := range []struct {
		field      string
		got, limit int
	}{
		{"cpu_milli", in.CPUMilli, demo.MaxSandboxCPUMilli},
		{"memory_mb", in.MemoryMB, demo.MaxSandboxMemoryMB},
		{"disk_mb", in.DiskMB, demo.MaxSandboxDiskMB},
		{"idle_timeout_seconds", in.IdleTimeoutSeconds, demoMaxIdleSeconds()},
	} {
		if err := checkDemoMax(c.field, c.got, c.limit); err != nil {
			return err
		}
	}
	if err := checkDemoModes(in.StorageMode, in.LifecycleMode, in.IdleAction); err != nil {
		return err
	}
	if src == nil {
		src = &core.Sandbox{MemoryMB: demo.MaxSandboxMemoryMB, CPUMilli: demo.MaxSandboxCPUMilli, DiskMB: demo.MaxSandboxDiskMB}
	}
	// A fork takes the process limit of its source.
	if err := checkDemoMax("pids_limit", src.PidsLimit, demo.MaxSandboxPids); err != nil {
		return err
	}
	setDefault(&in.IdleTimeoutSeconds, demoMaxIdleSeconds())
	setDefault(&in.MemoryMB, min(src.MemoryMB, demo.MaxSandboxMemoryMB))
	setDefault(&in.CPUMilli, min(src.CPUMilli, demo.MaxSandboxCPUMilli))
	setDefault(&in.DiskMB, min(src.DiskMB, demoDefaultDiskMB(in.MemoryMB)))
	in.StorageMode = core.SandboxStorageTmpfs
	in.LifecycleMode = core.SandboxLifecycleEphemeral
	in.IdleAction = core.SandboxIdleKill
	return nil
}

// checkDemoStored refuses to start or resume a sandbox above the demo limits: one made while the
// organization was exempt or before demo mode was on. Stopping, reading and deleting still work.
func (s *server) checkDemoStored(r *http.Request) error {
	if !s.demoSandboxRestricted(r) {
		return nil
	}
	sbx, err := s.d.Sandboxes.Get(r.Context(), membership(r).OrgID, chi.URLParam(r, "sandbox"))
	if err != nil {
		return err
	}
	for _, c := range []struct {
		field      string
		got, limit int
	}{
		{"cpu_milli", sbx.CPUMilli, demo.MaxSandboxCPUMilli},
		{"memory_mb", sbx.MemoryMB, demo.MaxSandboxMemoryMB},
		{"disk_mb", sbx.DiskMB, demo.MaxSandboxDiskMB},
		{"pids_limit", sbx.PidsLimit, demo.MaxSandboxPids},
	} {
		if err := checkDemoMax(c.field, c.got, c.limit); err != nil {
			return err
		}
	}
	if err := checkDemoModes(sbx.StorageMode, sbx.LifecycleMode, sbx.IdleAction); err != nil {
		return err
	}
	if sbx.RuntimeMode == core.SandboxRuntimeStandard {
		return demoLimit("runtime_mode", "demo mode allows only runtime_mode runsc")
	}
	return nil
}

func setDefault(v *int, def int) {
	if *v == 0 {
		*v = def
	}
}

// demoDefaultDiskMB also respects the tmpfs share of the sandbox's memory.
func demoDefaultDiskMB(memoryMB int) int {
	if memoryMB >= core.MinSandboxMemoryMB {
		return min(demo.MaxSandboxDiskMB, core.MaxSandboxTmpfsDiskMB(memoryMB))
	}
	return demo.MaxSandboxDiskMB
}

type demoSandboxExemption struct {
	OrgID  string `json:"org_id"`
	Exempt bool   `json:"exempt"`
}

// getOrgDemoSandboxExemption is GET /platform/orgs/{org}/demo-sandbox-exemption (platform admin).
func (s *server) getOrgDemoSandboxExemption(w http.ResponseWriter, r *http.Request) {
	o, err := s.d.Store.Org(chi.URLParam(r, "org")).Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, demoSandboxExemption{OrgID: o.ID, Exempt: o.DemoSandboxExempt})
}

// putOrgDemoSandboxExemption is PUT /platform/orgs/{org}/demo-sandbox-exemption (platform admin).
// It also works while demo mode is off, so an organization can be prepared before it is turned on.
func (s *server) putOrgDemoSandboxExemption(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Exempt *bool `json:"exempt"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Exempt == nil {
		s.writeError(w, r, invalid("exempt", "exempt is required"))
		return
	}
	os := s.d.Store.Org(chi.URLParam(r, "org"))
	o, err := os.Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if *req.Exempt && s.d.Demo != nil && s.d.Demo.IsDemoOrg(o.ID) {
		s.writeError(w, r, invalid("exempt", "the shared demo organization cannot be exempted"))
		return
	}
	if o.DemoSandboxExempt != *req.Exempt {
		if err := os.UpdateOrg(r.Context(), store.OrgUpdate{DemoSandboxExempt: req.Exempt}); err != nil {
			s.writeError(w, r, err)
			return
		}
		// Both logs: the platform's, and the organization's own.
		meta := map[string]any{"org_id": o.ID, "old": o.DemoSandboxExempt, "new": *req.Exempt}
		s.auditPlatform(r, "platform.org_demo_sandbox_exemption.update", meta)
		s.audit(r, os, "org.demo_sandbox_exemption.update", "org:"+o.ID, meta)
	}
	writeJSON(w, http.StatusOK, demoSandboxExemption{OrgID: o.ID, Exempt: *req.Exempt})
}
