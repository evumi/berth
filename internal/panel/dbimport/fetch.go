package dbimport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/evumi/berth/internal/panel/outbound"
)

// The URL source is tenant input the panel itself dials, so it must never reach the panel's
// own network: loopback, private ranges, the node mesh (CGNAT), link-local (cloud metadata),
// reserved space, or the panel host's own addresses. The guard runs on every dial after DNS,
// including redirects and names that rebind between two dials; redirect targets are also
// checked before they are followed, for a clear error.

// maxRedirects bounds the redirect chain of a URL source.
const maxRedirects = 5

// stallLimit ends a download that delivered nothing for this long.
const stallLimit = 5 * time.Minute

// ErrPrivateURL is what users see for a URL that resolves to a refused address.
var ErrPrivateURL = &InputError{Field: "url", Msg: "the URL resolves to a private, local or reserved address", Code: "url_not_allowed"}

// forbiddenHeaders are request headers a user may not set: they change how the request is
// framed or routed, not how it is authorized.
var forbiddenHeaders = map[string]bool{
	"host": true, "content-length": true, "transfer-encoding": true, "connection": true, "upgrade": true, "te": true,
	"trailer": true, "keep-alive": true, "proxy-authorization": true, "proxy-connection": true, "expect": true, "range": true,
}

// validateURL checks a user URL and returns it parsed with the safe form kept in history:
// scheme, host and path only (no user info, query or fragment, which often carry tokens).
func validateURL(raw string) (*url.URL, string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	switch {
	case err != nil || u.Host == "" || u.Opaque != "":
		return nil, "", &InputError{Field: "url", Msg: "url must be an http(s) URL"}
	case u.Scheme != "https" && u.Scheme != "http":
		return nil, "", &InputError{Field: "url", Msg: "url must start with https:// or http://"}
	case u.User != nil:
		return nil, "", &InputError{Field: "url", Msg: "put credentials in the auth header, not in the URL"}
	case len(raw) > 4096:
		return nil, "", &InputError{Field: "url", Msg: "url is too long"}
	}
	if p := u.Port(); p != "" {
		if _, err := netip.ParseAddrPort("127.0.0.1:" + p); err != nil {
			return nil, "", &InputError{Field: "url", Msg: "url has an invalid port"}
		}
	}
	safe := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
	return u, safe.String(), nil
}

// validateHeader checks the optional auth header of a URL source.
func validateHeader(name, value string) error {
	if name == "" && value == "" {
		return nil
	}
	if name == "" {
		name = "Authorization"
	}
	if !httpguts.ValidHeaderFieldName(name) || forbiddenHeaders[strings.ToLower(name)] || len(name) > 128 {
		return &InputError{Field: "header_name", Msg: "header_name must be a valid HTTP header name such as Authorization"}
	}
	if value == "" || !httpguts.ValidHeaderFieldValue(value) || len(value) > 8192 {
		return &InputError{Field: "header_value", Msg: "header_value must be a single-line value of at most 8 KiB"}
	}
	return nil
}

// fileNameOf is the last path segment of a URL, or "download".
func fileNameOf(u *url.URL) string {
	name := path.Base(u.Path)
	if name == "/" || name == "." || name == "" {
		return "download"
	}
	return cleanName(name)
}

// guard decides which addresses a download may connect to.
type guard struct {
	allowPrivate bool
	local        func() []netip.Addr
	// allowIP replaces the public-address rule (tests serve from loopback).
	allowIP func(ip netip.Addr, port int) bool
}

func (g guard) allowed(ip netip.Addr, port int) bool {
	switch {
	case g.allowPrivate:
		return true
	case g.allowIP != nil:
		return g.allowIP(ip, port)
	}
	return outbound.PublicGuard{LocalAddrs: g.local}.Allowed(ip, port)
}

func (g guard) control(network, address string, c syscall.RawConn) error {
	if g.allowPrivate {
		return nil
	}
	if g.allowIP != nil {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !g.allowIP(ap.Addr(), int(ap.Port())) {
			return outbound.ErrPrivateAddress
		}
		return nil
	}
	return outbound.PublicGuard{LocalAddrs: g.local}.Control(network, address, c)
}

// checkHost resolves host and refuses it when any answer is not allowed.
func (g guard) checkHost(ctx context.Context, lookup func(context.Context, string) ([]netip.Addr, error), u *url.URL) error {
	if g.allowPrivate {
		return nil
	}
	port := 443
	if u.Scheme == "http" {
		port = 80
	}
	if p := u.Port(); p != "" {
		fmt.Sscan(p, &port)
	}
	host := u.Hostname()
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		ips, err = lookup(ctx, host)
		if err != nil {
			return &InputError{Field: "url", Msg: "the URL's host name does not resolve", Code: "url_unresolved"}
		}
	}
	if len(ips) == 0 {
		return &InputError{Field: "url", Msg: "the URL's host name does not resolve", Code: "url_unresolved"}
	}
	for _, ip := range ips {
		if !g.allowed(ip, port) {
			return ErrPrivateURL
		}
	}
	return nil
}

// newClient builds the download client. The auth header is set by the caller on the first
// request only; redirects to another host drop it (Go drops Authorization and Cookie itself,
// but not custom names such as X-Api-Key).
func (g guard) newClient(lookup func(context.Context, string) ([]netip.Addr, error), headerName string) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: g.control}
	tr := &http.Transport{
		Proxy:                 nil, // a proxy would bypass the address check
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		MaxIdleConns:          2,
		IdleConnTimeout:       30 * time.Second,
		DisableCompression:    true, // the dump's bytes as stored, not a transparently gunzipped body
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return &InputError{Field: "url", Msg: "the URL redirects too often"}
			}
			if req.URL.Scheme != "https" && req.URL.Scheme != "http" || req.URL.User != nil {
				return &InputError{Field: "url", Msg: "the URL redirects to an unsupported location"}
			}
			if via[0].URL.Scheme == "https" && req.URL.Scheme == "http" {
				return &InputError{Field: "url", Msg: "the URL redirects from https to plain http"}
			}
			if !strings.EqualFold(req.URL.Host, via[0].URL.Host) && headerName != "" {
				req.Header.Del(headerName)
			}
			return g.checkHost(req.Context(), lookup, req.URL)
		},
	}
}

// fetchError turns a client error into a message safe to show and store: no URL (its query
// may hold a signature), no header, no resolved address.
func fetchError(err error) error {
	if ie, ok := errors.AsType[*InputError](err); ok {
		return ie
	}
	if errors.Is(err, outbound.ErrPrivateAddress) {
		return ErrPrivateURL
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("the download timed out")
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return errors.New("the URL's host name does not resolve")
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return fmt.Errorf("the download failed: %s error", opErr.Op)
	}
	msg := err.Error()
	if ue, ok := errors.AsType[*url.Error](err); ok {
		msg = ue.Err.Error()
	}
	for _, s := range []string{"x509:", "tls:", "certificate"} {
		if strings.Contains(msg, s) {
			return errors.New("the download failed: the server's TLS certificate is not valid")
		}
	}
	return errors.New("the download failed: the connection was interrupted")
}
