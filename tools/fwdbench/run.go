package main

import (
	"bufio"
	"context"
	"debug/elf"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/tools/fwdbench/lab"
)

type options struct {
	Runs           int
	N              int
	Clients        int
	Connects       int
	Pings          int
	FailoverRuns   int
	DeadPeerWindow time.Duration
	ChurnWindow    time.Duration
	IdleConns      int
	Out            string
	PprofDir       string
	Logf           func(string, ...any)
}

const (
	benchPassword = "bench-pw-5e1f"
	benchProbePW  = "bench-probe-pw-91"
	// Production limits of the old containers.
	proxyCPU, proxyMem = 500_000_000, 256 << 20   // Redis proxy: deploy.proxyResources
	envCPU, envMem     = 1_000_000_000, 128 << 20 // envproxy: eastwest.DockerAPI.CreateProxy
)

func runCmd(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var o options
	fs.IntVar(&o.Runs, "runs", 5, "repetitions of each latency/throughput measurement (median reported)")
	fs.IntVar(&o.N, "n", 200000, "redis-benchmark -n")
	fs.IntVar(&o.Clients, "c", 50, "redis-benchmark -c")
	fs.IntVar(&o.Connects, "connects", 1000, "connections per connect-latency run")
	fs.IntVar(&o.Pings, "pings", 10000, "PINGs per RTT run")
	fs.IntVar(&o.FailoverRuns, "failovers", 5, "FAILOVER repetitions")
	fs.DurationVar(&o.DeadPeerWindow, "dead-peer-window", 90*time.Second, "idle-survival and dead-peer observation window with production timings (0 skips)")
	fs.DurationVar(&o.ChurnWindow, "churn-window", 10*time.Second, "health-check connection churn window")
	fs.IntVar(&o.IdleConns, "idle-conns", 1000, "idle connections for the per-connection memory measurement")
	fs.StringVar(&o.Out, "out", "", "write the markdown report here (default stdout)")
	fs.StringVar(&o.PprofDir, "pprof-dir", "", "write forwarder CPU profiles of a -P 1 and -P 16 run here")
	_ = fs.Parse(args)
	o.Logf = func(f string, a ...any) { fmt.Fprintf(os.Stderr, time.Now().Format("15:04:05 ")+f+"\n", a...) }
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	report, err := Run(ctx, o)
	if report != "" {
		if o.Out == "" {
			fmt.Print(report)
		} else if werr := os.WriteFile(o.Out, []byte(report), 0o644); werr != nil {
			return werr
		}
	}
	return err
}

// path is one way a client reaches the master.
type path struct {
	Name    string
	Client  *lab.Ctr
	Target  netip.AddrPort
	Proxies []*lab.Ctr // HAProxy containers on the path (CPU accounting)
	Fwd     bool       // the forwarder is on the path

	Lat            []latencyResult
	SetP1, GetP1   []float64
	SetP16, GetP16 []float64
	CPUP1, CPUP16  []float64 // proxy CPU µs per request
}

type foSample struct{ Closed, First, Stable time.Duration }

type bench struct {
	o   options
	l   *lab.Lab
	db  lab.Net
	app lab.Net
	cl  *lab.Cluster

	pB, pBu, pS, eA, eAu *lab.Ctr
	cliB, cliA           *lab.Ctr

	fwd         *exec.Cmd
	fwdPprof    string
	same, cross netip.AddrPort

	paths []*path

	env       []string
	churn     map[string]float64
	mem       map[string][2]uint64 // name -> idle, after load (bytes)
	perConn   map[string]float64   // bytes per idle connection
	fdPerConn float64
	goroutine [2]int // forwarder goroutines: idle, with IdleConns open
	failover  map[string][]foSample
	foOrder   []string
	idle      []string // survival lines
	dead      []string // dead-peer lines
	profiles  []string
}

