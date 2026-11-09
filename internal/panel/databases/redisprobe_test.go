package databases

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func renderRedisMemberConfig(t *testing.T, password string) string {
	t.Helper()
	cfg := t.TempDir() + "/berth-redis.conf"
	script := strings.Replace(redisMemberScript, "cfg=/data/berth-redis.conf", "cfg="+cfg, 1)
	script = script[:strings.Index(script, "chown ")] + `cat "$cfg"`
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "BERTH_ROLE=primary", "REDIS_PASSWORD=" + password, "BERTH_MEMBER_HOST=m0"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// The member config carries the forwarder probe user with the hash the panel and the agents
// derive (sha256sum in the container == core.RedisProbePasswordHash), never the probe password.
func TestRedisMemberProbeUser(t *testing.T) {
	for _, pw := range []string{"secret", `p%s"w'\x $(id)`} {
		out := renderRedisMemberConfig(t, pw)
		want := "user berth-probe on #" + core.RedisProbePasswordHash(pw) + " " + core.RedisProbeRules + "\n"
		if !strings.Contains(out, want) {
			t.Fatalf("config lacks %q:\n%s", want, out)
		}
		if strings.Contains(out, core.RedisProbePassword(pw)) {
			t.Fatal("plaintext probe password in the config")
		}
	}
}

func renderRedisProxyConfig(t *testing.T) (string, error) {
	t.Helper()
	cfg := t.TempDir() + "/haproxy.cfg"
	script := strings.Replace(haproxyRedisScript, "cfg=/tmp/haproxy.cfg", "cfg="+cfg, 1)
	script = strings.Replace(script, "exec haproxy -W -db -f $cfg", "cat $cfg", 1)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"BERTH_SLUG=rd", "BERTH_MAX_ORDINAL=2", "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	return string(out), err
}

// No idle timeouts (idle subscribers stay), keepalive on both legs instead.
func TestRedisProxyKeepaliveNoIdleTimeout(t *testing.T) {
	out, err := renderRedisProxyConfig(t)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "timeout client") || strings.Contains(out, "timeout server") {
		t.Fatalf("idle timeout left:\n%s", out)
	}
	for _, want := range []string{"option clitcpka", "option srvtcpka", "clitcpka-idle 30s", "clitcpka-intvl 10s", "clitcpka-cnt 3", "srvtcpka-idle 30s", "srvtcpka-intvl 10s", "srvtcpka-cnt 3"} {
		if !strings.Contains(out, "\t"+want+"\n") {
			t.Errorf("config lacks %q", want)
		}
	}
	if first := strings.SplitN(out, "\n", 2)[0]; first != ProxyConfigVersion("redis") {
		t.Fatalf("version %q", first)
	}
}
