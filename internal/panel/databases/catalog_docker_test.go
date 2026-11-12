//go:build docker

package databases

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/core"
)

// dockerRig starts database members through the Docker API, the way the agent does: secrets go
// in the container and exec environments, never in a command line.
type dockerRig struct {
	t   *testing.T
	cli *client.Client
	net string
	run string
}

func newDockerRig(t *testing.T) *dockerRig {
	t.Helper()
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { cli.Close() })
	r := &dockerRig{t: t, cli: cli, run: strings.ToLower(Password(6))}
	r.net = "berth-test-cat-" + r.run
	if _, err := cli.NetworkCreate(context.Background(), r.net, client.NetworkCreateOptions{Labels: map[string]string{"berth.test": "1"}}); err != nil {
		t.Fatalf("network: %v", err)
	}
	t.Cleanup(func() { _, _ = cli.NetworkRemove(context.Background(), r.net, client.NetworkRemoveOptions{}) })
	return r
}

func (r *dockerRig) pull(ctx context.Context, image string) {
	r.t.Helper()
	if _, err := r.cli.ImageInspect(ctx, image); err == nil {
		return
	}
	resp, err := r.cli.ImagePull(ctx, image, client.ImagePullOptions{})
	if err != nil {
		r.t.Skipf("pull %s: %v", image, err)
	}
	defer resp.Close()
	if err := resp.Wait(ctx); err != nil {
		r.t.Skipf("pull %s: %v", image, err)
	}
}

// start creates and starts a container named name with the volume vol at mount ("": none).
func (r *dockerRig) start(ctx context.Context, name, image, vol, mountPath string, env map[string]string, cmd []string) string {
	r.t.Helper()
	r.pull(ctx, image)
	var envList []string
	for k, v := range env {
		envList = append(envList, k+"="+v)
	}
	cfg := &container.Config{Image: image, Env: envList, Labels: map[string]string{"berth.test": "1"}}
	if len(cmd) > 0 {
		cfg.Entrypoint, cfg.Cmd = cmd[:1], cmd[1:]
	}
	host := &container.HostConfig{NetworkMode: container.NetworkMode(r.net)}
	if vol != "" {
		host.Mounts = []mount.Mount{{Type: mount.TypeVolume, Source: vol, Target: mountPath}}
	}
	created, err := r.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name, Config: cfg, HostConfig: host,
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{r.net: {Aliases: []string{name}}}}})
	if err != nil {
		r.t.Fatalf("create %s: %v", name, err)
	}
	r.t.Cleanup(func() {
		_, _ = r.cli.ContainerRemove(context.Background(), created.ID, client.ContainerRemoveOptions{Force: true})
		if vol != "" {
			_, _ = r.cli.VolumeRemove(context.Background(), vol, client.VolumeRemoveOptions{Force: true})
		}
	})
	if _, err := r.cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		r.t.Fatalf("start %s: %v", name, err)
	}
	return created.ID
}

// exec runs argv in the container with env; it returns stdout and whether it exited 0.
func (r *dockerRig) exec(ctx context.Context, id string, env map[string]string, argv ...string) (string, bool) {
	var envList []string
	for k, v := range env {
		envList = append(envList, k+"="+v)
	}
	ex, err := r.cli.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: argv, Env: envList, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return err.Error(), false
	}
	att, err := r.cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return err.Error(), false
	}
	defer att.Close()
	var out, errOut bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &errOut, att.Reader)
	st, err := r.cli.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
	return strings.TrimSpace(out.String() + errOut.String()), err == nil && st.ExitCode == 0
}

func (r *dockerRig) logs(id string) string {
	rc, err := r.cli.ContainerLogs(context.Background(), id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "40"})
	if err != nil {
		return err.Error()
	}
	defer rc.Close()
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, io.LimitReader(rc, 1<<20))
	return out.String()
}

func (r *dockerRig) waitFor(ctx context.Context, id string, ok func() (bool, string)) {
	r.t.Helper()
	last := ""
	for ctx.Err() == nil {
		var done bool
		if done, last = ok(); done {
			return
		}
		time.Sleep(time.Second)
	}
	r.t.Fatalf("%s not ready (last: %s):\n%s", id, last, r.logs(id))
}

// memberEnv is what deploy.startMember gives a member (service variables, member variables,
// the version's PGDATA and a fresh start token).
func memberEnv(svc *core.Service, creds Credentials, member int, role core.DBRole, primaryHost, memberHost string) map[string]string {
	env := ServiceVariables(svc.Source.DatabaseKind, creds)
	for k, v := range MemberEnv("db", member, role, 0, false) {
		env[k] = v
	}
	env[EnvPrimaryHost], env[EnvMemberHost] = primaryHost, memberHost
	data, _ := MemberDataEnv(svc, "")
	for k, v := range data {
		env[k] = v
	}
	env[EnvStartToken] = Password(16) // every member start (deploy.startMember)
	return env
}

