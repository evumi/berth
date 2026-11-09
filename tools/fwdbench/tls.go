package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/tools/fwdbench/lab"
)

// External TLS benchmark: a database's external port served by the HAProxy Redis proxy's TLS
// frontend (BEFORE) or by the dataplane's TLS route (AFTER), for a client that dials a host
// address of the node.

const caPath = "/etc/fwdbench-ca.pem"

// tlsLatencyResult is one tlslatency run, in microseconds.
type tlsLatencyResult struct {
	TCPP50   float64 `json:"tcp_p50_us"`
	TCPP99   float64 `json:"tcp_p99_us"`
	TLSP50   float64 `json:"tls_p50_us"` // TLS handshake after the TCP handshake
	TLSP99   float64 `json:"tls_p99_us"`
	ReadyP50 float64 `json:"ready_p50_us"` // TCP + TLS + AUTH reply
	ReadyP99 float64 `json:"ready_p99_us"`
	PingP50  float64 `json:"ping_p50_us"` // PING round trip over one TLS connection
	PingP99  float64 `json:"ping_p99_us"`
	Version  string  `json:"version"`
	Cipher   string  `json:"cipher"`
	Curve    string  `json:"curve"`
}

// tlsLatencyCmd measures TLS connection set-up (a full handshake every time: no session cache)
// and PING round trips over TLS.
func tlsLatencyCmd(args []string) error {
	fs := flag.NewFlagSet("tlslatency", flag.ExitOnError)
	addr := fs.String("addr", "", "host:port")
	caFile := fs.String("ca", caPath, "CA certificate PEM")
	sni := fs.String("server-name", "", "name to verify (default: the host of -addr)")
	connects := fs.Int("connects", 500, "TLS connections to open and close one after another")
	pings := fs.Int("pings", 10000, "sequential PINGs on one connection")
	_ = fs.Parse(args)
	pw := os.Getenv("FWDBENCH_PASSWORD")
	ca, err := os.ReadFile(*caFile)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return errors.New("no certificate in -ca")
	}
	name := *sni
	if name == "" {
		name, _, _ = net.SplitHostPort(*addr)
	}
	cfg := func() *tls.Config { return &tls.Config{RootCAs: pool, ServerName: name} } // fresh: no session cache
	ctx := context.Background()
	d := net.Dialer{Timeout: 5 * time.Second}
	var tcpD, tlsD, ready, ping []time.Duration
	var st tls.ConnectionState
	dial := func() (*tls.Conn, time.Duration, time.Duration, error) {
		t0 := time.Now()
		c, err := d.DialContext(ctx, "tcp", *addr)
		if err != nil {
			return nil, 0, 0, err
		}
		t1 := time.Now()
		tc := tls.Client(c, cfg())
		_ = c.SetDeadline(t0.Add(5 * time.Second))
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = c.Close()
			return nil, 0, 0, err
		}
		return tc, t1.Sub(t0), time.Since(t1), nil
	}
	for i := 0; i < *connects; i++ {
		t0 := time.Now()
		tc, dt, dh, err := dial()
		if err != nil {
			return fmt.Errorf("connect %d: %w", i, err)
		}
		v, err := lab.NewConn(tc).Do("AUTH", pw)
		if err == nil {
			err = v.Err()
		}
		dr := time.Since(t0)
		st = tc.ConnectionState()
		_ = tc.Close()
		if err != nil {
			return fmt.Errorf("connect %d: %w", i, err)
		}
		if st.DidResume {
			return errors.New("a handshake resumed a session")
		}
		tcpD, tlsD, ready = append(tcpD, dt), append(tlsD, dh), append(ready, dr)
	}
	tc, _, _, err := dial()
	if err != nil {
		return err
	}
	defer tc.Close()
	_ = tc.SetDeadline(time.Time{})
	c := lab.NewConn(tc)
	if v, err := c.Do("AUTH", pw); err != nil || v.Err() != nil {
		return fmt.Errorf("AUTH: %v %v", err, v.Err())
	}
	for i := 0; i < *pings+200; i++ {
		t0 := time.Now()
		v, err := c.Do("PING")
		if err != nil || v.Str != "PONG" {
			return fmt.Errorf("PING: %v %+v", err, v)
		}
		if i >= 200 {
			ping = append(ping, time.Since(t0))
		}
	}
	r := tlsLatencyResult{
		TCPP50: pct(tcpD, 50), TCPP99: pct(tcpD, 99), TLSP50: pct(tlsD, 50), TLSP99: pct(tlsD, 99),
		ReadyP50: pct(ready, 50), ReadyP99: pct(ready, 99), PingP50: pct(ping, 50), PingP99: pct(ping, 99),
		Version: tls.VersionName(st.Version), Cipher: tls.CipherSuiteName(st.CipherSuite), Curve: st.CurveID.String(),
	}
	return json.NewEncoder(os.Stdout).Encode(r)
}

