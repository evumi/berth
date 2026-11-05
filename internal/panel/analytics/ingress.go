package analytics

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/core"
)

// IngressNodes lists the connected ingress nodes (the scheduler's view, as routing uses it).
type IngressNodes interface {
	IngressNodes(ctx context.Context) ([]core.Node, error)
}

// The ingress serves TLS on the default port only; a variable so tests can listen elsewhere.
var ingressPort = "443"

var errNoIngress = errors.New("no ingress node is connected")

// NewIngressClient reaches managed Evumi instances through Berth's own ingress. Every connection
// is dialed to a connected ingress node's backend address (loopback on a single node, its mesh
// IP otherwise), trying the next node when one does not answer, but the TLS handshake uses the
// request host as SNI and certificate name, so the ingress routes the request to the domain's
// service exactly as for a browser. No public DNS is consulted and redirects are not followed.
func NewIngressClient(nodes IngressNodes) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DialTLSContext: func(ctx context.Context, _, target string) (net.Conn, error) {
				host, _, err := net.SplitHostPort(target)
				if err != nil {
					return nil, err
				}
				raw, err := dialIngress(ctx, dialer, nodes)
				if err != nil {
					return nil, err
				}
				conn := tls.Client(raw, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
				if err := conn.HandshakeContext(ctx); err != nil {
					_ = raw.Close()
					return nil, err
				}
				return conn, nil
			},
			IdleConnTimeout: 30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func dialIngress(ctx context.Context, dialer *net.Dialer, nodes IngressNodes) (net.Conn, error) {
	list, err := nodes.IngressNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("ingress nodes: %w", err)
	}
	errs := []error{errNoIngress}
	for _, n := range list {
		if n.BackendIP == "" {
			continue
		}
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(n.BackendIP, ingressPort))
		if err == nil {
			return conn, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}
