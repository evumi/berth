package quota

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

func setupSQLiteOrg(t *testing.T, org core.Org) (*core.Org, store.OrgStore) {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	u := &core.User{Email: "owner@example.com", Name: "Owner", PasswordHash: "hash"}
	if err := db.System().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if org.Slug == "" {
		org.Slug = "sbxorg"
	}
	if org.Name == "" {
		org.Name = "Sandbox Org"
	}
	if err := db.System().CreateOrg(ctx, &org, u.ID, &core.OrgKey{WrappedDEK: []byte("dek"), KEKVersion: 1}); err != nil {
		t.Fatal(err)
	}
	return &org, db.Org(org.ID)
}

func TestSandboxLimitsPrecedence(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name              string
		org, defaults     core.Org
		wantN, wantCPU, wantMem int
	}{
		{
			name:    "builtin defaults",
			wantN:   core.DefaultMaxSandboxes,
			wantCPU: core.DefaultMaxSandboxCPUMilli,
			wantMem: core.DefaultMaxSandboxMemoryMB,
		},
		{
			name:     "panel defaults override builtin",
			defaults: core.Org{MaxSandboxes: 4, MaxSandboxCPUMilli: 4000, MaxSandboxMemoryMB: 2048},
			wantN:    4,
			wantCPU:  4000,
			wantMem:  2048,
		},
		{
			name:     "explicit org overrides panel defaults",
			org:      core.Org{MaxSandboxes: 20, MaxSandboxCPUMilli: 16000, MaxSandboxMemoryMB: 16384},
			defaults: core.Org{MaxSandboxes: 4, MaxSandboxCPUMilli: 4000, MaxSandboxMemoryMB: 2048},
			wantN:    20,
			wantCPU:  16000,
			wantMem:  16384,
		},
		{
			name:     "mixed fields",
			org:      core.Org{MaxSandboxes: 3},
			defaults: core.Org{MaxSandboxCPUMilli: 5000},
			wantN:    3,
			wantCPU:  5000,
			wantMem:  core.DefaultMaxSandboxMemoryMB,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Sandbox quotas are independent of worker capacity (even zero capacity).
			c := Checker{
				Defaults: tc.defaults,
				Capacity: func(context.Context) (core.Org, error) { return core.Org{}, nil },
			}
			got := c.Limits(&tc.org)
			if got.MaxSandboxes != tc.wantN || got.MaxSandboxCPUMilli != tc.wantCPU || got.MaxSandboxMemoryMB != tc.wantMem {
				t.Fatalf("Limits = (%d, %d, %d), want (%d, %d, %d)",
					got.MaxSandboxes, got.MaxSandboxCPUMilli, got.MaxSandboxMemoryMB, tc.wantN, tc.wantCPU, tc.wantMem)
			}
			res, err := c.Resolve(ctx, &tc.org)
			if err != nil {
				t.Fatal(err)
			}
			if res.MaxSandboxes != tc.wantN || res.MaxSandboxCPUMilli != tc.wantCPU || res.MaxSandboxMemoryMB != tc.wantMem {
				t.Fatalf("Resolve with zero capacity = (%d, %d, %d), want (%d, %d, %d)",
					res.MaxSandboxes, res.MaxSandboxCPUMilli, res.MaxSandboxMemoryMB, tc.wantN, tc.wantCPU, tc.wantMem)
			}
		})
	}
}

