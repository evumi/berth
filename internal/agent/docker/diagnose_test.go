package docker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
)

const (
	diagSecret = "s3cr3t-token-value"
	diagVolume = "berth-org_a1-proj_b1-env_c1-svc_d1-data"
)

// diagEngine is an engine with one instance container whose command and processes carry a
// secret. labels/state override the defaults.
func diagEngine(t *testing.T, mutate func(c map[string]any)) *Runtime {
	t.Helper()
	ctr := map[string]any{
		"Id": "ctr1", "Image": "sha256:img1", "RestartCount": 3,
		"State": map[string]any{
			"Status": "running", "Running": true, "OOMKilled": false, "ExitCode": 137,
			"StartedAt": "2026-12-01T10:00:00Z", "FinishedAt": "2026-12-01T09:00:00Z", "Error": "boom " + diagSecret,
		},
		"Config": map[string]any{
			"Image": "vikunja/vikunja:1.0", "Entrypoint": []string{"/app/vikunja"}, "Cmd": []string{"--token", diagSecret},
			"Env":    []string{"API_TOKEN=" + diagSecret, "DEBUG=true"},
			"Labels": map[string]string{LabelInstance: "ins_1", LabelRedactEnv: "API_TOKEN"},
		},
		"HostConfig": map[string]any{"Runtime": "runsc", "Memory": 512 << 20},
		"Mounts": []map[string]any{
			{"Type": "volume", "Name": diagVolume, "Source": "/var/lib/docker/volumes/x/_data", "Destination": "/app/data", "RW": true},
			{"Type": "volume", "Name": strings.Repeat("ab", 32), "Source": "/var/lib/docker/volumes/y/_data", "Destination": "/anon", "RW": true},
			{"Type": "volume", "Name": diagVolume, "Source": "/host/path", "Destination": "/ro", "RW": false},
			{"Type": "tmpfs", "Destination": "/tmp", "RW": true},
		},
		"NetworkSettings": map[string]any{"Ports": map[string]any{
			"3456/tcp": []map[string]string{{"HostIp": "0.0.0.0", "HostPort": "32768"}}, "9000/udp": nil,
		}},
	}
	if mutate != nil {
		mutate(ctr)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/containers/ctr1/json"):
			_ = json.NewEncoder(w).Encode(ctr)
		case strings.HasSuffix(p, "/containers/missing/json"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such container"}`))
		case strings.HasSuffix(p, "/images/sha256:img1/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:img1", "RepoDigests": []string{"vikunja/vikunja@sha256:abc"}})
		case strings.HasSuffix(p, "/containers/ctr1/stats"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"read": "2026-12-01T10:00:02Z", "preread": "2026-12-01T10:00:01Z",
				"cpu_stats":    map[string]any{"cpu_usage": map[string]any{"total_usage": 600_000_000}},
				"precpu_stats": map[string]any{"cpu_usage": map[string]any{"total_usage": 100_000_000}},
				"memory_stats": map[string]any{"usage": 300 << 20, "stats": map[string]any{"inactive_file": 44 << 20}},
			})
		case strings.HasSuffix(p, "/containers/ctr1/top"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Titles":    []string{"PID", "CMD"},
				"Processes": [][]string{{"1", "/app/vikunja --token " + diagSecret}, {"7", "sleep 1"}},
			})
		case strings.HasSuffix(p, "/system/df"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []map[string]any{{"Name": diagVolume, "UsageData": map[string]any{"Size": 4096, "RefCount": 1}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	return &Runtime{cli: cli, log: slog.New(slog.DiscardHandler), redact: map[string][]string{}}
}

func TestDiagnoseInstance(t *testing.T) {
	r := diagEngine(t, nil)
	out, err := r.DiagnoseInstance(context.Background(), &agentpb.DiagnoseInstance{InstanceId: "ins_1", ContainerId: "ctr1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.State != "running" || out.RestartCount != 3 || out.ExitCode != 137 || out.OomKilled || out.Runtime != "runsc" {
		t.Fatalf("state %+v", out)
	}
	if want := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).Unix(); out.StartedAtUnix != want {
		t.Fatalf("started %d", out.StartedAtUnix)
	}
	if out.Image != "vikunja/vikunja:1.0" || out.ImageId != "sha256:img1" || len(out.RepoDigests) != 1 || out.RepoDigests[0] != "vikunja/vikunja@sha256:abc" {
		t.Fatalf("image %q %q %v", out.Image, out.ImageId, out.RepoDigests)
	}
	if out.MemoryLimitBytes != 512<<20 || out.MemoryUsageBytes != 256<<20 || out.CpuMilli != 500 {
		t.Fatalf("resources mem=%d/%d cpu=%d", out.MemoryUsageBytes, out.MemoryLimitBytes, out.CpuMilli)
	}

	// nothing the engine reports for env, no host paths, no secret anywhere in the answer
	raw, _ := json.Marshal(out)
	for _, bad := range []string{diagSecret, "API_TOKEN", "DEBUG", "/var/lib/docker", "/host/path"} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("%q in the answer: %s", bad, raw)
		}
	}
	if got := strings.Join(out.Command, " "); got != "--token ***" {
		t.Fatalf("command %q", got)
	}
	if out.EngineError != "boom ***" {
		t.Fatalf("engine error %q", out.EngineError)
	}
	if len(out.Processes) != 2 || out.Processes[0].Cells[1] != "/app/vikunja --token ***" || out.Processes[1].Cells[1] != "sleep 1" {
		t.Fatalf("processes %+v", out.Processes)
	}
	found := false
	for _, n := range out.Notes {
		found = found || strings.Contains(n, "gVisor")
	}
	if !found {
		t.Fatalf("no gVisor note: %v", out.Notes)
	}

	// mounts: sorted by target; named, anonymous, read-only, tmpfs; size only for the named volume
	type m struct {
		kind, name string
		ro         bool
		size       int64
	}
	want := map[string]m{
		"/anon":     {"anonymous_volume", "", false, -1},
		"/app/data": {"volume", diagVolume, false, 4096},
		"/ro":       {"volume", diagVolume, true, 4096},
		"/tmp":      {"tmpfs", "", false, -1},
	}
	if len(out.Mounts) != len(want) {
		t.Fatalf("mounts %+v", out.Mounts)
	}
	for i, dm := range out.Mounts {
		w := want[dm.Target]
		if dm.Kind != w.kind || dm.Name != w.name || dm.ReadOnly != w.ro || dm.SizeBytes != w.size {
			t.Fatalf("mount %s = %+v, want %+v", dm.Target, dm, w)
		}
		if i > 0 && out.Mounts[i-1].Target > dm.Target {
			t.Fatalf("mounts not sorted: %+v", out.Mounts)
		}
	}
	if len(out.Ports) != 2 || out.Ports[0].ContainerPort != 3456 || out.Ports[0].HostPort != 32768 || out.Ports[0].Protocol != "tcp" ||
		out.Ports[1].ContainerPort != 9000 || out.Ports[1].HostPort != 0 || out.Ports[1].Protocol != "udp" {
		t.Fatalf("ports %+v", out.Ports)
	}
}

