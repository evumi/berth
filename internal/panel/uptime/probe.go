package uptime

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/store"
)

// Probe limits.
const (
	maxRedirects   = 5
	maxBodyRead    = 64 << 10 // bytes searched for the keyword
	maxHeaderBytes = 64 << 10
	userAgent      = "Berth-Uptime/1"
)

// Error classes of failed checks.
const (
	ErrTimeout  = "timeout"
	ErrDNS      = "dns"
	ErrConnect  = "connect"
	ErrTLS      = "tls"
	ErrBlocked  = "blocked"
	ErrRedirect = "redirect"
	ErrStatus   = "status"
	ErrKeyword  = "keyword"
	ErrOther    = "error"
)

var errRedirect = errors.New("redirect refused")

func errNotFoundEnv(id string) error { return fmt.Errorf("environment %s: %w", id, core.ErrNotFound) }

type prober struct {
	cfg    Config
	client *http.Client

	mu       sync.Mutex
	inFlight map[string]bool
}

func newProber(cfg Config) *prober {
	d := &net.Dialer{Timeout: 30 * time.Second}
	switch {
	case cfg.control != nil:
		d.Control = cfg.control
	case !cfg.AllowPrivate:
		d.Control = cfg.Guard.Control // after DNS, on every dial: redirects and rebinding included
	}
	tr := &http.Transport{
		Proxy:                  nil,
		DialContext:            d.DialContext,
		TLSHandshakeTimeout:    10 * time.Second,
		DisableKeepAlives:      true, // every probe dials (and is checked) anew
		MaxResponseHeaderBytes: maxHeaderBytes,
		ForceAttemptHTTP2:      true,
	}
	c := &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return errRedirect
			}
			if (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.User != nil {
				return errRedirect
			}
			return nil
		},
	}
	return &prober{cfg: cfg, client: c, inFlight: map[string]bool{}}
}

// Run probes due monitors until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(m.cfg.Tick)
	defer t.Stop()
	sem := make(chan struct{}, m.cfg.Concurrency)
	// One org's share of sem: monitors that take their whole timeout leave a quarter of the
	// slots to the other orgs.
	share := max(1, m.cfg.Concurrency*3/4)
	orgSems := map[string]chan struct{}{}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		list, err := m.cfg.Store.System().EnabledUptimeMonitors(ctx)
		if err != nil {
			if ctx.Err() == nil {
				m.cfg.Log.Warn("uptime monitors", "err", err)
			}
			continue
		}
		now := m.now()
		for _, mon := range list {
			if now.Sub(mon.LastCheckedAt) < time.Duration(mon.IntervalSeconds)*time.Second || !m.probe.claim(mon.ID) {
				continue
			}
			org := orgSems[mon.OrgID]
			if org == nil {
				org = make(chan struct{}, share)
				orgSems[mon.OrgID] = org
			}
			// Each due probe waits on its own, so an org at its share holds up only itself.
			// claim bounds the goroutines to one per monitor.
			wg.Go(func() {
				defer m.probe.release(mon.ID)
				for _, slots := range []chan struct{}{org, sem} {
					select {
					case slots <- struct{}{}:
						defer func() { <-slots }()
					case <-ctx.Done():
						return
					}
				}
				m.CheckNow(ctx, mon)
			})
		}
	}
}

func (p *prober) claim(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inFlight[id] {
		return false
	}
	p.inFlight[id] = true
	return true
}

func (p *prober) release(id string) {
	p.mu.Lock()
	delete(p.inFlight, id)
	p.mu.Unlock()
}

// CheckNow probes mon once and records the result.
func (m *Manager) CheckNow(ctx context.Context, mon store.UptimeMonitor) store.UptimeCheck {
	c := m.probe.check(ctx, mon, m.now)
	if err := m.cfg.Store.Org(mon.OrgID).RecordUptimeCheck(ctx, mon.ID, c); err != nil && !errors.Is(err, core.ErrNotFound) && ctx.Err() == nil {
		m.cfg.Log.Warn("record uptime check", "org", mon.OrgID, "monitor", mon.ID, "err", err)
	}
	return c
}

func (p *prober) check(ctx context.Context, mon store.UptimeMonitor, now func() time.Time) store.UptimeCheck {
	start := now()
	c := store.UptimeCheck{At: start}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(max(mon.TimeoutSeconds, 1))*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, mon.Method, mon.URL, nil)
	if err != nil {
		c.ErrorClass = ErrOther
		return c
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "*/*")
	resp, err := p.client.Do(req)
	if err != nil {
		c.LatencyMS = int(now().Sub(start) / time.Millisecond)
		c.ErrorClass = classify(err)
		return c
	}
	defer resp.Body.Close()
	c.StatusCode = resp.StatusCode
	ok := resp.StatusCode >= mon.StatusMin && resp.StatusCode <= mon.StatusMax
	if ok && mon.Keyword != "" {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyRead))
		if err != nil {
			c.LatencyMS = int(now().Sub(start) / time.Millisecond)
			c.ErrorClass = classify(err)
			return c
		}
		if !bytes.Contains(body, []byte(mon.Keyword)) {
			c.ErrorClass = ErrKeyword
		}
	}
	c.LatencyMS = int(now().Sub(start) / time.Millisecond)
	if !ok {
		c.ErrorClass = ErrStatus
	}
	c.OK = c.ErrorClass == ""
	return c
}

// classify maps a transport error to an error class. Details (addresses, URLs) are never
// stored: the class is all users and logs see.
func classify(err error) string {
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalid x509.CertificateInvalidError
	var recordErr tls.RecordHeaderError
	var ne net.Error
	switch {
	case errors.Is(err, outbound.ErrPrivateAddress):
		return ErrBlocked
	case errors.Is(err, errRedirect):
		return ErrRedirect
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return ErrTimeout
	case errors.As(err, &dnsErr):
		return ErrDNS
	case errors.As(err, &certErr), errors.As(err, &unknownAuth), errors.As(err, &hostErr), errors.As(err, &invalid), errors.As(err, &recordErr):
		return ErrTLS
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return ErrConnect
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil && ue.Err.Error() == "EOF" {
		return ErrConnect
	}
	return ErrOther
}
