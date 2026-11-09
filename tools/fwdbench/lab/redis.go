package lab

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

const (
	// RedisImage is the member and benchmark image.
	RedisImage = "redis:7"
	// HAProxyImage is databases.HAProxyImage (the old Redis proxy and envproxy image).
	HAProxyImage = "haproxy:3.4.7-alpine@sha256:2caaf8b1a1ef67f3f1ea9b721f2821675d3ba4500fb518e23884fecb93e8dbaa"
	// ProbeUser is the ACL user the forwarder's probes log in as.
	ProbeUser = "berth-probe"
)

// RedisProxyScript is internal/panel/databases/cluster.go haproxyRedisTemplate as of main before
// the agent forwarder (the per-database HAProxy in front of replicated Redis), copied so the
// comparison keeps measuring the old proxy after the template changes. Only the two 1 h idle
// timeouts are parameters (timeout = "1h" is the deployed config); the external TLS frontend is
// omitted (no certificate in tests). Env: BERTH_SLUG, BERTH_MAX_ORDINAL, REDIS_PASSWORD.
func RedisProxyScript(timeout string) []string {
	const tmpl = `set -eu
cfg=/tmp/haproxy.cfg
cat > $cfg <<'EOF'
global
	maxconn 20000
resolvers docker
	nameserver dns 127.0.0.11:53
	hold valid 2s
defaults
	mode tcp
	timeout connect 2s
	timeout client @TIMEOUT@
	timeout server @TIMEOUT@
	timeout check 3s
	default-server init-addr none resolvers docker inter 200ms fall 2 rise 1 on-marked-down shutdown-sessions
frontend redis
	bind :6379
	default_backend primary
backend primary
	option tcp-check
	tcp-check connect
	tcp-check send "AUTH ${REDIS_PASSWORD}\r\n"
	tcp-check expect string +OK
	tcp-check send "INFO replication\r\nQUIT\r\n"
	tcp-check expect min-recv 40 string role:master
EOF
i=0
while [ "$i" -lt "$BERTH_MAX_ORDINAL" ]; do
	printf '\tserver m%s %s--m%s:6379 check\n' "$i" "$BERTH_SLUG" "$i" >> $cfg
	i=$((i + 1))
done
exec haproxy -W -db -f $cfg`
	return []string{"sh", "-c", strings.ReplaceAll(tmpl, "@TIMEOUT@", timeout)}
}

// EnvproxyConfig is internal/agent/eastwest/plan.go Proxy.Config() as of main before the agent
// forwarder (one environment's HAProxy envproxy) for one service, copied for the same reason.
func EnvproxyConfig(alias string, port uint16, backends []netip.AddrPort) []byte {
	var b strings.Builder
	b.WriteString(`global
    maxconn 20000
    log stdout format raw local0 notice

defaults
    mode tcp
    log global
    option dontlognull
    timeout connect 2s
    timeout client 1h
    timeout server 1h
    timeout check 2s
    retries 2
    option redispatch 1
    default-server inter 3s fall 2 rise 1
`)
	fmt.Fprintf(&b, "\nfrontend fe_%s\n    bind :%d\n    default_backend be_%s\n", alias, port, alias)
	fmt.Fprintf(&b, "\nbackend be_%s\n    balance roundrobin\n", alias)
	for i, be := range backends {
		fmt.Fprintf(&b, "    server b%d %s check\n", i, be.String())
	}
	return []byte(b.String())
}

// EnvproxyPath is where the haproxy image's default command reads its configuration.
const EnvproxyPath = "/usr/local/etc/haproxy/haproxy.cfg"

// Cluster is a replicated Redis: member 0 is the initial master, the others replicate it.
type Cluster struct {
	Slug     string
	Password string // default user
	ProbePW  string // ProbeUser
	Members  []*Ctr
}