// What is not safe or not possible is left out, with a note, instead of failing the view.
func TestDiagnoseInstanceLeavesOutWhatItCannotRedact(t *testing.T) {
	r := diagEngine(t, func(c map[string]any) {
		c["Config"].(map[string]any)["Labels"].(map[string]string)[LabelFiles] = `["/etc/app.conf"]`
		c["State"] = map[string]any{"Status": "exited", "ExitCode": 1, "StartedAt": "2026-12-01T10:00:00Z", "FinishedAt": "2026-12-01T10:01:00Z", "OOMKilled": true}
	})
	out, err := r.DiagnoseInstance(context.Background(), &agentpb.DiagnoseInstance{InstanceId: "ins_1", ContainerId: "ctr1"})
	if err != nil {
		t.Fatal(err)
	}
	// the files archive is not served by the fake: the redaction values cannot be loaded
	if len(out.Command) != 0 || len(out.Entrypoint) != 0 || len(out.Processes) != 0 {
		t.Fatalf("unredacted data returned: %+v", out)
	}
	if out.State != "exited" || !out.OomKilled || out.FinishedAtUnix == 0 || out.MemoryUsageBytes != -1 || out.CpuMilli != -1 {
		t.Fatalf("exited container %+v", out)
	}
	joined := strings.Join(out.Notes, "|")
	if !strings.Contains(joined, "left out") || !strings.Contains(joined, "not running") {
		t.Fatalf("notes %v", out.Notes)
	}
}

// Anything but the named managed instance looks like a missing container.
func TestDiagnoseInstanceRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(c map[string]any)
		req    *agentpb.DiagnoseInstance
		want   error
	}{
		{"unknown container", nil, &agentpb.DiagnoseInstance{InstanceId: "ins_1", ContainerId: "missing"}, ErrExecNotFound},
		{"another instance's container", nil, &agentpb.DiagnoseInstance{InstanceId: "ins_other", ContainerId: "ctr1"}, ErrExecNotFound},
		{"no ids", nil, &agentpb.DiagnoseInstance{}, ErrInvalid},
		{"system container", func(c map[string]any) {
			c["Config"].(map[string]any)["Labels"].(map[string]string)[LabelSystem] = "envproxy"
		}, &agentpb.DiagnoseInstance{InstanceId: "ins_1", ContainerId: "ctr1"}, ErrExecNotFound},
		{"no-exec infrastructure", func(c map[string]any) {
			c["Config"].(map[string]any)["Labels"].(map[string]string)[LabelNoExec] = "1"
		}, &agentpb.DiagnoseInstance{InstanceId: "ins_1", ContainerId: "ctr1"}, ErrExecNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := diagEngine(t, tc.mutate).DiagnoseInstance(context.Background(), tc.req)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// On Podman the compat inspect reports the runtime as "oci"; the answer names the runtime the
// native inspect reports, and a gVisor container gets the note about its process list.
func TestDiagnoseInstancePodmanRuntime(t *testing.T) {
	r := diagEngine(t, func(c map[string]any) {
		c["HostConfig"] = map[string]any{"Runtime": "oci", "Memory": 512 << 20}
	})
	lp := newPodmanFake(t, "/usr/local/bin/runsc")
	r.libpod = engine.NewLibpod(lp.host)
	out, err := r.DiagnoseInstance(context.Background(), &agentpb.DiagnoseInstance{InstanceId: "ins_1", ContainerId: "ctr1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Runtime != "runsc" {
		t.Fatalf("runtime %q, want runsc from the native inspect", out.Runtime)
	}
	if !slices.ContainsFunc(out.Notes, func(n string) bool { return strings.Contains(n, "gVisor") }) {
		t.Fatalf("no gVisor note: %v", out.Notes)
	}
}
