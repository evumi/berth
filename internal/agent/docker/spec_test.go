package docker

import (
	"encoding/base64"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/mount"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
)

func validReq() *agentpb.RunContainer {
	return &agentpb.RunContainer{
		InstanceId: "inst1", Image: "nginx:alpine", Name: "berth-web-inst1",
		Network: "berth-env1", NetworkAliases: []string{"web"},
		Env:           map[string]string{"SECRET": "hunter2hunter2", "PORT": "8080"},
		Labels:        map[string]string{"berth.org": "o1"},
		ContainerPort: 80, CpuMilli: 500, MemoryMb: 256,
		Volumes: []*agentpb.VolumeMount{{Name: "berth-data-1", MountPath: "/data"}},
	}
}

func TestValidateRun(t *testing.T) {
	tests := []struct {
		name string
		mod  func(r *agentpb.RunContainer)
		ok   bool
	}{
		{"valid", func(*agentpb.RunContainer) {}, true},
		{"CPU request below limit", func(r *agentpb.RunContainer) { r.CpuRequestMilli = 100 }, true},
		{"CPU request exceeds limit", func(r *agentpb.RunContainer) { r.CpuRequestMilli = 501 }, false},
		{"OOM score", func(r *agentpb.RunContainer) { r.OomScoreAdj = 800 }, true},
		{"negative OOM score", func(r *agentpb.RunContainer) { r.OomScoreAdj = -1 }, false},
		{"OOM score above 1000", func(r *agentpb.RunContainer) { r.OomScoreAdj = 1001 }, false},
		{"negative CPU request", func(r *agentpb.RunContainer) { r.CpuRequestMilli = -1 }, false},
		{"no network", func(r *agentpb.RunContainer) { r.Network, r.NetworkAliases = "", nil }, true},
		{"host path volume", func(r *agentpb.RunContainer) { r.Volumes[0].Name = "/var/run/docker.sock" }, false},
		{"relative path volume", func(r *agentpb.RunContainer) { r.Volumes[0].Name = "./data" }, false},
		{"dotdot volume", func(r *agentpb.RunContainer) { r.Volumes[0].Name = "a..b" }, false},
		{"home volume", func(r *agentpb.RunContainer) { r.Volumes[0].Name = "~/x" }, false},
		{"windows path", func(r *agentpb.RunContainer) { r.Volumes[0].Name = "C:\\x" }, false},
		{"mount root", func(r *agentpb.RunContainer) { r.Volumes[0].MountPath = "/" }, false},
		{"mount relative", func(r *agentpb.RunContainer) { r.Volumes[0].MountPath = "data" }, false},
		{"mount unclean", func(r *agentpb.RunContainer) { r.Volumes[0].MountPath = "/a/../etc" }, false},
		{"mount with options", func(r *agentpb.RunContainer) { r.Volumes[0].MountPath = "/data:rw" }, false},
		{"host network", func(r *agentpb.RunContainer) { r.Network = "host" }, false},
		{"bridge network", func(r *agentpb.RunContainer) { r.Network = "bridge" }, false},
		{"container network", func(r *agentpb.RunContainer) { r.Network = "container:abc" }, false},
		{"no instance", func(r *agentpb.RunContainer) { r.InstanceId = "" }, false},
		{"bad image", func(r *agentpb.RunContainer) { r.Image = "-bad" }, false},
		{"bad name", func(r *agentpb.RunContainer) { r.Name = "../x" }, false},
		{"label mismatch", func(r *agentpb.RunContainer) { r.Labels[LabelInstance] = "other" }, false},
		{"bad env", func(r *agentpb.RunContainer) { r.Env["A=B"] = "x" }, false},
		{"bad port", func(r *agentpb.RunContainer) { r.ContainerPort = 70000 }, false},
		{"aliases without network", func(r *agentpb.RunContainer) { r.Network = "" }, false},
		{"healthcheck argv", func(r *agentpb.RunContainer) { r.HealthcheckCommand = []string{"/bin/check", "--queue", "a b; $(id)"} }, true},
		{"healthcheck without program", func(r *agentpb.RunContainer) { r.HealthcheckCommand = []string{"", "x"} }, false},
		{"healthcheck NUL", func(r *agentpb.RunContainer) { r.HealthcheckCommand = []string{"check", "a\x00"} }, false},
		{"healthcheck negative interval", func(r *agentpb.RunContainer) {
			r.HealthcheckCommand, r.HealthcheckIntervalSeconds = []string{"check"}, -1
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := validReq()
			tt.mod(r)
			err := validateRun(r)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Fatalf("not ErrInvalid: %v", err)
			}
		})
	}
}

