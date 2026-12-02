// Command berth-builder is the on-demand build helper process spawned by berth-agent.
// It owns BuildKit, Railpack and go-git so the long-lived berth-agent stays lean and
// non-build or idle nodes pay zero builder memory.
//
//	berth-builder serve --listen-fd 3 --callback-sock PATH [--json-logs]
//	berth-builder __berth-plan-worker
//	berth-builder version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/evumi/berth/internal/agent/build"
)

var version = "dev"

func main() {
	// Builds and Railpack planning burst transiently; a soft limit returns heap to the OS
	// between builds before the process exits on idle.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(256 << 20)
	}
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case build.PlanWorkerCommand:
		err = build.RunPlanWorker(os.Stdin, os.Stdout)
	case "serve":
		err = runServe(ctx, os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "berth-builder:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: berth-builder serve|version [flags]")
}

func runServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listenFD := fs.Int("listen-fd", 3, "inherited Unix listener file descriptor")
	callbackSock := fs.String("callback-sock", "", "Unix socket path for berth-agent callbacks")
	jsonLogs := fs.Bool("json-logs", false, "log as JSON")
	_ = fs.Parse(args)

	if *listenFD < 3 {
		return errors.New("--listen-fd must be >= 3")
	}
	f := os.NewFile(uintptr(*listenFD), "builder-listen")
	if f == nil {
		return errors.New("invalid --listen-fd")
	}
	ln, err := net.FileListener(f)
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("listen fd %d: %w", *listenFD, err)
	}
	defer ln.Close()

	var log *slog.Logger
	if *jsonLogs {
		log = slog.New(slog.NewJSONHandler(os.Stderr, nil))
	} else {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	srv := newServer(ln, *callbackSock, version, log.With("component", "builder"))
	return srv.run(ctx)
}
