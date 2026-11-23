package pitr

import (
	"context"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
)

// fakeEngine answers ContainerInspect for one container and delegates exec to a localExec.
type fakeEngine struct {
	*localExec
	insp container.InspectResponse
}

func (f *fakeEngine) ContainerInspect(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if id != "db1" {
		return client.ContainerInspectResult{}, context_notFound
	}
	return client.ContainerInspectResult{Container: f.insp}, nil
}

type notFoundErr struct{}

func (notFoundErr) Error() string { return "no such container" }

var context_notFound = notFoundErr{}

func inspect(running bool, labels map[string]string, host string, port int) container.InspectResponse {
	p, _ := network.PortFrom(5432, network.TCP)
	ports := network.PortMap{}
	if port != 0 {
		ports[p] = []network.PortBinding{{HostIP: netip.MustParseAddr(host), HostPort: strconv.Itoa(port)}}
	}
	return container.InspectResponse{
		Config:          &container.Config{Labels: labels, Env: []string{"PGDATA=/var/lib/postgresql/data"}},
		State:           &container.State{Running: running},
		NetworkSettings: &container.NetworkSettings{Ports: ports},
	}
}

func testRunner(eng *fakeEngine, objs Objects) *Runner {
	r := NewRunner(eng, nil, netguard.Policy{}, nil)
	r.objects = func(context.Context, *agentpb.S3Target) (Objects, error) { return objs, nil }
	return r
}

func TestBackendAddr(t *testing.T) {
	for _, tc := range []struct {
		name string
		host string
		port int
		want string
		ok   bool
	}{
		{"loopback binding", "127.0.0.1", 49153, "127.0.0.1:49153", true},
		{"mesh binding", "100.64.0.7", 40000, "100.64.0.7:40000", true},
		{"open to the world is skipped", "0.0.0.0", 5432, "", false},
		{"no binding", "127.0.0.1", 0, "", false},
	} {
		got, ok := backendAddr(inspect(true, nil, tc.host, tc.port))
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: backendAddr = %q, %v", tc.name, got, ok)
		}
	}
}

func TestValidPrefix(t *testing.T) {
	for p, ok := range map[string]bool{
		"org/svc/env/pitr/":    true,
		"pre/fix/org/svc/e/p/": true,
		"":                     false,
		"no-trailing-slash":    false,
		"../x/":                false,
		"a//b/":                false,
		"/abs/":                false,
		"a b/":                 false,
	} {
		if err := validPrefix(p); (err == nil) != ok {
			t.Errorf("validPrefix(%q) = %v", p, err)
		}
	}
}

func TestRunnerRefusesWhatIsNotAManagedRunningDatabase(t *testing.T) {
	ctx := context.Background()
	creds := map[string]string{"PGUSER": "app", "PGPASSWORD": "pw-secret-1"}
	target := &agentpb.S3Target{Endpoint: "https://s3.example.com", Bucket: "b", AccessKey: "a", SecretKey: "s3-secret-key"}
	ensure := &agentpb.PitrArchive{Op: "ensure", ContainerId: "db1", DbEnv: creds, Target: target, Prefix: "o/s/e/pitr/"}
	for name, insp := range map[string]container.InspectResponse{
		"unmanaged": inspect(true, map[string]string{}, "127.0.0.1", 1),
		"stopped":   inspect(false, map[string]string{"berth.instance": "i"}, "127.0.0.1", 1),
		"no port":   inspect(true, map[string]string{"berth.instance": "i"}, "127.0.0.1", 0),
	} {
		r := testRunner(&fakeEngine{localExec: &localExec{t: t}, insp: insp}, newMemObjects())
		if _, err := r.Archive(ctx, ensure); err == nil {
			t.Errorf("%s: ensure was accepted", name)
		}
		if _, err := r.BaseBackup(ctx, &agentpb.PitrBaseBackup{ContainerId: "db1", DbEnv: creds, Target: target, ObjectKey: "o/s/e/pitr/base/x/base.tar.gz", MetaKey: "o/s/e/pitr/base/x/meta.json"}); err == nil && name != "no port" {
			t.Errorf("%s: base backup was accepted", name)
		}
	}
	managed := inspect(true, map[string]string{"berth.instance": "i"}, "127.0.0.1", 1)
	r := testRunner(&fakeEngine{localExec: &localExec{t: t}, insp: managed}, newMemObjects())
	bad := []*agentpb.PitrArchive{
		{Op: "ensure", ContainerId: "other", DbEnv: creds, Target: target, Prefix: "o/s/e/pitr/"},      // unknown container
		{Op: "ensure", ContainerId: "db1", DbEnv: creds, Target: target, Prefix: "../escape/"},         // key traversal
		{Op: "ensure", ContainerId: "db1", DbEnv: map[string]string{}, Target: target, Prefix: "o/s/"}, // no credentials
		{Op: "frobnicate", ContainerId: "db1", DbEnv: creds, Target: target, Prefix: "o/s/e/pitr/"},    // unknown operation
		{Op: "ensure", DbEnv: creds, Target: target, Prefix: "o/s/e/pitr/"},                            // no container
	}
	for i, req := range bad {
		if _, err := r.Archive(ctx, req); err == nil {
			t.Errorf("bad request %d was accepted", i)
		}
	}
	if st, err := r.Archive(ctx, &agentpb.PitrArchive{Op: "status", ContainerId: "db1"}); err != nil || st.GetState() != StateStopped {
		t.Errorf("status of an unknown archiver = %v, %v", st, err)
	}
	// The restore finish only accepts the strict forms.
	for _, fin := range []*agentpb.PitrRestoreFinish{
		{Op: "finish", ContainerId: "db1", DbEnv: map[string]string{"PGUSER": "a;drop", "PGPASSWORD": "Abcdefgh1234"}},
		{Op: "finish", ContainerId: "db1", DbEnv: map[string]string{"PGUSER": "app", "PGPASSWORD": "pw'; DROP TABLE x; --"}},
		{Op: "status", ContainerId: "db1", DbEnv: map[string]string{"PGUSER": "ap p"}},
	} {
		if _, err := r.RestoreFinish(ctx, fin); err == nil {
			t.Errorf("finish %+v was accepted", fin.GetDbEnv())
		}
	}
	if _, err := r.RestorePrepare(ctx, &agentpb.PitrRestorePrepare{Volume: "v", Target: target, BaseKey: "k", TargetTime: "now; rm -rf /"}); err == nil {
		t.Error("a restore without a volume runner was accepted")
	}
}

