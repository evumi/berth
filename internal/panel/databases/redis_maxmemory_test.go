package databases

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/testutil"
)

func TestRedisMaxMemory(t *testing.T) {
	for name, tc := range map[string]struct {
		kernel, limit, value, want string
	}{
		"auto under gVisor":         {"4.19.0-gvisor", "256", "auto", "maxmemory 90mb\n"},
		"auto without gVisor":       {"6.8.0", "256", "auto", "maxmemory 144mb\n"},
		"auto with more memory":     {"4.19.0-gvisor", "1024", "auto", "maxmemory 474mb\n"},
		"auto in a tiny container":  {"6.8.0", "64", "auto", "maxmemory 16mb\n"},
		"auto without a known size": {"6.8.0", "0", "auto", ""},
		"a number":                  {"6.8.0", "256", "150", "maxmemory 150mb\n"},
		"switched off":              {"6.8.0", "256", "0", ""},
		"a database without it":     {"6.8.0", "256", "", ""},
		"not a number":              {"6.8.0", "256", "1gb\nsave 1", ""},
	} {
		t.Run(name, func(t *testing.T) {
			env := []string{"BERTH_ROLE=primary", "REDIS_PASSWORD=pw", "BERTH_MEMBER_HOST=m0", EnvMemoryMB + "=" + tc.limit}
			if tc.value != "" {
				env = append(env, RedisMaxMemoryKey+"="+tc.value)
			}
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "uname"), []byte("#!/bin/sh\necho "+tc.kernel+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			env = append(env, "PATH="+bin+":"+testutil.SHA256Path(t))
			out, err := renderRedisMemberConfig(t, t.TempDir(), env...)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" && strings.Contains(out, "maxmemory") || !strings.Contains(out, tc.want) {
				t.Fatalf("config, want %q:\n%s", tc.want, out)
			}
		})
	}
}

// New databases are limited; one restored from a database without a limit is not.
func TestRedisMaxMemoryVariable(t *testing.T) {
	c := Generate("redis")
	if got := ServiceVariables("redis", c)[RedisMaxMemoryKey]; got != RedisMaxMemoryAuto {
		t.Fatalf("new database: %q", got)
	}
	c.MaxMemory = ""
	if _, ok := ServiceVariables("redis", c)[RedisMaxMemoryKey]; ok {
		t.Fatal("stored an empty limit")
	}
}
