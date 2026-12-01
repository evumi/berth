package dataplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"syscall"

	"github.com/evumi/berth/internal/agent/handover"
	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agent/vipdns"
	"github.com/evumi/berth/internal/selfupdate"
)

// Host resolver files: names the DNS does not answer go to the host's resolvers.
const (
	resolvConf        = "/etc/resolv.conf"
	systemdResolvConf = "/run/systemd/resolve/resolv.conf"
)

// dnsProbeAddr is where the dataplane checks at start that it can serve DNS on port 53: a
// wildcard :53 listener of another resolver (dnsmasq, a DNS server) would take every bridge
// gateway too.
var dnsProbeAddr = netip.MustParseAddr("127.0.0.2")

// MainConfig configures `berth-agent dataplane`.
type MainConfig struct {
	DataDir string
	Socket  string // default <DataDir>/dataplane.sock
	Version string
	Log     *slog.Logger
	// DNSPort serves the gateway DNS on another port (tests; 0: 53, which needs root).
	DNSPort int
	// Timing tunes the forwarders (tests).
	Timing netfwd.Timing
}

// Main runs the dataplane until ctx ends (SIGTERM: everything closes, so a stop of the unit
// drops the forwarded connections) or an upgrade re-executes it.
func Main(ctx context.Context, cfg MainConfig) error {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	if cfg.Socket == "" {
		cfg.Socket = filepath.Join(cfg.DataDir, SocketName)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.Socket), 0o700); err != nil {
		return err
	}
	exe, err := selfupdate.Executable()
	if err != nil {
		return fmt.Errorf("locate the binary: %w", err)
	}
	running, _ := fileID("/proc/self/exe")
	stale := func() bool {
		cur, err := fileID(exe)
		return err == nil && running != (devIno{}) && cur != running
	}
	dcfg := vipdns.Config{Port: cfg.DNSPort, Log: log,
		Upstreams: func() []string { return vipdns.HostUpstreams(resolvConf, systemdResolvConf) }}
	upgrade := make(chan struct{})
	scfg := ServerConfig{Version: cfg.Version, Log: log, DNS: dcfg, Timing: cfg.Timing, Stale: stale,
		Upgrade: func() { close(upgrade) }}
	if !handover.Supported {
		scfg.Upgrade = nil
	}
	if cfg.DNSPort == 0 && os.Geteuid() != 0 {
		scfg.NotReady = "the dataplane does not run as root, so it cannot listen on port 53 or bind listeners to bridges"
	}
	// Sockets the previous dataplane binary handed over (an upgrade).
	type taken struct {
		name  string
		files []*os.File
		state []byte
	}
	var inherited []taken
	for _, name := range []string{BundleForwarder, BundleExternal, BundlePublicTCP, BundleDNS} {
		if files, state, ok := handover.Take(name); ok {
			inherited = append(inherited, taken{name, files, state})
		}
	}
	handover.CloseUnused()
	if scfg.NotReady == "" && len(inherited) == 0 && cfg.DNSPort == 0 {
		scfg.Probe = func() (bool, error) { return dnsProbe(dcfg) }
	}
	srv := NewServer(scfg)
	for _, t := range inherited {
		if err := srv.Restore(t.name, t.files, t.state); err != nil {
			log.Warn("dataplane: handover", "bundle", t.name, "err", err)
		}
	}
	if len(inherited) > 0 {
		log.Info("dataplane: sockets taken over from the previous binary", "sessions", srv.status().Sessions)
	}
	if why := srv.notReady(); why != "" {
		log.Warn("dataplane cannot serve; the agent keeps HAProxy envproxies", "reason", why, "retrying", srv.probing.Load())
	}
	ln, err := ListenSocket(cfg.Socket)
	if err != nil {
		srv.Close()
		return err
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	log.Info("dataplane serving", "socket", cfg.Socket, "pid", os.Getpid(), "version", cfg.Version)
	select {
	case <-ctx.Done():
		_ = ln.Close()
		srv.CloseConns()
		srv.Close()
		<-served
		return nil
	case <-upgrade:
	}
	// Upgrade: stop answering, hand everything to the binary on disk, exec it in place.
	_ = ln.Close()
	srv.CloseConns()
	<-served
	files, states, herr := srv.Handoff()
	if herr != nil {
		log.Warn("dataplane upgrade: handover incomplete", "err", herr)
	}
	for name, fs := range files {
		if err := handover.Stash(name, fs, states[name]); err != nil {
			for _, f := range fs {
				_ = f.Close()
			}
			log.Warn("dataplane upgrade: bundle not passed on; its connections close", "bundle", name, "err", err)
		}
	}
	log.Info("dataplane: re-executing the new binary", "path", exe)
	err = handover.Exec(exe)
	// Exec returns only on failure, after closing what it would have passed.
	return fmt.Errorf("dataplane upgrade: exec %s: %w", exe, err)
}

// dnsProbe is the start-up check that DNS can be served, with whether a failure passes on its
// own. EADDRNOTAVAIL does: the probe address is loopback, and a node that is still booting may
// not have configured it yet (2026-11-26: a dataplane that started then stayed not ready for
// good, and the node's containers lost their DNS and virtual IPs until someone restarted it).
// Another resolver holding port 53 does not: that takes an operator.
func dnsProbe(cfg vipdns.Config) (again bool, err error) {
	if err = probeDNS(cfg); err == nil {
		return false, nil
	}
	return errors.Is(err, syscall.EADDRNOTAVAIL), fmt.Errorf("DNS on port 53: %w", err)
}

// probeDNS opens and closes a listener on dnsProbeAddr:53.
func probeDNS(cfg vipdns.Config) error {
	s := vipdns.New(cfg)
	defer s.Close()
	err := s.Apply(map[string]vipdns.Network{"probe": {Gateways: []netip.Addr{dnsProbeAddr}}})
	if cerr := s.Apply(map[string]vipdns.Network{}); err == nil && cerr != nil {
		err = cerr
	}
	return err
}

type devIno struct{ dev, ino uint64 }

// fileID identifies the file at p (following links: /proc/self/exe is the running image even
// after its path was replaced).
func fileID(p string) (devIno, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(p, &st); err != nil {
		return devIno{}, err
	}
	return devIno{uint64(st.Dev), st.Ino}, nil //nolint:unconvert // Dev is uint32 on some platforms
}