func TestCheckSandbox(t *testing.T) {
	ctx := context.Background()

	t.Run("count, cpu, memory enforcement and non-active exclusion", func(t *testing.T) {
		org, os := setupSQLiteOrg(t, core.Org{
			MaxSandboxes:       2,
			MaxSandboxCPUMilli: 3000,
			MaxSandboxMemoryMB: 2048,
		})
		c := Checker{}

		// Non-active sandboxes must not count against active sandbox quotas.
		for _, st := range []core.SandboxStatus{core.SandboxStopping, core.SandboxStopped, core.SandboxExpired, core.SandboxFailed} {
			if err := os.CreateSandbox(ctx, &core.Sandbox{
				Image:    "alpine:3.21",
				Status:   st,
				CPUMilli: 4000,
				MemoryMB: 4096,
			}); err != nil {
				t.Fatal(err)
			}
		}

		// First active sandbox fits (creating).
		if err := c.CheckSandbox(ctx, org, os, 2000, 1024); err != nil {
			t.Fatalf("first sandbox should fit: %v", err)
		}
		if err := os.CreateSandbox(ctx, &core.Sandbox{
			Image:    "python:3.13-slim",
			Status:   core.SandboxCreating,
			CPUMilli: 2000,
			MemoryMB: 1024,
		}); err != nil {
			t.Fatal(err)
		}

		// CPU overflow (2000 + 1500 > 3000).
		err := c.CheckSandbox(ctx, org, os, 1500, 512)
		var qe *Error
		if !errors.As(err, &qe) || !errors.Is(err, core.ErrQuotaExceeded) || !strings.Contains(qe.Msg, "3500 millicores") {
			t.Fatalf("CPU quota err = %v", err)
		}

		// Memory overflow (1024 + 1536 > 2048).
		err = c.CheckSandbox(ctx, org, os, 500, 1536)
		if !errors.As(err, &qe) || !errors.Is(err, core.ErrQuotaExceeded) || !strings.Contains(qe.Msg, "2560 MB") {
			t.Fatalf("memory quota err = %v", err)
		}

		// Exact boundary fits (count=2, cpu=3000, mem=2048).
		if err := c.CheckSandbox(ctx, org, os, 1000, 1024); err != nil {
			t.Fatalf("boundary sandbox should fit: %v", err)
		}
		if err := os.CreateSandbox(ctx, &core.Sandbox{
			Image:    "node:22-slim",
			Status:   core.SandboxRunning,
			CPUMilli: 1000,
			MemoryMB: 1024,
		}); err != nil {
			t.Fatal(err)
		}

		// Count overflow (2 + 1 > 2). Also verify nil org falls back to os.Get.
		err = c.CheckSandbox(ctx, nil, os, 100, 128)
		if !errors.As(err, &qe) || !errors.Is(err, core.ErrQuotaExceeded) || !strings.Contains(qe.Msg, "2 active sandboxes") {
			t.Fatalf("count quota err = %v", err)
		}

		// ReadUsage reflects only active sandboxes (creating + running).
		u, err := ReadUsage(ctx, os)
		if err != nil {
			t.Fatal(err)
		}
		if u.Sandboxes != 2 || u.SandboxCPUMilli != 3000 || u.SandboxMemoryMB != 2048 {
			t.Fatalf("ReadUsage sandbox fields = (%d, %d, %d), want (2, 3000, 2048)",
				u.Sandboxes, u.SandboxCPUMilli, u.SandboxMemoryMB)
		}
	})

	t.Run("panel defaults and builtin defaults", func(t *testing.T) {
		org, os := setupSQLiteOrg(t, core.Org{})
		if err := os.CreateSandbox(ctx, &core.Sandbox{
			Image:    "alpine:3.21",
			Status:   core.SandboxRunning,
			CPUMilli: 1000,
			MemoryMB: 512,
		}); err != nil {
			t.Fatal(err)
		}
		// Panel default MaxSandboxes=1 rejects a second sandbox.
		c := Checker{Defaults: core.Org{MaxSandboxes: 1}}
		if err := c.CheckSandbox(ctx, org, os, 500, 256); !errors.Is(err, core.ErrQuotaExceeded) {
			t.Fatalf("panel default count limit = %v, want ErrQuotaExceeded", err)
		}
		// Builtin default MaxSandboxMemoryMB (8192) rejects 512 + 8000 = 8512.
		if err := (Checker{}).CheckSandbox(ctx, org, os, 500, 8000); !errors.Is(err, core.ErrQuotaExceeded) {
			t.Fatalf("builtin default memory limit = %v, want ErrQuotaExceeded", err)
		}
	})
}