func TestRestoreSpecValidation(t *testing.T) {
	ok := RestoreSpec{BaseKey: "k", Target: "2026-11-24 12:34:56.123456+00"}
	if err := ok.validate(); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*RestoreSpec){
		"local zone":      func(s *RestoreSpec) { s.Target = "2026-11-24 12:34:56+09" },
		"injection":       func(s *RestoreSpec) { s.Target = "2026-11-24 12:34:56+00'; DROP" },
		"no time zone":    func(s *RestoreSpec) { s.Target = "2026-11-24 12:34:56" },
		"newline":         func(s *RestoreSpec) { s.Target = "2026-11-24 12:34:56+00\n-c fsync=off" },
		"dotdot subdir":   func(s *RestoreSpec) { s.Subdir = "18/../.." },
		"absolute subdir": func(s *RestoreSpec) { s.Subdir = "/etc" },
		"no base":         func(s *RestoreSpec) { s.BaseKey = "" },
	} {
		s := ok
		mod(&s)
		if s.validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := (RestoreSpec{BaseKey: "k", Target: ok.Target, Subdir: "18/docker"}).validate(); err != nil {
		t.Errorf("PostgreSQL 18 data directory refused: %v", err)
	}
}

// TestRunnerEnsureIsIdempotent runs the archiver through the runner on a real cluster: the
// same settings keep the archiver, a rotated storage key replaces it, stop with drop_slot
// frees the primary of the slot, and no secret ever shows in a status or an error.
func TestRunnerEnsureIsIdempotent(t *testing.T) {
	p := newLocalPG(t)
	p.start()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := p.connect(ctx)
	eng := &fakeEngine{localExec: &localExec{t: t, port: p.port}, insp: inspect(true, map[string]string{"berth.instance": "i"}, "127.0.0.1", p.port)}
	objs := newMemObjects()
	r := testRunner(eng, objs)
	defer r.Close()
	target := &agentpb.S3Target{Endpoint: "https://s3.example.com", Bucket: "b", AccessKey: "a", SecretKey: "s3-secret-key-1"}
	req := &agentpb.PitrArchive{Op: "ensure", ContainerId: "db1", DbEnv: map[string]string{"PGUSER": p.user, "PGPASSWORD": p.pass, "PGDATABASE": "postgres"},
		Target: target, Prefix: "o/s/e/pitr/", PartialIntervalSeconds: 1}
	st, err := r.Archive(ctx, req)
	if err != nil || !st.GetRunning() {
		t.Fatalf("ensure = %v, %v", st, err)
	}
	first := r.archivers["db1"].a
	waitFor(t, "streaming", 20*time.Second, func() bool {
		s, _ := r.Archive(ctx, &agentpb.PitrArchive{Op: "status", ContainerId: "db1"})
		return s.GetState() == StateStreaming && s.GetArchivedLsn() != "" && s.GetRecoverableUntilUnix() > 0
	})
	if _, err := r.Archive(ctx, req); err != nil || r.archivers["db1"].a != first {
		t.Fatal("an unchanged ensure replaced the archiver")
	}
	rotated := &agentpb.PitrArchive{Op: "ensure", ContainerId: "db1", DbEnv: req.DbEnv, Prefix: req.Prefix, PartialIntervalSeconds: 1,
		Target: &agentpb.S3Target{Endpoint: "https://s3.example.com", Bucket: "b", AccessKey: "a", SecretKey: "s3-secret-key-2"}}
	if _, err := r.Archive(ctx, rotated); err != nil || r.archivers["db1"].a == first || first.Alive() {
		t.Fatal("a rotated storage key did not replace the archiver")
	}
	s, _ := r.Archive(ctx, &agentpb.PitrArchive{Op: "status", ContainerId: "db1"})
	if s.GetMaxSlotWalKeepSizeMb() != 512 && s.GetState() == StateStreaming {
		t.Fatalf("keep size = %d", s.GetMaxSlotWalKeepSizeMb())
	}
	for _, v := range []string{p.pass, "s3-secret-key-1"} {
		if strings.Contains(s.String(), v) {
			t.Fatalf("status carries a secret: %s", s)
		}
	}
	// Disabling: the archiver stops and the slot goes, so the primary stops holding WAL.
	if _, err := r.Archive(ctx, &agentpb.PitrArchive{Op: "stop", ContainerId: "db1", DbEnv: req.DbEnv, Target: target, Prefix: req.Prefix, DropSlot: true}); err != nil {
		t.Fatal(err)
	}
	if rows := p.exec(c, "SELECT 1 FROM pg_replication_slots WHERE slot_name = '"+SlotName+"'"); len(rows) != 0 {
		t.Fatal("the slot survived a stop with drop_slot")
	}
	if s, _ := r.Archive(ctx, &agentpb.PitrArchive{Op: "status", ContainerId: "db1"}); s.GetState() != StateStopped {
		t.Fatalf("state after stop = %s", s.GetState())
	}
}