// TestDockerCatalogVersions boots every catalog image with the member script Berth runs on a
// fresh named volume at the version's mount, as a primary, and checks the engine answers with
// the expected major; for PostgreSQL, Redis and Valkey it also starts a replica that copies the
// primary with the script (pg_basebackup, replicaof). MySQL and MongoDB replicas are driven by
// the agent (CLONE, replica set), whose statements exist in both catalog majors.
// BERTH_TEST_DB_CATALOG=1 enables it (it pulls every image).
func TestDockerCatalogVersions(t *testing.T) {
	if os.Getenv("BERTH_TEST_DB_CATALOG") == "" {
		t.Skip("set BERTH_TEST_DB_CATALOG=1 to boot every catalog image")
	}
	r := newDockerRig(t)
	for _, k := range Kinds() {
		if k.Name == "libsql" {
			continue // one version, unchanged, covered by the libSQL tests
		}
		for _, v := range Versions(k.Name) {
			t.Run(k.Name+"-"+v.ID, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()
				r.t = t
				r.pull(ctx, v.Image)
				svc := &core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: k.Name, DatabaseVersion: v.ID}}
				creds := Generate(k.Name)
				name := func(m int) string {
					return fmt.Sprintf("berth-test-cat-%s-%s-%s-m%d", r.run, k.Name, strings.ReplaceAll(v.ID, ".", ""), m)
				}
				start := func(m int, role core.DBRole) string {
					return r.start(ctx, name(m), v.Image, name(m), v.Mount, memberEnv(svc, creds, m, role, name(0), name(m)), MemberCommandFor(svc))
				}
				primary := start(0, core.DBPrimary)
				r.waitFor(ctx, primary, func() (bool, string) { return r.engineVersion(ctx, k.Name, primary, creds, v) })
				switch k.Name {
				case "postgres", "redis":
					replica := start(1, core.DBReplica)
					r.waitFor(ctx, replica, func() (bool, string) { return r.isReplica(ctx, k.Name, replica, creds) })
				}
			})
		}
	}
}

// TestDockerPromotedPostgresPrimarySurvivesARestart is the kill-the-promoted-primary case: a
// replica promoted in place keeps BERTH_ROLE=replica in its container; when Docker restarts
// that container (an OOM kill), the member script must refuse instead of turning the live
// primary into a standby or emptying it, and a start the panel asks for as a primary must find
// every write. BERTH_TEST_DB_CATALOG=1 enables it.
func TestDockerPromotedPostgresPrimarySurvivesARestart(t *testing.T) {
	if os.Getenv("BERTH_TEST_DB_CATALOG") == "" {
		t.Skip("set BERTH_TEST_DB_CATALOG=1")
	}
	for _, version := range []string{"17", "18"} {
		t.Run(version, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			r := newDockerRig(t)
			v, _ := LookupVersion("postgres", version)
			r.pull(ctx, v.Image)
			svc := &core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", DatabaseVersion: v.ID}}
			creds := Generate("postgres")
			n0, n1 := "berth-test-pro-"+r.run+"-m0", "berth-test-pro-"+r.run+"-m1"
			pw := map[string]string{"PGPASSWORD": creds.Password}
			psql := func(id, sql string) (string, bool) {
				return r.exec(ctx, id, pw, "psql", "-h", "127.0.0.1", "-U", creds.User, "-d", creds.Database, "-tAc", sql)
			}
			p := r.start(ctx, n0, v.Image, n0, v.Mount, memberEnv(svc, creds, 0, core.DBPrimary, n0, n0), MemberCommandFor(svc))
			r.waitFor(ctx, p, func() (bool, string) { out, ok := psql(p, "SELECT 1"); return ok && out == "1", out })
			replicaEnv := memberEnv(svc, creds, 1, core.DBReplica, n0, n1)
			replicaEnv[EnvReseed] = "1" // the worst case: the container also says "copy again"
			m1 := r.start(ctx, n1, v.Image, n1, v.Mount, replicaEnv, MemberCommandFor(svc))
			r.waitFor(ctx, m1, func() (bool, string) { out, ok := psql(m1, "SELECT pg_is_in_recovery()"); return ok && out == "t", out })
			if out, ok := psql(m1, "SELECT pg_promote()"); !ok || out != "t" {
				t.Fatalf("promote: %s", out)
			}
			r.waitFor(ctx, m1, func() (bool, string) { out, ok := psql(m1, "SELECT pg_is_in_recovery()"); return ok && out == "f", out })
			if out, ok := psql(m1, "CREATE TABLE kept(x int); INSERT INTO kept VALUES (42); CHECKPOINT"); !ok {
				t.Fatalf("write: %s", out)
			}
			// Docker restarts the same container: same environment, same start token.
			if _, err := r.cli.ContainerKill(ctx, m1, client.ContainerKillOptions{Signal: "KILL"}); err != nil {
				t.Fatal(err)
			}
			if res := r.cli.ContainerWait(ctx, m1, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning}); res.Error != nil {
				select {
				case <-res.Result:
				case err := <-res.Error:
					t.Fatal(err)
				}
			}
			if _, err := r.cli.ContainerStart(ctx, m1, client.ContainerStartOptions{}); err != nil {
				t.Fatal(err)
			}
			r.waitFor(ctx, m1, func() (bool, string) {
				ins, err := r.cli.ContainerInspect(ctx, m1, client.ContainerInspectOptions{})
				if err != nil || ins.Container.State.Running {
					return false, "running"
				}
				return ins.Container.State.ExitCode != 0 && strings.Contains(r.logs(m1), "berth: refusing to start as a replica"), r.logs(m1)
			})
			if strings.Contains(r.logs(m1), "discarding this replica's data") && strings.Count(r.logs(m1), "discarding") > 1 {
				t.Fatal("the restart wiped the promoted primary")
			}
			_, _ = r.cli.ContainerRemove(ctx, m1, client.ContainerRemoveOptions{Force: true})
			// The panel's next start of that member as the primary finds the write.
			again := r.start(ctx, n1+"-p", v.Image, n1, v.Mount, memberEnv(svc, creds, 1, core.DBPrimary, n1, n1), MemberCommandFor(svc))
			r.waitFor(ctx, again, func() (bool, string) {
				out, ok := psql(again, "SELECT x FROM kept")
				return ok && out == "42", out
			})
		})
	}
}