// Run builds the topology, measures, tears it down and returns the markdown report.
func Run(ctx context.Context, o options) (string, error) {
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	l, err := lab.New(ctx, "bench")
	if err != nil {
		return "", fmt.Errorf("docker: %w", err)
	}
	defer l.Close()
	b := &bench{o: o, l: l, churn: map[string]float64{}, mem: map[string][2]uint64{}, perConn: map[string]float64{}, failover: map[string][]foSample{}}
	defer b.stopForwarder()
	err = b.run(ctx)
	if err != nil {
		o.Logf("error: %v", err)
	}
	return b.report(err), err
}

func (b *bench) run(ctx context.Context) error {
	o := b.o
	for _, img := range []string{lab.RedisImage, "redis:7-alpine", lab.HAProxyImage} {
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
	o.Logf("networks: node B (db) %s gw %s, node A (app) %s gw %s", b.db.Subnet, b.db.Gateway, b.app.Subnet, b.app.Gateway)
	if b.cl, err = b.l.StartCluster(ctx, b.db, "bench", 2, benchPassword, benchProbePW); err != nil {
		return err
	}
	if b.pB, err = b.l.StartRedisProxy(ctx, b.db, "rproxy", b.cl, "1h", proxyCPU, proxyMem); err != nil {
		return err
	}
	if b.pBu, err = b.l.StartRedisProxy(ctx, b.db, "rproxy-nolimit", b.cl, "1h", 0, 0); err != nil {
		return err
	}
	if b.pS, err = b.l.StartRedisProxy(ctx, b.db, "rproxy-3s", b.cl, "3s", 0, 0); err != nil {
		return err
	}
	if b.eA, err = b.l.StartEnvproxy(ctx, b.app, "envproxy", 6379, []netip.AddrPort{b.pB.Published()}, envCPU, envMem); err != nil {
		return err
	}
	if b.eAu, err = b.l.StartEnvproxy(ctx, b.app, "envproxy-nolimit", 6379, []netip.AddrPort{b.pBu.Published()}, 0, 0); err != nil {
		return err
	}
	for _, e := range []*lab.Ctr{b.eA, b.eAu} {
		if err := lab.WaitRole(ctx, e.Addr(6379).String(), benchPassword, "master"); err != nil {
			return fmt.Errorf("%s: %w", e.Name, err)
		}
	}
	client := func(name string, n lab.Net) (*lab.Ctr, error) {
		return b.l.Run(ctx, lab.Spec{
			Name: name, Image: lab.RedisImage, Net: n, Cmd: []string{"sleep", "infinity"},
			Files:   map[string][]byte{"/usr/local/bin/fwdbench": bin},
			Sysctls: map[string]string{"net.ipv4.tcp_tw_reuse": "1", "net.ipv4.ip_local_port_range": "1024 65000"},
		})
	}
	if b.cliB, err = client("cli-b", b.db); err != nil {
		return err
	}
	if b.cliA, err = client("cli-a", b.app); err != nil {
		return err
	}

	// Health-check churn with only the HAProxy proxies running (before the forwarder starts).
	if err := b.measureChurn(ctx, "haproxy", 3); err != nil {
		return err
	}
	if err := b.startForwarder(ctx); err != nil {
		return err
	}
	m0 := b.cl.Members[0]
	b.paths = []*path{
		{Name: "same-node · direct to member (baseline)", Client: b.cliB, Target: m0.Addr(6379)},
		{Name: "same-node · BEFORE Redis proxy (0.5 CPU, as deployed)", Client: b.cliB, Target: b.pB.Addr(6379), Proxies: []*lab.Ctr{b.pB}},
		{Name: "same-node · BEFORE Redis proxy (no CPU limit)", Client: b.cliB, Target: b.pBu.Addr(6379), Proxies: []*lab.Ctr{b.pBu}},
		{Name: "same-node · AFTER agent forwarder", Client: b.cliB, Target: b.same, Fwd: true},
		{Name: "cross-node · direct to published member (baseline)", Client: b.cliA, Target: m0.Published()},
		{Name: "cross-node · BEFORE envproxy → Redis proxy (as deployed)", Client: b.cliA, Target: b.eA.Addr(6379), Proxies: []*lab.Ctr{b.eA, b.pB}},
		{Name: "cross-node · BEFORE envproxy → Redis proxy (no CPU limits)", Client: b.cliA, Target: b.eAu.Addr(6379), Proxies: []*lab.Ctr{b.eAu, b.pBu}},
		{Name: "cross-node · AFTER agent forwarder", Client: b.cliA, Target: b.cross, Fwd: true},
	}
	time.Sleep(3 * time.Second)
	idleMem, err := b.memory(ctx)
	if err != nil {
		return err
	}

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
	loadMem, err := b.memory(ctx)
	if err != nil {
		return err
	}
	for k, v := range idleMem {
		b.mem[k] = [2]uint64{v, loadMem[k]}
	}
	if o.PprofDir != "" {
		if err := b.profile(ctx); err != nil {
			return err
		}
	}
	if err := b.perConnection(ctx); err != nil {
		return err
	}
	if o.DeadPeerWindow > 0 {
		if err := b.idleAndDeadPeer(ctx); err != nil {
			return err
		}
	}
	if err := b.failovers(ctx); err != nil {
		return err
	}
	// Health-check churn with only the forwarder left.
	for _, c := range []*lab.Ctr{b.eA, b.eAu, b.pB, b.pBu, b.pS} {
		_ = b.l.Remove(ctx, c.ID)
	}
	time.Sleep(2 * time.Second)
	return b.measureChurn(ctx, "forwarder", 2)
}

// clientBinary returns a static build of this program for the client containers.
func clientBinary(ctx context.Context) ([]byte, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if f, err := elf.Open(self); err == nil {
		static := true
		for _, p := range f.Progs {
			static = static && p.Type != elf.PT_INTERP
		}
		f.Close()
		if static && runtime.GOARCH == "amd64" {
			return os.ReadFile(self)
		}
	}
	dir, err := os.MkdirTemp("", "fwdbench-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "fwdbench")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, "github.com/evumi/berth/tools/fwdbench")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if msg, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("static build: %w: %s", err, msg)
	}
	return os.ReadFile(out)
}

func (b *bench) envInfo(ctx context.Context) {
	add := func(k, v string) { b.env = append(b.env, k+": "+strings.TrimSpace(v)) }
	if u, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		add("kernel", string(u))
	}
	if ci, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, l := range strings.Split(string(ci), "\n") {
			if v, ok := strings.CutPrefix(l, "model name"); ok {
				add("cpu", fmt.Sprintf("%d × %s", runtime.NumCPU(), strings.TrimLeft(v, "\t :")))
				break
			}
		}
	}
	if v, err := b.l.Cli.ServerVersion(ctx, client.ServerVersionOptions{}); err == nil {
		add("docker", v.Version)
	}
	add("go (forwarder)", runtime.Version())
	add("images", lab.RedisImage+" (members, redis-benchmark), "+lab.HAProxyImage)
}

