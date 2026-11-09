//go:build docker

package databases

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func dockerCmd(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// The real member script in a real Redis (BERTH_TEST_REDIS_IMAGE, e.g. an already-cached
// redis:7): the config with the probe user loads, the probe user authenticates with the derived
// password and runs ROLE, and is denied anything else.
func TestDockerRedisMemberProbeUser(t *testing.T) {
	image := os.Getenv("BERTH_TEST_REDIS_IMAGE")
	if image == "" {
		t.Skip("set BERTH_TEST_REDIS_IMAGE to an already-cached redis image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const pw = "member-admin-pw"
	name := "berth-test-redis-probe-" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
	if out, err := dockerCmd(ctx, "run", "-d", "--name", name, "--label", "berth.test=1",
		"-e", "REDIS_PASSWORD="+pw, "-e", "BERTH_ROLE=primary", "-e", "BERTH_MEMBER_HOST=m0",
		"--entrypoint", "sh", image, "-c", redisMemberScript); err != nil {
		t.Fatalf("run: %v %s", err, out)
	}
	defer func() { _, _ = dockerCmd(context.Background(), "rm", "-f", name) }()
	cli := func(user, pass string, args ...string) string {
		out, _ := dockerCmd(ctx, append([]string{"exec", "-e", "REDISCLI_AUTH=" + pass, name, "redis-cli", "--no-auth-warning", "--user", user}, args...)...)
		return out
	}
	deadline := time.Now().Add(20 * time.Second)
	for cli("default", pw, "PING") != "PONG" {
		if time.Now().After(deadline) {
			logs, _ := dockerCmd(ctx, "logs", name)
			t.Fatalf("redis did not start:\n%s", logs)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if got := cli(core.RedisProbeUser, core.RedisProbePassword(pw), "ROLE"); !strings.HasPrefix(got, "master") {
		t.Fatalf("ROLE as the probe user: %q", got)
	}
	if got := cli(core.RedisProbeUser, core.RedisProbePassword(pw), "GET", "k"); !strings.Contains(got, "NOPERM") {
		t.Fatalf("GET as the probe user: %q", got)
	}
	if got := cli(core.RedisProbeUser, "wrong", "ROLE"); !strings.Contains(got, "WRONGPASS") {
		t.Fatalf("wrong password: %q", got)
	}
	if conf, _ := dockerCmd(ctx, "exec", name, "cat", "/data/berth-redis.conf"); strings.Contains(conf, core.RedisProbePassword(pw)) {
		t.Fatal("plaintext probe password in the member config")
	}
}

// haproxy -c accepts the Redis proxy configuration (BERTH_TEST_HAPROXY_IMAGE, e.g. HAProxyImage).
func TestDockerRedisProxyConfigValid(t *testing.T) {
	image := os.Getenv("BERTH_TEST_HAPROXY_IMAGE")
	if image == "" {
		t.Skip("set BERTH_TEST_HAPROXY_IMAGE to the proxy image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, role := range []string{""} {
		script := strings.Replace(haproxyRedisScript, "exec haproxy -W -db -f $cfg", "exec haproxy -c -f $cfg", 1)
		out, err := dockerCmd(ctx, "run", "--rm", "--label", "berth.test=1", "-e", "BERTH_SLUG=rd", "-e", "BERTH_MAX_ORDINAL=5",
			"-e", "REDIS_PASSWORD=pw", "--entrypoint", "sh", image, "-c", script)
		// The only warnings allowed are the missing idle timeouts, which are deliberate.
		valid := strings.Contains(out, "Configuration file is valid") || strings.Contains(out, "Warnings were found")
		if err != nil || !valid {
			t.Fatalf("role %q: haproxy -c: %v\n%s", role, err, out)
		}
		if strings.Contains(out, "ALERT") || strings.Count(out, "[WARNING]") != strings.Count(out, "missing timeouts") {
			t.Fatalf("role %q: %s", role, out)
		}
		t.Logf("role %q: %s", role, out)
	}
}
