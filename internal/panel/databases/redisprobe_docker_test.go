//go:build docker

package databases

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/core"
)

// The real member script in a real Redis (BERTH_TEST_REDIS_IMAGE, e.g. an already-cached
// redis:7): the config with the probe user loads, the probe user authenticates with the derived
// password and runs ROLE, and is denied anything else. Passwords go in the container and exec
// environments through the Docker API, never in a command line.
func TestDockerRedisMemberProbeUser(t *testing.T) {
	image := os.Getenv("BERTH_TEST_REDIS_IMAGE")
	if image == "" {
		t.Skip("set BERTH_TEST_REDIS_IMAGE to an already-cached redis image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	r := newDockerRig(t)
	const pw = "member-admin-pw"
	name := "berth-test-redis-probe-" + r.run
	id := r.start(ctx, name, image, "", "", map[string]string{"REDIS_PASSWORD": pw, "BERTH_ROLE": "primary", "BERTH_MEMBER_HOST": "m0"},
		[]string{"sh", "-c", redisMemberScript})
	cli := func(user, pass string, args ...string) string {
		out, _ := r.exec(ctx, id, map[string]string{"REDISCLI_AUTH": pass}, append([]string{"redis-cli", "--no-auth-warning", "--user", user}, args...)...)
		return out
	}
	r.waitFor(ctx, id, func() (bool, string) { out := cli("default", pw, "PING"); return out == "PONG", out })
	if got := cli(core.RedisProbeUser, core.RedisProbePassword(pw), "ROLE"); !strings.HasPrefix(got, "master") {
		t.Fatalf("ROLE as the probe user: %q", got)
	}
	if got := cli(core.RedisProbeUser, core.RedisProbePassword(pw), "GET", "k"); !strings.Contains(got, "NOPERM") {
		t.Fatalf("GET as the probe user: %q", got)
	}
	if got := cli(core.RedisProbeUser, "wrong", "ROLE"); !strings.Contains(got, "WRONGPASS") {
		t.Fatalf("wrong password: %q", got)
	}
	if conf, _ := r.exec(ctx, id, nil, "cat", "/data/berth-redis.conf"); strings.Contains(conf, core.RedisProbePassword(pw)) {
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
	r := newDockerRig(t)
	script := strings.Replace(haproxyRedisScript, "exec haproxy -W -db -f $cfg", "exec haproxy -c -f $cfg", 1)
	id := r.start(ctx, "berth-test-haproxy-"+r.run, image, "", "", map[string]string{"BERTH_SLUG": "rd", "BERTH_MAX_ORDINAL": "5", "REDIS_PASSWORD": "pw"},
		[]string{"sh", "-c", script})
	res := r.cli.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	var code int64
	select {
	case w := <-res.Result:
		code = w.StatusCode
	case err := <-res.Error:
		t.Fatal(err)
	}
	out := r.logs(id)
	// The only warnings allowed are the missing idle timeouts, which are deliberate.
	valid := strings.Contains(out, "Configuration file is valid") || strings.Contains(out, "Warnings were found")
	if code != 0 || !valid {
		t.Fatalf("haproxy -c: exit %d\n%s", code, out)
	}
	if strings.Contains(out, "ALERT") || strings.Count(out, "[WARNING]") != strings.Count(out, "missing timeouts") {
		t.Fatal(out)
	}
	t.Logf("%s", out)
}