// restartSame is Docker's on-failure restart: the same container, environment and token.
func (r *dockerRig) restartSame(ctx context.Context, id string) {
	r.t.Helper()
	if _, err := r.cli.ContainerKill(ctx, id, client.ContainerKillOptions{Signal: "KILL"}); err != nil {
		r.t.Fatal(err)
	}
	res := r.cli.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case <-res.Result:
	case err := <-res.Error:
		r.t.Fatal(err)
	}
	if _, err := r.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		r.t.Fatal(err)
	}
}

// TestDockerReseedIsOneShot: a MySQL or Redis replica started with BERTH_RESEED=1 that holds
// data written since (it may have been promoted in place) keeps it when Docker restarts its
// container. BERTH_TEST_DB_CATALOG=1 enables it.
func TestDockerReseedIsOneShot(t *testing.T) {
	if os.Getenv("BERTH_TEST_DB_CATALOG") == "" {
		t.Skip("set BERTH_TEST_DB_CATALOG=1")
	}
	t.Run("redis", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		r := newDockerRig(t)
		for _, id := range []string{"7", "valkey-9"} {
			v, _ := LookupVersion("redis", id)
			r.pull(ctx, v.Image)
			svc := &core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", DatabaseVersion: v.ID}}
			creds := Generate("redis")
			n0, n1 := "berth-test-rs-"+r.run+"-"+v.Engine+"-m0", "berth-test-rs-"+r.run+"-"+v.Engine+"-m1"
			auth := map[string]string{"REDISCLI_AUTH": creds.Password}
			cli := func(id string, args ...string) string {
				out, _ := r.exec(ctx, id, auth, append([]string{"redis-cli", "--no-auth-warning"}, args...)...)
				return out
			}
			p := r.start(ctx, n0, v.Image, n0, v.Mount, memberEnv(svc, creds, 0, core.DBPrimary, n0, n0), MemberCommandFor(svc))
			r.waitFor(ctx, p, func() (bool, string) { out := cli(p, "PING"); return out == "PONG", out })
			env := memberEnv(svc, creds, 1, core.DBReplica, n0, n1)
			env[EnvReseed] = "1"
			m1 := r.start(ctx, n1, v.Image, n1, v.Mount, env, MemberCommandFor(svc))
			cli(p, "SET", "k", "from-primary")
			r.waitFor(ctx, m1, func() (bool, string) { out := cli(m1, "GET", "k"); return out == "from-primary", out })
			// The primary goes away and the replica is promoted in place, then takes a write.
			_, _ = r.cli.ContainerRemove(ctx, p, client.ContainerRemoveOptions{Force: true})
			cli(m1, "REPLICAOF", "NO", "ONE")
			if out := cli(m1, "SET", "k2", "after-promotion"); out != "OK" {
				t.Fatalf("write: %s", out)
			}
			time.Sleep(2 * time.Second) // appendfsync everysec: a KILL right away may lose the last second
			r.restartSame(ctx, m1)
			r.waitFor(ctx, m1, func() (bool, string) {
				out := cli(m1, "GET", "k2") + "/" + cli(m1, "GET", "k")
				return out == "after-promotion/from-primary", out
			})
			if !strings.Contains(r.logs(m1), "keeping the data") {
				t.Fatalf("%s: no one-shot notice:\n%s", v.Label, r.logs(m1))
			}
		}
	})
	t.Run("mysql", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()
		r := newDockerRig(t)
		v, _ := LookupVersion("mysql", "8.4")
		r.pull(ctx, v.Image)
		svc := &core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "mysql", DatabaseVersion: v.ID}}
		creds := Generate("mysql")
		n1 := "berth-test-my-" + r.run + "-m1"
		env := memberEnv(svc, creds, 1, core.DBReplica, n1, n1)
		env[EnvReseed] = "1"
		m1 := r.start(ctx, n1, v.Image, n1, v.Mount, env, MemberCommandFor(svc))
		pw := map[string]string{"MYSQL_PWD": creds.RootPassword}
		sql := func(q string) (string, bool) {
			return r.exec(ctx, m1, pw, "mysql", "-h127.0.0.1", "-uroot", "-NBe", q)
		}
		r.waitFor(ctx, m1, func() (bool, string) { out, ok := sql("SELECT 1"); return ok && out == "1", out })
		if out, ok := sql("SET GLOBAL super_read_only=OFF; SET GLOBAL read_only=OFF; CREATE TABLE app.kept (x int); INSERT INTO app.kept VALUES (42)"); !ok {
			t.Fatalf("write: %s", out)
		}
		r.waitFor(ctx, m1, func() (bool, string) {
			out, ok := r.exec(ctx, m1, nil, "cat", "/var/lib/mysql/berth-start-token")
			return ok && out == env[EnvStartToken], out
		})
		r.restartSame(ctx, m1)
		r.waitFor(ctx, m1, func() (bool, string) { out, ok := sql("SELECT x FROM app.kept"); return ok && out == "42", out })
		if !strings.Contains(r.logs(m1), "keeping the data") {
			t.Fatalf("no one-shot notice:\n%s", r.logs(m1))
		}
	})
}