func TestCPUReservationPreservesBurstLimit(t *testing.T) {
	r := validReq()
	r.CpuRequestMilli = 100
	r.OomScoreAdj = 400
	h := createOptions(r, netip.MustParseAddr("127.0.0.1"), "runsc").HostConfig
	if h.NanoCPUs != 500_000_000 || h.CPUShares != 102 || h.OomScoreAdj != 400 {
		t.Fatalf("CPU cap/weight: %+v", h.Resources)
	}
}

func TestCreateOptionsSecurity(t *testing.T) {
	ip := netip.MustParseAddr("127.0.0.1")
	opts := createOptions(validReq(), ip, "runsc")
	h := opts.HostConfig
	if h.Privileged || len(h.Binds) != 0 || len(h.CapAdd) != 0 || h.PublishAllPorts {
		t.Fatalf("unsafe host config: %+v", h)
	}
	if strings.Join(h.SecurityOpt, ",") != "no-new-privileges:true" {
		t.Fatalf("security opts %v", h.SecurityOpt)
	}
	if !strings.Contains(strings.Join(h.CapDrop, ","), "NET_RAW") {
		t.Fatalf("cap drop %v", h.CapDrop)
	}
	if h.Runtime != "runsc" || h.NanoCPUs != 500_000_000 || h.Memory != 256<<20 || h.PidsLimit == nil || *h.PidsLimit <= 0 {
		t.Fatalf("resources %+v", h.Resources)
	}
	if h.LogConfig.Type != "json-file" || h.LogConfig.Config["max-size"] != "10240k" || h.LogConfig.Config["max-file"] != "3" {
		t.Fatalf("log config %+v", h.LogConfig)
	}
	if h.RestartPolicy.Name != "on-failure" || h.RestartPolicy.MaximumRetryCount != 5 {
		t.Fatalf("restart %+v", h.RestartPolicy)
	}
	for _, m := range h.Mounts {
		if m.Type != mount.TypeVolume {
			t.Fatalf("non-volume mount %+v", m)
		}
	}
	for p, bs := range h.PortBindings {
		if p.Num() != 80 || len(bs) != 1 || bs[0].HostIP != ip || bs[0].HostPort != "" {
			t.Fatalf("binding %v %+v", p, bs)
		}
	}
	l := opts.Config.Labels
	if l[LabelInstance] != "inst1" || l[LabelManaged] != "1" || l[LabelRedactEnv] != "SECRET" || l["berth.org"] != "o1" {
		t.Fatalf("labels %v", l)
	}
	if got := opts.NetworkingConfig.EndpointsConfig["berth-env1"].Aliases; len(got) != 1 || got[0] != "web" {
		t.Fatalf("aliases %v", got)
	}
	if string(h.NetworkMode) != "berth-env1" {
		t.Fatalf("network mode %s", h.NetworkMode)
	}
}

func TestEnvSecrets(t *testing.T) {
	got := envSecrets([]string{"PATH=/usr/bin", "SECRET=abc=def", "PORT=80", "TOKEN=t"}, "SECRET,TOKEN")
	if strings.Join(got, "|") != "abc=def|t" {
		t.Fatalf("got %v", got)
	}
}

func TestPublicSettingsInContainerLogs(t *testing.T) {
	env := map[string]string{
		"PORT": "8080", "REDIS_PORT": "6379", "NODE_ENV": "production", "LOG_LEVEL": "info",
		"PASSWORD": "637912", "TOKEN": "private-token",
	}
	for _, label := range []string{
		strings.Join(redactEnvKeys(env), ","),
		"PORT,REDIS_PORT,NODE_ENV,LOG_LEVEL,PASSWORD,TOKEN", // pre-upgrade label after restart
	} {
		r := redact.New(envSecrets(envList(env), label))
		got := r.String("listen :8080 production info credential=637912 token=private-token encoded=" + base64.StdEncoding.EncodeToString([]byte("637912")))
		if want := "listen :8080 production info credential=*** token=*** encoded=***"; got != want {
			t.Fatalf("label=%q got=%q want=%q", label, got, want)
		}
	}
}