type tlsOptions struct {
	Runs, N, Clients, Connects, Pings int
	Out                               string
	Logf                              func(string, ...any)
}

type tlsPath struct {
	Name    string
	Target  netip.AddrPort
	TLS     bool
	Proxies []*lab.Ctr
	Fwd     bool

	Lat            []tlsLatencyResult
	Plain          []latencyResult // the plaintext baseline
	SetP1, GetP1   []float64
	SetP16, GetP16 []float64
	CPUP1, CPUP16  []float64
}

type tlsBench struct {
	o       tlsOptions
	l       *lab.Lab
	db, app lab.Net
	cl      *lab.Cluster
	cli     *lab.Ctr
	fwd     *exec.Cmd
	dir     string
	paths   []*tlsPath
	env     []string
}

func tlsCmd(args []string) error {
	fs := flag.NewFlagSet("tls", flag.ExitOnError)
	var o tlsOptions
	fs.IntVar(&o.Runs, "runs", 5, "repetitions of each measurement (median reported)")
	fs.IntVar(&o.N, "n", 200000, "redis-benchmark -n")
	fs.IntVar(&o.Clients, "c", 50, "redis-benchmark -c")
	fs.IntVar(&o.Connects, "connects", 500, "TLS connections per handshake-latency run")
	fs.IntVar(&o.Pings, "pings", 10000, "PINGs per RTT run")
	fs.StringVar(&o.Out, "out", "", "write the markdown section here (default stdout)")
	_ = fs.Parse(args)
	o.Logf = func(f string, a ...any) { fmt.Fprintf(os.Stderr, time.Now().Format("15:04:05 ")+f+"\n", a...) }
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	report, err := RunTLS(ctx, o)
	if report != "" {
		if o.Out == "" {
			fmt.Print(report)
		} else if werr := os.WriteFile(o.Out, []byte(report), 0o644); werr != nil {
			return werr
		}
	}
	return err
}

