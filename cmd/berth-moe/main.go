// berth-moe is the optional isolated JavaScript executor, never linked into agents.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/moeruntime"
	"github.com/evumi/berth/internal/moewire"
)

var version = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println(version)
		return
	}
	if len(os.Args) < 2 || os.Args[1] != "serve" {
		os.Exit(2)
	}
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	fd := fs.Int("listen-fd", -1, "inherited private listener")
	_ = fs.Parse(os.Args[2:])
	if *fd < 3 || os.Geteuid() == 0 {
		os.Exit(1)
	}
	harden()
	f := os.NewFile(uintptr(*fd), "moe-listener")
	ln, err := net.FileListener(f)
	_ = f.Close()
	if err != nil {
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	slots := min(max(runtime.GOMAXPROCS(0)*8, 16), 64)
	handler := moewire.NewHandler(version, slots, func(ctx context.Context, r moewire.Request) (json.RawMessage, string) {
		// A broken compiler or VM must not keep a tenant execution slot forever.
		// Kill only this isolated worker; the supervisor applies restart backoff.
		watchdog := time.AfterFunc(2*time.Second, func() { os.Exit(1) })
		defer watchdog.Stop()
		out, err := moeruntime.Execute(ctx, r.Kind, r.Source, r.Input, moeruntime.Limits(r.Limits))
		if err == nil {
			return out, ""
		}
		if e, ok := errors.AsType[*moeruntime.Error](err); ok {
			return nil, e.Code
		}
		return nil, "internal"
	})
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: 2 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 4096, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		os.Exit(1)
	}
}
