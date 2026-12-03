// berth-waf is an optional, separately distributed request inspection process.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/wafengine"
	"github.com/evumi/berth/internal/wafwire"
)

var version = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println(version)
		return
	}
	if len(os.Args) < 2 || os.Args[1] != "serve" {
		fmt.Fprintln(os.Stderr, "usage: berth-waf serve --listen-fd 3")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	fd := fs.Int("listen-fd", -1, "inherited private listener")
	_ = fs.Parse(os.Args[2:])
	if *fd < 3 || os.Geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "WAF requires an inherited listener and a non-root identity")
		os.Exit(1)
	}
	harden()
	f := os.NewFile(uintptr(*fd), "waf-listener")
	ln, err := net.FileListener(f)
	_ = f.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid WAF listener")
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	engine := wafengine.New(version, wafwire.Concurrency(runtime.GOMAXPROCS(0)))
	defer engine.Close()
	go func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				engine.Reap()
			}
		}
	}()
	s := &http.Server{Handler: engine.Handler(), ReadHeaderTimeout: time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10, ErrorLog: log.New(os.Stderr, "waf: ", 0)}
	go func() {
		<-ctx.Done()
		c, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = s.Shutdown(c)
	}()
	if err := s.Serve(ln); err != nil && err != http.ErrServerClosed {
		fmt.Fprintln(os.Stderr, "WAF server stopped")
		os.Exit(1)
	}
}