func (r *dockerRig) engineVersion(ctx context.Context, kind, id string, c Credentials, v Version) (bool, string) {
	want := strings.TrimPrefix(v.ID, "valkey-")
	var out string
	var ok bool
	switch kind {
	case "postgres":
		out, ok = r.exec(ctx, id, map[string]string{"PGPASSWORD": c.Password}, "psql", "-h", "127.0.0.1", "-U", c.User, "-d", c.Database, "-tAc", "SHOW server_version")
	case "mysql":
		out, ok = r.exec(ctx, id, map[string]string{"MYSQL_PWD": c.RootPassword}, "mysql", "-h127.0.0.1", "-uroot", "-NBe", "SELECT VERSION()")
	case "redis":
		out, ok = r.exec(ctx, id, map[string]string{"REDISCLI_AUTH": c.Password}, "redis-cli", "--no-auth-warning", "INFO", "server")
		field := "redis_version:"
		if v.Engine == "valkey" {
			field = "valkey_version:"
		}
		if !ok || !strings.Contains(out, field+want) {
			return false, out
		}
		// The forwarder probe user works on every version.
		role, _ := r.exec(ctx, id, map[string]string{"REDISCLI_AUTH": core.RedisProbePassword(c.Password)}, "redis-cli", "--no-auth-warning", "--user", core.RedisProbeUser, "ROLE")
		return strings.HasPrefix(role, "master"), out + role
	case "mongodb":
		// mongosh reads the password from the environment-supplied script, not argv.
		out, ok = r.exec(ctx, id, map[string]string{"BERTH_U": c.User, "BERTH_P": c.Password}, "mongosh", "--quiet", "--nodb", "--eval",
			`const m = new Mongo("mongodb://127.0.0.1:27017"); m.getDB("admin").auth(process.env.BERTH_U, process.env.BERTH_P); print(m.getDB("admin").version())`)
	}
	return ok && strings.HasPrefix(strings.TrimSpace(out), want), out
}

func (r *dockerRig) isReplica(ctx context.Context, kind, id string, c Credentials) (bool, string) {
	switch kind {
	case "postgres":
		out, ok := r.exec(ctx, id, map[string]string{"PGPASSWORD": c.Password}, "psql", "-h", "127.0.0.1", "-U", c.User, "-d", c.Database, "-tAc", "SELECT pg_is_in_recovery()")
		return ok && out == "t", out
	case "redis":
		out, ok := r.exec(ctx, id, map[string]string{"REDISCLI_AUTH": c.Password}, "redis-cli", "--no-auth-warning", "INFO", "replication")
		return ok && strings.Contains(out, "role:slave") && strings.Contains(out, "master_link_status:up"), out
	}
	return false, ""
}