// StartCluster runs n members on net (aliases <slug>--m<i>, published on the gateway) and
// creates the probe user on each.
func (l *Lab) StartCluster(ctx context.Context, net Net, slug string, n int, password, probePW string) (*Cluster, error) {
	c := &Cluster{Slug: slug, Password: password, ProbePW: probePW}
	for i := 0; i < n; i++ {
		cmd := []string{"redis-server", "--requirepass", password, "--masterauth", password, "--save", "", "--appendonly", "no"}
		if i > 0 {
			cmd = append(cmd, "--replicaof", slug+"--m0", "6379")
		}
		m, err := l.Run(ctx, Spec{
			Name: fmt.Sprintf("%s-m%d", slug, i), Image: RedisImage, Cmd: cmd, Net: net,
			Aliases: []string{fmt.Sprintf("%s--m%d", slug, i)}, Publish: 6379,
		})
		if err != nil {
			return nil, err
		}
		c.Members = append(c.Members, m)
	}
	for _, m := range c.Members {
		err := WaitFor(ctx, 30*time.Second, func() error {
			_, err := c.Do(ctx, m, "ACL", "SETUSER", ProbeUser, "on", ">"+probePW, "-@all", "+role", "+ping")
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("member %s: %w", m.Name, err)
		}
	}
	return c, c.WaitSettled(ctx, c.Members[0])
}

// Do runs one command on member m (through its published port).
func (c *Cluster) Do(ctx context.Context, m *Ctr, args ...string) (Value, error) {
	conn, err := DialAuth(ctx, m.Published().String(), c.Password, 2*time.Second)
	if err != nil {
		return Value{}, err
	}
	defer conn.Close()
	_ = conn.C.SetDeadline(time.Now().Add(5 * time.Second))
	v, err := conn.Do(args...)
	if err == nil {
		err = v.Err()
	}
	return v, err
}

// Info returns one INFO section of m.
func (c *Cluster) Info(ctx context.Context, m *Ctr, section string) (string, error) {
	v, err := c.Do(ctx, m, "INFO", section)
	return v.Str, err
}

// InfoField extracts "key:value" from an INFO text.
func InfoField(info, key string) string {
	for _, l := range strings.Split(info, "\r\n") {
		if v, ok := strings.CutPrefix(l, key+":"); ok {
			return v
		}
	}
	return ""
}

// RunID is m's run_id (identifies the process a connection reached).
func (c *Cluster) RunID(ctx context.Context, m *Ctr) (string, error) {
	info, err := c.Info(ctx, m, "server")
	return InfoField(info, "run_id"), err
}

// Failover asks from (the master) to hand the role to to (FAILOVER TO), returning at once.
func (c *Cluster) Failover(ctx context.Context, from, to *Ctr) error {
	if _, err := c.Do(ctx, from, "FAILOVER", "TO", to.IP.String(), "6379"); err != nil {
		return fmt.Errorf("FAILOVER: %w", err)
	}
	return nil
}

// WaitSettled waits until master is the master and every other member a synced replica.
func (c *Cluster) WaitSettled(ctx context.Context, master *Ctr) error {
	return WaitFor(ctx, 30*time.Second, func() error {
		for _, m := range c.Members {
			info, err := c.Info(ctx, m, "replication")
			if err != nil {
				return err
			}
			role := InfoField(info, "role")
			switch {
			case m == master && (role != "master" || (len(c.Members) > 1 && InfoField(info, "connected_slaves") != fmt.Sprint(len(c.Members)-1))):
				return fmt.Errorf("%s is %s", m.Name, role)
			case m != master && (role != "slave" || InfoField(info, "master_link_status") != "up"):
				return fmt.Errorf("%s not a synced replica", m.Name)
			}
		}
		return nil
	})
}

// NumSub is PUBSUB NUMSUB ch on m.
func (c *Cluster) NumSub(ctx context.Context, m *Ctr, ch string) (int64, error) {
	v, err := c.Do(ctx, m, "PUBSUB", "NUMSUB", ch)
	if err != nil {
		return 0, err
	}
	if len(v.Arr) != 2 {
		return 0, fmt.Errorf("NUMSUB: unexpected reply")
	}
	return v.Arr[1].Int, nil
}

// StartRedisProxy runs the old per-database HAProxy proxy for c on net (published on the
// gateway) and waits until it reaches the master.
func (l *Lab) StartRedisProxy(ctx context.Context, net Net, name string, c *Cluster, timeout string, nanoCPUs, memory int64) (*Ctr, error) {
	p, err := l.Run(ctx, Spec{
		Name: name, Image: HAProxyImage, Net: net, Publish: 6379,
		Cmd:      RedisProxyScript(timeout),
		Env:      []string{"BERTH_SLUG=" + c.Slug, fmt.Sprintf("BERTH_MAX_ORDINAL=%d", len(c.Members)), "REDIS_PASSWORD=" + c.Password},
		NanoCPUs: nanoCPUs, Memory: memory,
	})
	if err != nil {
		return nil, err
	}
	return p, WaitRole(ctx, p.Published().String(), c.Password, "master")
}

// StartEnvproxy runs the old envproxy on net forwarding port to backends.
func (l *Lab) StartEnvproxy(ctx context.Context, net Net, name string, port uint16, backends []netip.AddrPort, nanoCPUs, memory int64) (*Ctr, error) {
	return l.Run(ctx, Spec{
		Name: name, Image: HAProxyImage, Net: net, Publish: port,
		Files:    map[string][]byte{EnvproxyPath: EnvproxyConfig("redis", port, backends)},
		NanoCPUs: nanoCPUs, Memory: memory,
	})
}

// WaitRole waits until a connection to addr reaches a member whose ROLE is role.
func WaitRole(ctx context.Context, addr, password, role string) error {
	return WaitFor(ctx, 30*time.Second, func() error {
		got, err := Role(ctx, addr, password)
		if err != nil {
			return err
		}
		if got != role {
			return fmt.Errorf("%s: role %s", addr, got)
		}
		return nil
	})
}

// Role connects to addr and returns ROLE's first element.
func Role(ctx context.Context, addr, password string) (string, error) {
	conn, err := DialAuth(ctx, addr, password, time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.C.SetDeadline(time.Now().Add(time.Second))
	v, err := conn.Do("ROLE")
	if err == nil {
		err = v.Err()
	}
	if err != nil {
		return "", err
	}
	if len(v.Arr) == 0 {
		return "", fmt.Errorf("ROLE: empty")
	}
	return v.Arr[0].Str, nil
}

// RunIDVia connects to addr and returns the run_id and ROLE of the member it reached.
func RunIDVia(ctx context.Context, addr, password string, timeout time.Duration) (runID, role string, err error) {
	conn, err := DialAuth(ctx, addr, password, timeout)
	if err != nil {
		return "", "", err
	}
	defer conn.Close()
	_ = conn.C.SetDeadline(time.Now().Add(timeout))
	v, err := conn.Do("INFO", "server")
	if err == nil {
		err = v.Err()
	}
	if err != nil {
		return "", "", err
	}
	r, err := conn.Do("ROLE")
	if err == nil {
		err = r.Err()
	}
	if err != nil || len(r.Arr) == 0 {
		return "", "", fmt.Errorf("ROLE: %v", err)
	}
	return InfoField(v.Str, "run_id"), r.Arr[0].Str, nil
}