// RunTLS builds the topology, measures, tears it down and returns the markdown section.
func RunTLS(ctx context.Context, o tlsOptions) (string, error) {
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	l, err := lab.New(ctx, "tlsbench")
	if err != nil {
		return "", fmt.Errorf("docker: %w", err)
	}
	defer l.Close()
	dir, err := os.MkdirTemp("", "fwdbench-tls-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	b := &tlsBench{o: o, l: l, dir: dir}
	defer b.stopForwarder()
	err = b.run(ctx)
	if err != nil {
		o.Logf("error: %v", err)
	}
	return b.report(err), err
}

func (b *tlsBench) run(ctx context.Context) error {
	o := b.o
	for _, img := range []string{lab.RedisImage, lab.HAProxyImage} {
		if err := b.l.Pull(ctx, img); err != nil {
			return err
		}
	}
	bin, err := clientBinary(ctx)
	if err != nil {
		return err
	}
	b.envInfo(ctx)
	if b.db, err = b.l.Network(ctx, "db"); err != nil {
		return err
	}
	if b.app, err = b.l.Network(ctx, "app"); err != nil {
		return err
	}
	gw := b.db.Gateway
	certPEM, keyPEM, err := dbexternal.IssueCert([]string{gw.String()}, time.Now())
	if err != nil {
		return err
	}
	certFile, keyFile := filepath.Join(b.dir, "cert.pem"), filepath.Join(b.dir, "key.pem")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		return err
	}
	if b.cl, err = b.l.StartCluster(ctx, b.db, "tls", 2, benchPassword, benchProbePW); err != nil {
		return err
	}
	// BEFORE: the production Redis proxy script, which serves 6380 with TLS when it finds the
	// certificate, published on the node's address like a container's external port.
	pem := append(append([]byte(nil), certPEM...), keyPEM...)
	haproxy := func(name string, cpu, mem int64) (*lab.Ctr, error) {
		return b.l.Run(ctx, lab.Spec{
			Name: name, Image: lab.HAProxyImage, Net: b.db, Publish: uint16(databases.ExternalTLSPort("redis")),
			Cmd:   databases.ProxyCommand("redis"),
			Env:   []string{"BERTH_SLUG=" + b.cl.Slug, fmt.Sprintf("BERTH_MAX_ORDINAL=%d", len(b.cl.Members)), "REDIS_PASSWORD=" + b.cl.Password},
			Files: map[string][]byte{databases.ExternalTLSDir + "server.pem": pem}, NanoCPUs: cpu, Memory: mem,
		})
	}
	hp, err := haproxy("rproxy-tls", proxyCPU, proxyMem)
	if err != nil {
		return err
	}
	hpu, err := haproxy("rproxy-tls-nolimit", 0, 0)
	if err != nil {
		return err
	}
	fwdAddr, err := freePort(gw)
	if err != nil {
		return err
	}
	if err := b.startForwarder(ctx, fwdAddr, certFile, keyFile); err != nil {
		return err
	}
	if b.cli, err = b.l.Run(ctx, lab.Spec{
		Name: "cli", Image: lab.RedisImage, Net: b.app, Cmd: []string{"sleep", "infinity"},
		Files:   map[string][]byte{"/usr/local/bin/fwdbench": bin, caPath: certPEM},
		Sysctls: map[string]string{"net.ipv4.tcp_tw_reuse": "1", "net.ipv4.ip_local_port_range": "1024 65000"},
	}); err != nil {
		return err
	}
	b.paths = []*tlsPath{
		{Name: "direct to published member, plaintext (baseline)", Target: b.cl.Members[0].Published()},
		{Name: "BEFORE HAProxy proxy TLS frontend (0.5 CPU, as deployed)", Target: hp.Published(), TLS: true, Proxies: []*lab.Ctr{hp}},
		{Name: "BEFORE HAProxy proxy TLS frontend (no CPU limit)", Target: hpu.Published(), TLS: true, Proxies: []*lab.Ctr{hpu}},
		{Name: "AFTER dataplane TLS route", Target: fwdAddr, TLS: true, Fwd: true},
	}
	// Every TLS path must reach the master before measuring.
	for _, p := range b.paths[1:] {
		if err := lab.WaitFor(ctx, 60*time.Second, func() error {
			out, code, err := b.l.Exec(ctx, b.cli.ID, []string{"FWDBENCH_PASSWORD=" + benchPassword},
				"fwdbench", "tlslatency", "-addr", p.Target.String(), "-server-name", gw.String(), "-connects", "1", "-pings", "1")
			if err != nil || code != 0 {
				return fmt.Errorf("exit %d %v: %s", code, err, out)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("%s: %w", p.Name, err)
		}
	}
	time.Sleep(2 * time.Second)
	for r := 0; r < o.Runs; r++ {
		for _, p := range b.paths {
			o.Logf("run %d/%d: %s", r+1, o.Runs, p.Name)
			if err := b.latency(ctx, p); err != nil {
				return fmt.Errorf("%s: latency: %w", p.Name, err)
			}
			for _, pipe := range []int{1, 16} {
				if err := b.throughput(ctx, p, pipe); err != nil {
					return fmt.Errorf("%s: throughput: %w", p.Name, err)
				}
			}
		}
	}
	return nil
}

func (b *tlsBench) envInfo(ctx context.Context) {
	bb := &bench{l: b.l}
	bb.envInfo(ctx)
	b.env = bb.env
}

func (b *tlsBench) startForwarder(ctx context.Context, addr netip.AddrPort, certFile, keyFile string) error {
	var members []string
	for _, m := range b.cl.Members {
		members = append(members, m.Addr(6379).String())
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "forward", "-tls-route", "ext|"+addr.String()+"|"+strings.Join(members, ","), "-cert", certFile, "-key", keyFile)
	cmd.Env = append(os.Environ(), "FWDBENCH_PROBE_PASSWORD="+benchProbePW)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	b.fwd = cmd
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		return fmt.Errorf("forwarder did not start: %q %v", line, err)
	}
	b.o.Logf("forwarder pid %d: TLS route %s", cmd.Process.Pid, addr)
	return nil
}

func (b *tlsBench) stopForwarder() {
	bb := &bench{fwd: b.fwd}
	bb.stopForwarder()
	b.fwd = nil
}

func (b *tlsBench) cpu(ctx context.Context, p *tlsPath) (time.Duration, error) {
	var total time.Duration
	for _, c := range p.Proxies {
		s, err := b.l.Stats(ctx, c.ID)
		if err != nil {
			return 0, err
		}
		total += time.Duration(s.CPUNanos)
	}
	if p.Fwd {
		c, _, _, _ := (&bench{fwd: b.fwd}).procStat()
		total += c
	}
	return total, nil
}

func (b *tlsBench) latency(ctx context.Context, p *tlsPath) error {
	env := []string{"FWDBENCH_PASSWORD=" + benchPassword}
	argv := []string{"fwdbench", "latency", "-addr", p.Target.String(), "-connects", strconv.Itoa(b.o.Connects), "-pings", strconv.Itoa(b.o.Pings)}
	if p.TLS {
		argv = []string{"fwdbench", "tlslatency", "-addr", p.Target.String(), "-server-name", b.db.Gateway.String(),
			"-connects", strconv.Itoa(b.o.Connects), "-pings", strconv.Itoa(b.o.Pings)}
	}
	out, code, err := b.l.Exec(ctx, b.cli.ID, env, argv...)
	if err != nil || code != 0 {
		return fmt.Errorf("exit %d %v: %s", code, err, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	last := []byte(lines[len(lines)-1])
	if p.TLS {
		var r tlsLatencyResult
		if err := json.Unmarshal(last, &r); err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		p.Lat = append(p.Lat, r)
		return nil
	}
	var r latencyResult
	if err := json.Unmarshal(last, &r); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	p.Plain = append(p.Plain, r)
	return nil
}

func (b *tlsBench) throughput(ctx context.Context, p *tlsPath, pipeline int) error {
	c0, err := b.cpu(ctx, p)
	if err != nil {
		return err
	}
	argv := []string{"redis-benchmark", "-h", p.Target.Addr().String(), "-p", strconv.Itoa(int(p.Target.Port())), "-a", benchPassword,
		"-q", "-t", "set,get", "-n", strconv.Itoa(b.o.N), "-c", strconv.Itoa(b.o.Clients), "-P", strconv.Itoa(pipeline), "--csv"}
	if p.TLS {
		argv = append(argv, "--tls", "--cacert", caPath, "--sni", b.db.Gateway.String())
	}
	out, code, err := b.l.Exec(ctx, b.cli.ID, nil, argv...)
	if err != nil || code != 0 {
		return fmt.Errorf("redis-benchmark exit %d %v: %s", code, err, out)
	}
	c1, err := b.cpu(ctx, p)
	if err != nil {
		return err
	}
	rps := map[string]float64{}
	rd := csv.NewReader(strings.NewReader(out))
	rd.FieldsPerRecord = -1
	recs, _ := rd.ReadAll()
	for _, rec := range recs {
		if len(rec) >= 2 {
			if v, err := strconv.ParseFloat(rec[1], 64); err == nil {
				rps[rec[0]] = v
			}
		}
	}
	if rps["SET"] == 0 || rps["GET"] == 0 {
		return fmt.Errorf("redis-benchmark output: %s", out)
	}
	perReq := float64(c1-c0) / 1e3 / float64(2*b.o.N)
	if pipeline == 1 {
		p.SetP1, p.GetP1, p.CPUP1 = append(p.SetP1, rps["SET"]), append(p.GetP1, rps["GET"]), append(p.CPUP1, perReq)
	} else {
		p.SetP16, p.GetP16, p.CPUP16 = append(p.SetP16, rps["SET"]), append(p.GetP16, rps["GET"]), append(p.CPUP16, perReq)
	}
	return nil
}

func (b *tlsBench) report(runErr error) string {
	var w strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&w, f, a...) }
	o := b.o
	p("## External TLS (database external port): HAProxy proxy vs dataplane\n\n")
	p("Generated by `go run ./tools/fwdbench tls` on %s. Runs per cell: %d (median of the per-run values; p99 = median of per-run p99s);", time.Now().UTC().Format("2006-01-02 15:04 UTC"), o.Runs)
	p(" redis-benchmark `-t set,get -n %d -c %d -P 1|16 --tls`; %d full TLS handshakes and %d sequential PINGs per latency run.\n\n", o.N, o.Clients, o.Connects, o.Pings)
	if runErr != nil {
		p("**The run failed: %v** (partial results below).\n\n", runErr)
	}
	if len(b.env) > 0 {
		p("Host: %s.\n\n", strings.Join(b.env, "; "))
	}
	p(`Method: a replicated Redis (2 members, ` + "`redis:7`" + `, password auth) on bridge *db*; the external client is a
container on another bridge (*app*) dialing a host address of the node (*db*'s gateway), as an
internet client reaches a node. The certificate is the one Berth issues for self-signed external
access (` + "`dbexternal.IssueCert`" + `: P-256 ECDSA, name-constrained, its own trust anchor) for that address;
clients verify it as the CA, and every handshake is a full one (no session resumption).
**BEFORE**: the production HAProxy Redis proxy script (` + "`databases.ProxyCommand(\"redis\")`" + `, TLS frontend
` + "`bind :6380 ssl crt server.pem ssl-min-ver TLSv1.2`" + `, health checks every 200 ms) with the certificate file,
6380 published on the host address (Docker DNAT), with the deployed limits (0.5 CPU, 256 MiB) and
without a CPU limit. **AFTER**: one ` + "`fwdbench forward`" + ` process with the dataplane's TLS route
(` + "`netfwd.RouteSpec.TLS`" + `, default production Timing) listening on the host address and dialing the members
at their container addresses. Proxy CPU: cgroup CPU of the HAProxy container, or the forwarder
process's utime+stime, over the redis-benchmark run, per request.

`)
	p("| path | negotiated | TCP handshake p50 / p99 (µs) | TLS handshake p50 / p99 (µs) | handshake+AUTH p50 / p99 (µs) | PING RTT p50 / p99 (µs) | SET / GET ops/s -P 1 | SET / GET ops/s -P 16 | proxy CPU µs/request -P 1 / -P 16 |\n")
	p("|---|---|---|---|---|---|---|---|---|\n")
	for _, x := range b.paths {
		if len(x.Lat)+len(x.Plain) == 0 {
			continue
		}
		cpu := "–"
		if len(x.Proxies) > 0 || x.Fwd {
			cpu = fmt.Sprintf("%.2f / %.2f", median(x.CPUP1), median(x.CPUP16))
		}
		tp := fmt.Sprintf("%s / %s | %s / %s | %s", kops(median(x.SetP1)), kops(median(x.GetP1)), kops(median(x.SetP16)), kops(median(x.GetP16)), cpu)
		if !x.TLS {
			col := func(f func(latencyResult) float64) float64 {
				var v []float64
				for _, r := range x.Plain {
					v = append(v, f(r))
				}
				return median(v)
			}
			p("| %s | plaintext | %.0f / %.0f | – | %.0f / %.0f | %.0f / %.0f | %s |\n", x.Name,
				col(func(r latencyResult) float64 { return r.TCPP50 }), col(func(r latencyResult) float64 { return r.TCPP99 }),
				col(func(r latencyResult) float64 { return r.ReadyP50 }), col(func(r latencyResult) float64 { return r.ReadyP99 }),
				col(func(r latencyResult) float64 { return r.PingP50 }), col(func(r latencyResult) float64 { return r.PingP99 }), tp)
			continue
		}
		col := func(f func(tlsLatencyResult) float64) float64 {
			var v []float64
			for _, r := range x.Lat {
				v = append(v, f(r))
			}
			return median(v)
		}
		neg := x.Lat[0].Version + " " + x.Lat[0].Cipher + " " + x.Lat[0].Curve
		p("| %s | %s | %.0f / %.0f | %.0f / %.0f | %.0f / %.0f | %.0f / %.0f | %s |\n", x.Name, neg,
			col(func(r tlsLatencyResult) float64 { return r.TCPP50 }), col(func(r tlsLatencyResult) float64 { return r.TCPP99 }),
			col(func(r tlsLatencyResult) float64 { return r.TLSP50 }), col(func(r tlsLatencyResult) float64 { return r.TLSP99 }),
			col(func(r tlsLatencyResult) float64 { return r.ReadyP50 }), col(func(r tlsLatencyResult) float64 { return r.ReadyP99 }),
			col(func(r tlsLatencyResult) float64 { return r.PingP50 }), col(func(r tlsLatencyResult) float64 { return r.PingP99 }), tp)
	}
	p("\n### Raw runs (external TLS)\n\n")
	p("| path | run | TCP p50/p99 | TLS p50/p99 | ready p50/p99 | PING p50/p99 | SET/GET -P 1 | SET/GET -P 16 | CPU µs/req P1/P16 |\n|---|---|---|---|---|---|---|---|---|\n")
	for _, x := range b.paths {
		n := max(len(x.Lat), len(x.Plain))
		for i := 0; i < n; i++ {
			tp := "– | – | –"
			if i < len(x.SetP16) {
				tp = fmt.Sprintf("%.0f/%.0f | %.0f/%.0f | %.2f/%.2f", x.SetP1[i], x.GetP1[i], x.SetP16[i], x.GetP16[i], x.CPUP1[i], x.CPUP16[i])
			}
			if x.TLS {
				r := x.Lat[i]
				p("| %s | %d | %.0f/%.0f | %.0f/%.0f | %.0f/%.0f | %.0f/%.0f | %s |\n", x.Name, i+1, r.TCPP50, r.TCPP99, r.TLSP50, r.TLSP99, r.ReadyP50, r.ReadyP99, r.PingP50, r.PingP99, tp)
			} else {
				r := x.Plain[i]
				p("| %s | %d | %.0f/%.0f | – | %.0f/%.0f | %.0f/%.0f | %s |\n", x.Name, i+1, r.TCPP50, r.TCPP99, r.ReadyP50, r.ReadyP99, r.PingP50, r.PingP99, tp)
			}
		}
	}
	p("\n")
	return w.String()
}
