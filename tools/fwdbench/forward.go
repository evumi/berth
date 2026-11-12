package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof" // -pprof
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/tools/fwdbench/lab"
)

type routeFlags []string

func (r *routeFlags) String() string     { return strings.Join(*r, " ") }
func (r *routeFlags) Set(v string) error { *r = append(*r, v); return nil }

// forwardCmd serves Redis routes until SIGINT/SIGTERM, printing "ready" once listening.
func forwardCmd(args []string) error {
	fs := flag.NewFlagSet("forward", flag.ExitOnError)
	var routes routeFlags
	fs.Var(&routes, "route", "`name|listen|member,member,...` (first member = recorded primary); repeatable")
	var t netfwd.Timing
	fs.DurationVar(&t.KeepAliveIdle, "keepalive-idle", 0, "TCP keepalive idle (0: netfwd default 30s)")
	fs.DurationVar(&t.KeepAliveInterval, "keepalive-interval", 0, "TCP keepalive interval (0: 10s)")
	fs.IntVar(&t.KeepAliveCount, "keepalive-count", 0, "TCP keepalive probes (0: 3)")
	fs.DurationVar(&t.UserTimeout, "user-timeout", 0, "TCP_USER_TIMEOUT (0: 60s)")
	fs.DurationVar(&t.ProbeInterval, "probe-interval", 0, "ROLE probe interval (0: 250ms)")
	var tlsRoutes routeFlags
	fs.Var(&tlsRoutes, "tls-route", "`name|listen|member,...` terminating TLS with -cert/-key (the dataplane's external port route); repeatable")
	certFile := fs.String("cert", "", "TLS certificate PEM file for -tls-route")
	keyFile := fs.String("key", "", "TLS key PEM file for -tls-route")
	pprofAddr := fs.String("pprof", "", "serve net/http/pprof on this address")
	verbose := fs.Bool("v", false, "log at debug level to stderr")
	_ = fs.Parse(args)
	if len(routes)+len(tlsRoutes) == 0 {
		return errors.New("forward: no -route")
	}
	var certPEM, keyPEM []byte
	if len(tlsRoutes) > 0 {
		var err error
		if certPEM, err = os.ReadFile(*certFile); err != nil {
			return fmt.Errorf("forward: -cert: %w", err)
		}
		if keyPEM, err = os.ReadFile(*keyFile); err != nil {
			return fmt.Errorf("forward: -key: %w", err)
		}
	}
	pw := os.Getenv("FWDBENCH_PROBE_PASSWORD")
	var specs []netfwd.RouteSpec
	all := append([]string(nil), routes...)
	all = append(all, tlsRoutes...)
	for i, r := range all {
		parts := strings.Split(r, "|")
		if len(parts) != 3 {
			return fmt.Errorf("forward: bad -route %q", r)
		}
		ln, err := netip.ParseAddrPort(parts[1])
		if err != nil {
			return fmt.Errorf("forward: route %s: %w", parts[0], err)
		}
		var members []netip.AddrPort
		for m := range strings.SplitSeq(parts[2], ",") {
			a, err := netip.ParseAddrPort(m)
			if err != nil {
				return fmt.Errorf("forward: route %s: %w", parts[0], err)
			}
			members = append(members, a)
		}
		spec := netfwd.RouteSpec{
			Key: "bench|" + parts[0] + "|6379", Env: "bench", Listen: ln,
			Redis: &netfwd.RedisSpec{Members: members, User: lab.ProbeUser, Password: pw, Primary: members[0]},
		}
		if i >= len(routes) {
			spec.Key = "ext|bench|" + parts[0]
			spec.TLS = &netfwd.TLSSpec{CertPEM: certPEM, KeyPEM: keyPEM}
		}
		specs = append(specs, spec)
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if *pprofAddr != "" {
		srv := &http.Server{Addr: *pprofAddr, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = srv.ListenAndServe() }()
	}
	f := netfwd.New(netfwd.Config{Timing: t, Log: log})
	defer f.Close()
	if err := f.Apply(specs); err != nil {
		return err
	}
	fmt.Println("ready")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	return nil
}
