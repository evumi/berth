// Package outbound makes HTTP calls to addresses users choose (webhook URLs and similar)
// without letting those calls reach the panel's own network.
package outbound

import (
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"time"
)

var (
	ErrPrivateAddress = errors.New("target resolves to a private or local address")
	ErrTooLarge       = errors.New("response body too large")
)

// Options tunes Client.
type Options struct {
	// Timeout covers a whole request and the TLS handshake.
	Timeout time.Duration
	// NoRedirects returns 3xx responses unfollowed: a redirect could point at an internal address.
	NoRedirects bool
	// AllowPrivate skips the dial guard. Only for tests that serve from loopback.
	AllowPrivate bool
}

// Client returns an HTTP client for user-supplied URLs. It never uses an environment proxy, and
// unless AllowPrivate is set it refuses connections to internal addresses.
func Client(opts Options) *http.Client {
	dialer := &net.Dialer{Timeout: opts.Timeout}
	if !opts.AllowPrivate {
		dialer.Control = DenyPrivate
	}
	c := &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: opts.Timeout,
			MaxIdleConns:        10,
			IdleConnTimeout:     30 * time.Second,
		},
		Timeout: opts.Timeout,
	}
	if opts.NoRedirects {
		c.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return c
}

// DenyPrivate is a net.Dialer.Control hook. It runs after DNS resolution, so a hostname that
// resolves to an internal address (or rebinds to one) is refused too.
func DenyPrivate(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() || isCGNAT(ip) {
		return ErrPrivateAddress
	}
	return nil
}

// isCGNAT covers 100.64.0.0/10, which is also the node mesh range.
func isCGNAT(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4[0] == 100 && v4[1]&0xc0 == 64
}

// ReadLimited reads all of r and fails with ErrTooLarge if it holds more than limit bytes.
func ReadLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, ErrTooLarge
	}
	return b, nil
}