func (b *bench) startForwarder(ctx context.Context) error {
	var err error
	b.same, err = freePort(b.db.Gateway)
	if err != nil {
		return err
	}
	b.cross, err = freePort(b.app.Gateway)
	if err != nil {
		return err
	}
	pp, err := freePort(netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		return err
	}
	b.fwdPprof = pp.String()
	var local, remote []string
	for _, m := range b.cl.Members {
		local = append(local, m.Addr(6379).String())
		remote = append(remote, m.Published().String())
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "forward",
		"-route", "same|"+b.same.String()+"|"+strings.Join(local, ","),
		"-route", "cross|"+b.cross.String()+"|"+strings.Join(remote, ","),
		"-pprof", b.fwdPprof)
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
	for _, a := range []netip.AddrPort{b.same, b.cross} {
		if err := lab.WaitRole(ctx, a.String(), benchPassword, "master"); err != nil {
			return fmt.Errorf("forwarder %s: %w", a, err)
		}
	}
	b.o.Logf("forwarder pid %d: same-node route %s, cross-node route %s", cmd.Process.Pid, b.same, b.cross)
	return nil
}

func (b *bench) stopForwarder() {
	if b.fwd != nil && b.fwd.Process != nil {
		_ = b.fwd.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { _ = b.fwd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = b.fwd.Process.Kill()
			<-done
		}
		b.fwd = nil
	}
}

