// berth-otel is the optional isolated OpenTelemetry ingestion, redaction,
// RED aggregation, trace retention and egress-batching plugin, never linked into berth-agent.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/http2"

	"github.com/evumi/berth/internal/otelengine"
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
	listenFD := fs.Int("listen-fd", -1, "inherited private Unix listener")
	egressFD := fs.Int("egress-fd", -1, "inherited pre-connected Unix socket to berth-agent egress relay")
	_ = fs.Parse(os.Args[2:])
	if *listenFD < 3 || os.Geteuid() == 0 {
		os.Exit(1)
	}
	harden()

	lf := os.NewFile(uintptr(*listenFD), "otel-listener")
	ln, err := net.FileListener(lf)
	_ = lf.Close()
	if err != nil {
		os.Exit(1)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	var egressClient *http.Client
	var egressConn net.Conn
	var egressTr *h2ConnTransport
	if *egressFD >= 3 {
		ef := os.NewFile(uintptr(*egressFD), "otel-egress")
		c, cerr := net.FileConn(ef)
		_ = ef.Close()
		if cerr != nil {
			_ = ln.Close()
			os.Exit(1)
		}
		egressConn = c
		egressTr, err = newEgressTransportFromConn(c, cancel)
		if err != nil {
			_ = c.Close()
			_ = ln.Close()
			os.Exit(1)
		}
		egressClient = &http.Client{
			Transport: egressTr,
			Timeout:   20 * time.Second,
		}
	}

	// Register egressConn.Close BEFORE eng.Close so LIFO shuts down eng workers first.
	if egressConn != nil {
		defer egressConn.Close()
	}
	var healthCheck func() error
	if egressTr != nil {
		healthCheck = egressTr.healthy
	}
	eng := otelengine.New(ctx, otelengine.Config{
		Version:      version,
		EgressClient: egressClient,
		HealthCheck:  healthCheck,
	})
	defer eng.Close()

	// Watch the single inherited h2c egress fd: if it closes/GOAWAYs, cancel ctx so
	// berth-otel exits cleanly and berth-agent restarts it with a fresh --egress-fd 4.
	if egressTr != nil {
		go func() {
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					egressTr.checkDead()
				}
			}
		}()
	}

	srv := &http.Server{
		Handler:           eng.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		os.Exit(1)
	}
}

type h2ConnTransport struct {
	cc     *http2.ClientConn
	onDead func()
	once   sync.Once
}

func (t *h2ConnTransport) healthy() error {
	if t == nil || t.cc == nil {
		return nil
	}
	st := t.cc.State()
	if st.Closed || st.Closing {
		return errors.New("egress h2c connection closed")
	}
	return nil
}

func (t *h2ConnTransport) checkDead() {
	if t.healthy() != nil && t.onDead != nil {
		t.once.Do(t.onDead)
	}
}

func (t *h2ConnTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.cc.RoundTrip(req)
	if err != nil {
		t.checkDead()
	}
	return resp, err
}

func newEgressTransportFromConn(conn net.Conn, onDead func()) (*h2ConnTransport, error) {
	tr := &http2.Transport{AllowHTTP: true}
	cc, err := tr.NewClientConn(conn)
	if err != nil {
		return nil, err
	}
	return &h2ConnTransport{cc: cc, onDead: onDead}, nil
}

// newEgressClientFromConn multiplexes HTTP/2 (h2c) requests over a single pre-connected
// Unix socket fd inherited before chroot + CLONE_NEWNET isolation.
func newEgressClientFromConn(conn net.Conn) (*http.Client, error) {
	tr, err := newEgressTransportFromConn(conn, nil)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport: tr,
		Timeout:   20 * time.Second,
	}, nil
}