// Ordinary configuration stays readable in logs; a value another private variable shares is
// still redacted, and a short secret only as a whole token.
func TestOrdinaryConfigInContainerLogs(t *testing.T) {
	env := map[string]string{
		"FLOWISE_DATA_DIR": "/home/node/.flowise", "DEBUG": "true", "WORKERS": "4",
		"BACKUP_DIR": "/backups", "UPLOAD_NOTE": "/backups", // the second shares the path with a non-path key
		"ADMIN_NAME": "admin", "API_KEY": "/Zm9vYmFy+bGFyZ2U=",
	}
	r := containerRedactor(nil, envSecrets(envList(env), strings.Join(redactEnvKeys(env), ",")), envList(env))
	in := "mkdir /home/node/.flowise debug=true workers=4 backup /backups user=admin administrator key=/Zm9vYmFy+bGFyZ2U="
	want := "mkdir /home/node/.flowise debug=true workers=4 backup *** user=*** administrator key=***"
	if got := r.String(in); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestLogPipe(t *testing.T) {
	var lines []LogLine
	p := newLogPipe(redact.New([]string{"supersecret"}), "inst", true, func(l LogLine) {
		lines = append(lines, LogLine{At: l.At, Stderr: l.Stderr, InstanceID: l.InstanceID, Data: append([]byte(nil), l.Data...)})
	})
	in := "2026-10-26T01:02:03.000000004Z hello super" + "secret\n2026-10-26T01:02:04Z second line\nnot-a-timestamp line\n"
	// byte-by-byte to exercise header buffering
	for i := 0; i < len(in); i++ {
		_, _ = p.Write([]byte{in[i]})
	}
	p.flush()
	if len(lines) != 3 {
		t.Fatalf("lines %+v", lines)
	}
	if string(lines[0].Data) != "hello ***\n" || lines[0].At.Nanosecond() != 4 || !lines[0].Stderr || lines[0].InstanceID != "inst" {
		t.Fatalf("line0 %+v %q", lines[0], lines[0].Data)
	}
	if string(lines[1].Data) != "second line\n" || !lines[1].At.Equal(time.Date(2026, 10, 26, 1, 2, 4, 0, time.UTC)) {
		t.Fatalf("line1 %q", lines[1].Data)
	}
	if string(lines[2].Data) != "not-a-timestamp line\n" {
		t.Fatalf("line2 %q", lines[2].Data)
	}
}

func TestToEvent(t *testing.T) {
	m := events.Message{Action: "health_status: unhealthy", Time: 5, Actor: events.Actor{ID: "c1", Attributes: map[string]string{LabelInstance: "i1"}}}
	ev := toEvent(m)
	if ev == nil || ev.Action != "health_status" || ev.InstanceId != "i1" || ev.ContainerId != "c1" || ev.AtUnix != 5 {
		t.Fatalf("%+v", ev)
	}
	m = events.Message{Action: "die", Actor: events.Actor{ID: "c1", Attributes: map[string]string{LabelInstance: "i1", "exitCode": "137"}}}
	if ev := toEvent(m); ev == nil || ev.ExitCode != 137 {
		t.Fatalf("%+v", ev)
	}
	if toEvent(events.Message{Action: "attach", Actor: events.Actor{Attributes: map[string]string{LabelInstance: "i"}}}) != nil {
		t.Fatal("attach forwarded")
	}
}

func TestCPUMilli(t *testing.T) {
	t0 := time.Unix(100, 0)
	prev := cpuSample{total: 1_000_000_000, at: t0}
	cur := cpuSample{total: 1_500_000_000, at: t0.Add(time.Second)}
	if got := cpuMilli(prev, cur, true); got != 500 {
		t.Fatalf("got %d", got)
	}
	if cpuMilli(prev, cur, false) != 0 || cpuMilli(cur, prev, true) != 0 {
		t.Fatal("expected 0")
	}
}

func TestLogConfig(t *testing.T) {
	for _, tt := range []struct {
		max  int64
		size string
	}{
		{0, "10240k"},        // default 30 MB
		{90 << 20, "30720k"}, // 3 x 30 MB
		{1 << 20, "342k"},    // rounded up
	} {
		c := logConfig(tt.max)
		if c.Type != "json-file" || c.Config["max-size"] != tt.size || c.Config["max-file"] != "3" {
			t.Errorf("logConfig(%d) = %+v", tt.max, c)
		}
	}
}

// The files label names the paths only; the content stays out of Docker metadata.
func TestCreateOptionsFilesLabel(t *testing.T) {
	ip := netip.MustParseAddr("127.0.0.1")
	if l := createOptions(validReq(), ip, "").Config.Labels; l[LabelFiles] != "" {
		t.Fatalf("label without files: %q", l[LabelFiles])
	}
	req := validReq()
	req.Files = []*agentpb.ContainerFile{
		{Path: "/etc/berth-tls/server.crt", Content: []byte("CERT"), Mode: 0o644},
		{Path: "/etc/berth-tls/server.key", Content: []byte("-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7\n-----END PRIVATE KEY-----\n"), Mode: 0o600},
	}
	l := createOptions(req, ip, "").Config.Labels
	if l[LabelFiles] != `["/etc/berth-tls/server.crt","/etc/berth-tls/server.key"]` {
		t.Fatalf("files label %q", l[LabelFiles])
	}
	for _, v := range l {
		if strings.Contains(v, "MIIEvQ") || strings.Contains(v, "CERT") {
			t.Fatalf("file content in a label: %q", v)
		}
	}
}

// A platform proxy's command replaces the image entrypoint (PgBouncer's exits without
// DB_HOST); a plain service keeps its image's.
func TestCreateOptionsExecCommand(t *testing.T) {
	ip := netip.MustParseAddr("127.0.0.1")
	req := validReq()
	req.Command = []string{"sh", "-c", "exec pgbouncer /etc/pgbouncer/pgbouncer.ini"}
	if c := createOptions(req, ip, "").Config; len(c.Entrypoint) != 0 || strings.Join(c.Cmd, " ") != strings.Join(req.Command, " ") {
		t.Fatalf("without exec_command: entrypoint %v cmd %v", c.Entrypoint, c.Cmd)
	}
	req.ExecCommand = true
	c := createOptions(req, ip, "").Config
	if strings.Join(c.Entrypoint, " ") != "sh" || strings.Join(c.Cmd, "|") != "-c|exec pgbouncer /etc/pgbouncer/pgbouncer.ini" {
		t.Fatalf("exec_command: entrypoint %v cmd %v", c.Entrypoint, c.Cmd)
	}
}

func TestDeploymentMetadataLogRedaction(t *testing.T) {
	env := map[string]string{"BERTH_PROJECT_PRODUCTION_URL": "https://app.example.com", "BERTH": "1", "BERTH_ENV": "preview", "BERTH_DEPLOYMENT_ID": "dep_123", "BERTH_GIT_COMMIT_SHA": "commit", "BERTH_CONFIG_TOKEN": "private-token", "BERTH_UNKNOWN": "private-value", "PASSWORD": "commit"}
	r := containerRedactor(nil, envSecrets(envList(env), strings.Join(redactEnvKeys(env), ",")), envList(env))
	if got := r.String("1 preview dep_123 commit private-token private-value https://app.example.com"); got != "1 preview dep_123 *** *** *** https://app.example.com" {
		t.Fatal(got)
	}
}

// The liveness argv is Docker's exec form: words reach the program as given, never a shell.
func TestCreateOptionsHealthcheck(t *testing.T) {
	ip := netip.MustParseAddr("127.0.0.1")
	plain := validReq()
	plain.Labels[LabelHealthcheck] = "1"
	// "0", never absent: an image LABEL berth.healthcheck=1 must not survive Docker's merge.
	if c := createOptions(plain, ip, "").Config; c.Healthcheck != nil || c.Labels[LabelHealthcheck] != "0" {
		t.Fatalf("no command keeps the image's own healthcheck, unlabeled: %+v %v", c.Healthcheck, c.Labels)
	}
	req := validReq()
	req.HealthcheckCommand = []string{"/app/check", "$(id)", "a b"}
	req.HealthcheckIntervalSeconds, req.HealthcheckTimeoutSeconds, req.HealthcheckStartPeriodSeconds = 17, 3, 90
	req.Labels[LabelHealthcheck] = "0" // agent-owned: never taken from the request
	opts := createOptions(req, ip, "")
	hc := opts.Config.Healthcheck
	if opts.Config.Labels[LabelHealthcheck] != "1" {
		t.Fatalf("labels %v", opts.Config.Labels)
	}
	if hc == nil || strings.Join(hc.Test, "|") != "CMD|/app/check|$(id)|a b" {
		t.Fatalf("healthcheck %+v", hc)
	}
	if hc.Interval != 17*time.Second || hc.Timeout != 3*time.Second || hc.Retries != 3 || hc.StartPeriod != 90*time.Second || hc.StartInterval != time.Second {
		t.Fatalf("timing %+v", hc)
	}
	req.HealthcheckIntervalSeconds, req.HealthcheckTimeoutSeconds, req.HealthcheckStartPeriodSeconds = 0, 0, 0
	if hc := createOptions(req, ip, "").Config.Healthcheck; hc.Interval != 10*time.Second || hc.Timeout != 5*time.Second || hc.StartPeriod != 10*time.Second {
		t.Fatalf("defaults %+v", hc)
	}
}

// The engine's own stop (host or daemon shutdown, docker stop) waits what the service asks for,
// not only a StopContainer of the panel.
func TestCreateOptionsStopGrace(t *testing.T) {
	for _, tc := range []struct {
		sent int32
		want int
	}{{0, 10}, {-5, 10}, {1, 1}, {60, 60}, {600, 600}, {86400, 600}} {
		req := validReq()
		req.StopGraceSeconds = tc.sent
		opts := createOptions(req, netip.MustParseAddr("127.0.0.1"), "runsc")
		if got := opts.Config.StopTimeout; got == nil || *got != tc.want {
			t.Errorf("stop_grace_seconds %d: StopTimeout %v, want %d", tc.sent, got, tc.want)
		}
	}
}