func freePort(ip netip.Addr) (netip.AddrPort, error) {
	ln, err := net.Listen("tcp", netip.AddrPortFrom(ip, 0).String())
	if err != nil {
		return netip.AddrPort{}, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).AddrPort(), nil
}

// procStat returns the forwarder's CPU time and its VmRSS/VmHWM (bytes) and open fds.
func (b *bench) procStat() (cpu time.Duration, rss, hwm uint64, fds int) {
	pid := b.fwd.Process.Pid
	if s, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		// Fields after the ")" of comm: state is field 3; utime 14, stime 15.
		if i := strings.LastIndexByte(string(s), ')'); i > 0 {
			f := strings.Fields(string(s)[i+1:])
			if len(f) > 13 {
				u, _ := strconv.ParseUint(f[11], 10, 64)
				st, _ := strconv.ParseUint(f[12], 10, 64)
				cpu = time.Duration(u+st) * 10 * time.Millisecond // CLK_TCK 100
			}
		}
	}
	if s, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
		for _, l := range strings.Split(string(s), "\n") {
			kb := func(p string) (uint64, bool) {
				v, ok := strings.CutPrefix(l, p)
				if !ok {
					return 0, false
				}
				n, _ := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
				return n << 10, true
			}
			if v, ok := kb("VmRSS:"); ok {
				rss = v
			}
			if v, ok := kb("VmHWM:"); ok {
				hwm = v
			}
		}
	}
	if es, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid)); err == nil {
		fds = len(es)
	}
	return
}

func (b *bench) goroutines() int {
	resp, err := http.Get("http://" + b.fwdPprof + "/debug/pprof/goroutine?debug=1")
	if err != nil {
		return -1
	}
	defer resp.Body.Close()
	line, _ := bufio.NewReader(resp.Body).ReadString('\n')
	n, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "goroutine profile: total")))
	return n
}

// memory samples every proxy container and the forwarder.
func (b *bench) memory(ctx context.Context) (map[string]uint64, error) {
	out := map[string]uint64{}
	for name, c := range map[string]*lab.Ctr{"Redis proxy (as deployed)": b.pB, "Redis proxy (no limit)": b.pBu, "envproxy (as deployed)": b.eA, "envproxy (no limit)": b.eAu} {
		s, err := b.l.Stats(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		out[name] = s.MemBytes
	}
	_, rss, _, _ := b.procStat()
	out["agent forwarder process (VmRSS)"] = rss
	return out, nil
}

func (b *bench) cpu(ctx context.Context, p *path) (time.Duration, error) {
	var total time.Duration
	for _, c := range p.Proxies {
		s, err := b.l.Stats(ctx, c.ID)
		if err != nil {
			return 0, err
		}
		total += time.Duration(s.CPUNanos)
	}
	if p.Fwd {
		c, _, _, _ := b.procStat()
		total += c
	}
	return total, nil
}

func (b *bench) latency(ctx context.Context, p *path) error {
	out, code, err := b.l.Exec(ctx, p.Client.ID, []string{"FWDBENCH_PASSWORD=" + benchPassword},
		"fwdbench", "latency", "-addr", p.Target.String(),
		"-connects", strconv.Itoa(b.o.Connects), "-pings", strconv.Itoa(b.o.Pings))
	if err != nil || code != 0 {
		return fmt.Errorf("exit %d %v: %s", code, err, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var r latencyResult
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &r); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	p.Lat = append(p.Lat, r)
	return nil
}

func (b *bench) throughput(ctx context.Context, p *path, pipeline int) error {
	c0, err := b.cpu(ctx, p)
	if err != nil {
		return err
	}
	out, code, err := b.l.Exec(ctx, p.Client.ID, nil, "redis-benchmark",
		"-h", p.Target.Addr().String(), "-p", strconv.Itoa(int(p.Target.Port())), "-a", benchPassword,
		"-q", "-t", "set,get", "-n", strconv.Itoa(b.o.N), "-c", strconv.Itoa(b.o.Clients),
		"-P", strconv.Itoa(pipeline), "--csv")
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
	perReq := float64(c1-c0) / 1e3 / float64(2*b.o.N) // µs CPU per request
	if pipeline == 1 {
		p.SetP1, p.GetP1, p.CPUP1 = append(p.SetP1, rps["SET"]), append(p.GetP1, rps["GET"]), append(p.CPUP1, perReq)
	} else {
		p.SetP16, p.GetP16, p.CPUP16 = append(p.SetP16, rps["SET"]), append(p.GetP16, rps["GET"]), append(p.CPUP16, perReq)
	}
	return nil
}

// profile captures forwarder CPU profiles while redis-benchmark runs through the same-node route.
func (b *bench) profile(ctx context.Context) error {
	if err := os.MkdirAll(b.o.PprofDir, 0o755); err != nil {
		return err
	}
	p := b.paths[3]
	for _, pipe := range []int{1, 16} {
		file := filepath.Join(b.o.PprofDir, fmt.Sprintf("forwarder-P%d.pprof", pipe))
		errc := make(chan error, 1)
		go func() {
			resp, err := http.Get("http://" + b.fwdPprof + "/debug/pprof/profile?seconds=4")
			if err != nil {
				errc <- err
				return
			}
			defer resp.Body.Close()
			f, err := os.Create(file)
			if err != nil {
				errc <- err
				return
			}
			_, err = io.Copy(f, resp.Body)
			errc <- errors.Join(err, f.Close())
		}()
		time.Sleep(200 * time.Millisecond)
		// Enough requests to cover the profile window; not recorded as a run.
		saved := b.o.N
		b.o.N = saved * 3
		err := b.throughput(ctx, p, pipe)
		b.o.N = saved
		if pipe == 1 {
			p.SetP1, p.GetP1, p.CPUP1 = p.SetP1[:len(p.SetP1)-1], p.GetP1[:len(p.GetP1)-1], p.CPUP1[:len(p.CPUP1)-1]
		} else {
			p.SetP16, p.GetP16, p.CPUP16 = p.SetP16[:len(p.SetP16)-1], p.GetP16[:len(p.GetP16)-1], p.CPUP16[:len(p.CPUP16)-1]
		}
		if err != nil {
			return err
		}
		if err := <-errc; err != nil {
			return err
		}
		b.profiles = append(b.profiles, file)
	}
	return nil
}

// perConnection opens IdleConns idle authenticated connections through the deployed Redis proxy
// and through the forwarder and reports the memory each one costs.
func (b *bench) perConnection(ctx context.Context) error {
	n := b.o.IdleConns
	if n <= 0 {
		return nil
	}
	open := func(addr string) ([]*lab.Conn, error) {
		var cs []*lab.Conn
		for i := 0; i < n; i++ {
			c, err := lab.DialAuth(ctx, addr, benchPassword, 5*time.Second)
			if err != nil {
				for _, c := range cs {
					_ = c.Close()
				}
				return nil, err
			}
			cs = append(cs, c)
		}
		return cs, nil
	}
	closeAll := func(cs []*lab.Conn) {
		for _, c := range cs {
			_ = c.Close()
		}
	}
	s0, err := b.l.Stats(ctx, b.pB.ID)
	if err != nil {
		return err
	}
	cs, err := open(b.pB.Addr(6379).String())
	if err != nil {
		return err
	}
	time.Sleep(time.Second)
	s1, err := b.l.Stats(ctx, b.pB.ID)
	closeAll(cs)
	if err != nil {
		return err
	}
	b.perConn["Redis proxy container (cgroup memory: user + kernel socket memory)"] = (float64(s1.MemBytes) - float64(s0.MemBytes)) / float64(n)

	runtime.GC()
	time.Sleep(2 * time.Second)
	_, r0, _, f0 := b.procStat()
	g0 := b.goroutines()
	cs, err = open(b.same.String())
	if err != nil {
		return err
	}
	time.Sleep(time.Second)
	_, r1, _, f1 := b.procStat()
	g1 := b.goroutines()
	closeAll(cs)
	b.perConn[fwdPerConnKey] = (float64(r1) - float64(r0)) / float64(n)
	b.fdPerConn = float64(f1-f0) / float64(n)
	b.goroutine = [2]int{g0, g1}
	return nil
}

// measureChurn counts new connections and commands on the members over ChurnWindow.
func (b *bench) measureChurn(ctx context.Context, label string, routes int) error {
	type snap struct{ conns, role, info, auth float64 }
	read := func() (snap, error) {
		var s snap
		for _, m := range b.cl.Members {
			st, err := b.cl.Info(ctx, m, "stats")
			if err != nil {
				return s, err
			}
			cs, err := b.cl.Info(ctx, m, "commandstats")
			if err != nil {
				return s, err
			}
			v, _ := strconv.ParseFloat(lab.InfoField(st, "total_connections_received"), 64)
			s.conns += v
			calls := func(cmd string) float64 {
				f := lab.InfoField(cs, "cmdstat_"+cmd)
				f, _, _ = strings.Cut(strings.TrimPrefix(f, "calls="), ",")
				n, _ := strconv.ParseFloat(f, 64)
				return n
			}
			s.role += calls("role")
			s.info += calls("info")
			s.auth += calls("auth")
		}
		return s, nil
	}
	time.Sleep(2 * time.Second)
	a, err := read()
	if err != nil {
		return err
	}
	t0 := time.Now()
	time.Sleep(b.o.ChurnWindow)
	z, err := read()
	if err != nil {
		return err
	}
	secs := time.Since(t0).Seconds()
	members := float64(len(b.cl.Members))
	// read() itself opens two connections and sends two INFO and two AUTH per member.
	self := 2 * members
	b.churn[label+" new connections/s per member"] = (z.conns - a.conns - self) / secs / members
	b.churn[label+" ROLE/s per member"] = (z.role - a.role) / secs / members
	b.churn[label+" INFO/s per member"] = (z.info - a.info - self) / secs / members
	b.churn[label+" AUTH/s per member"] = (z.auth - a.auth - self) / secs / members
	b.churn[label+" sources"] = float64(routes)
	return nil
}

// idleAndDeadPeer: idle Pub/Sub survival and dead-subscriber reclaim, production timings.
func (b *bench) idleAndDeadPeer(ctx context.Context) error {
	w := b.o.DeadPeerWindow
	master := b.cl.Members[0]
	type dead struct {
		label, ch string
		net       lab.Net
		target    netip.AddrPort
		busy      bool
		ctr       *lab.Ctr
		gone      time.Duration
	}
	var ds []*dead
	for i := 1; i <= 3; i++ {
		ds = append(ds,
			&dead{label: "AFTER forwarder, idle subscriber", ch: fmt.Sprintf("dp-after-idle-%d", i), net: b.app, target: b.cross},
			&dead{label: "AFTER forwarder, subscriber receiving 2 msg/s", ch: fmt.Sprintf("dp-after-busy-%d", i), net: b.app, target: b.cross, busy: true})
	}
	ds = append(ds,
		&dead{label: "BEFORE Redis proxy as deployed (timeout 1h), idle subscriber", ch: "dp-before-idle", net: b.db, target: b.pB.Addr(6379)},
		&dead{label: "BEFORE Redis proxy as deployed (timeout 1h), subscriber receiving 2 msg/s", ch: "dp-before-busy", net: b.db, target: b.pB.Addr(6379), busy: true},
		&dead{label: "BEFORE Redis proxy with timeout cut to 3s, idle subscriber", ch: "dp-before3s-idle", net: b.db, target: b.pS.Addr(6379)})
	for _, d := range ds {
		c, err := b.l.Run(ctx, lab.Spec{
			Name: "dp-" + strings.TrimPrefix(d.ch, "dp-"), Image: "redis:7-alpine", Net: d.net,
			Cmd: []string{"redis-cli", "-h", d.target.Addr().String(), "-p", strconv.Itoa(int(d.target.Port())), "subscribe", d.ch},
			Env: []string{"REDISCLI_AUTH=" + benchPassword},
		})
		if err != nil {
			return err
		}
		d.ctr = c
	}
	for _, d := range ds {
		if err := lab.WaitFor(ctx, 20*time.Second, func() error {
			n, err := b.cl.NumSub(ctx, master, d.ch)
			if err == nil && n != 1 {
				err = fmt.Errorf("NUMSUB %s = %d", d.ch, n)
			}
			return err
		}); err != nil {
			return err
		}
	}
	// Idle survival, from this process: the 3 s proxy (stand-in for 1 h) and both forwarder routes.
	sub := func(addr, ch string) (*lab.Conn, error) {
		c, err := lab.DialAuth(ctx, addr, benchPassword, 2*time.Second)
		if err != nil {
			return nil, err
		}
		_ = c.C.SetDeadline(time.Now().Add(2 * time.Second))
		if v, err := c.Do("SUBSCRIBE", ch); err != nil || len(v.Arr) != 3 {
			_ = c.Close()
			return nil, fmt.Errorf("SUBSCRIBE %s: %v", addr, err)
		}
		_ = c.C.SetDeadline(time.Time{})
		return c, nil
	}
	oldSub, err := sub(b.pS.Addr(6379).String(), "idle-before")
	if err != nil {
		return err
	}
	defer oldSub.Close()
	newSubs := map[string]*lab.Conn{}
	for name, a := range map[string]netip.AddrPort{"same-node": b.same, "cross-node": b.cross} {
		c, err := sub(a.String(), "idle-after-"+name)
		if err != nil {
			return err
		}
		defer c.Close()
		newSubs[name] = c
	}
	for _, d := range ds {
		if err := b.l.Disconnect(ctx, d.net, d.ctr.ID); err != nil {
			return err
		}
	}
	start := time.Now()
	b.o.Logf("idle/dead-peer: %d subscribers cut off at %s; observing for %v", len(ds), start.Format("15:04:05"), w)
	oldDone := make(chan time.Duration, 1)
	go func() {
		_ = oldSub.C.SetReadDeadline(start.Add(w))
		_, err := oldSub.Read()
		if err != nil && !isTimeout(err) {
			oldDone <- time.Since(start)
			return
		}
		oldDone <- -1
	}()
	pending := len(ds)
	for time.Since(start) < w && pending > 0 {
		for _, d := range ds {
			if d.busy && d.gone == 0 {
				_, _ = b.cl.Do(ctx, master, "PUBLISH", d.ch, "x")
			}
		}
		for _, d := range ds {
			if d.gone != 0 {
				continue
			}
			if n, err := b.cl.NumSub(ctx, master, d.ch); err == nil && n == 0 {
				d.gone = time.Since(start)
				pending--
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if rem := w - time.Since(start); rem > 0 {
		time.Sleep(rem)
	}
	for _, d := range ds {
		if d.gone == 0 {
			b.dead = append(b.dead, fmt.Sprintf("%s|not reclaimed within %v (NUMSUB still 1)", d.label, w))
		} else {
			b.dead = append(b.dead, fmt.Sprintf("%s|%.1f s", d.label, d.gone.Seconds()))
		}
	}
	if d := <-oldDone; d > 0 {
		b.idle = append(b.idle, fmt.Sprintf("BEFORE Redis proxy (timeout cut to 3s; deployed: 1h)|closed by the proxy after %.1f s", d.Seconds()))
	} else {
		b.idle = append(b.idle, "BEFORE Redis proxy (timeout cut to 3s)|still open (unexpected)")
	}
	for name, c := range newSubs {
		if _, err := b.cl.Do(ctx, master, "PUBLISH", "idle-after-"+name, "hello"); err != nil {
			return err
		}
		_ = c.C.SetReadDeadline(time.Now().Add(3 * time.Second))
		v, err := c.Read()
		if err != nil || len(v.Arr) != 3 || v.Arr[2].Str != "hello" {
			b.idle = append(b.idle, fmt.Sprintf("AFTER forwarder, %s route|LOST after %.0f s idle (%v)", name, time.Since(start).Seconds(), err))
		} else {
			b.idle = append(b.idle, fmt.Sprintf("AFTER forwarder, %s route|alive after %.0f s idle; received a PUBLISH", name, time.Since(start).Seconds()))
		}
	}
	for _, d := range ds {
		_ = b.l.Remove(ctx, d.ctr.ID)
	}
	return nil
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// failovers runs FailoverRuns FAILOVER TO hand-overs (alternating direction) and measures,
// for every path at once, when its sessions on the old primary close and when new
// connections reach the new master.
func (b *bench) failovers(ctx context.Context) error {
	targets := []struct {
		name string
		addr netip.AddrPort
	}{
		{"same-node · BEFORE Redis proxy (as deployed)", b.pB.Addr(6379)},
		{"same-node · AFTER agent forwarder", b.same},
		{"cross-node · BEFORE envproxy → Redis proxy (as deployed)", b.eA.Addr(6379)},
		{"cross-node · AFTER agent forwarder", b.cross},
	}
	b.foOrder = []string{"Redis itself (new master reports ROLE master)"}
	for _, t := range targets {
		b.foOrder = append(b.foOrder, t.name)
	}
	from, to := b.cl.Members[0], b.cl.Members[1]
	for r := 0; r < b.o.FailoverRuns; r++ {
		b.o.Logf("failover %d/%d: %s -> %s", r+1, b.o.FailoverRuns, from.Name, to.Name)
		newID, err := b.cl.RunID(ctx, to)
		if err != nil {
			return err
		}
		sessions := map[string][]*lab.Conn{}
		for _, t := range targets {
			for i := 0; i < 3; i++ {
				c, err := lab.DialAuth(ctx, t.addr.String(), benchPassword, 2*time.Second)
				if err != nil {
					return err
				}
				if err := c.Send("SUBSCRIBE", "fo"); err != nil {
					return err
				}
				if _, err := c.Read(); err != nil {
					return err
				}
				sessions[t.name] = append(sessions[t.name], c)
			}
		}
		var mu sync.Mutex
		res := map[string]*foSample{}
		var wg sync.WaitGroup
		start := time.Now()
		if err := b.cl.Failover(ctx, from, to); err != nil {
			return err
		}
		const limit = 10 * time.Second
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := &foSample{Closed: -1, First: -1, Stable: -1}
			_ = lab.WaitFor(ctx, limit, func() error {
				v, err := b.cl.Do(ctx, to, "ROLE")
				if err == nil && (len(v.Arr) == 0 || v.Arr[0].Str != "master") {
					err = errors.New("not yet")
				}
				return err
			})
			s.First = time.Since(start)
			s.Stable = s.First
			mu.Lock()
			res[b.foOrder[0]] = s
			mu.Unlock()
		}()
		for _, t := range targets {
			s := &foSample{Closed: -1, First: -1, Stable: -1}
			mu.Lock()
			res[t.name] = s
			mu.Unlock()
			for _, c := range sessions[t.name] {
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer c.Close()
					_ = c.C.SetReadDeadline(start.Add(limit))
					for {
						if _, err := c.Read(); err != nil {
							if !isTimeout(err) {
								d := time.Since(start)
								mu.Lock()
								if d > s.Closed {
									s.Closed = d
								}
								mu.Unlock()
							} else {
								mu.Lock()
								s.Closed = limit + time.Millisecond // marks "not closed"
								mu.Unlock()
							}
							return
						}
					}
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				streak := 0
				var streakStart time.Duration
				for time.Since(start) < limit {
					id, role, err := lab.RunIDVia(ctx, t.addr.String(), benchPassword, 300*time.Millisecond)
					now := time.Since(start)
					if err == nil && id == newID && role == "master" {
						mu.Lock()
						if s.First < 0 {
							s.First = now
						}
						mu.Unlock()
						if streak == 0 {
							streakStart = now
						}
						streak++
						if streak >= 20 {
							mu.Lock()
							s.Stable = streakStart
							mu.Unlock()
							return
						}
					} else {
						streak = 0
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
		}
		wg.Wait()
		for _, name := range b.foOrder {
			b.failover[name] = append(b.failover[name], *res[name])
		}
		if err := b.cl.WaitSettled(ctx, to); err != nil {
			return err
		}
		time.Sleep(3 * time.Second)
		from, to = to, from
	}
	return nil
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	slices.Sort(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}
