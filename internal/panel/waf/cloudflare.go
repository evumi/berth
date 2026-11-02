package waf

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"time"
)

type Ranges struct {
	Source    string    `json:"source"`
	UpdatedAt time.Time `json:"updated_at"`
	CIDRs     []string  `json:"cidrs"`
	Error     string    `json:"error,omitempty"`
}

func defaultRanges() Ranges {
	return Ranges{Source: "builtin", CIDRs: []string{"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22", "141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20", "197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13", "104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22", "2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32", "2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32"}}
}
func validRanges(xs []string) bool {
	if len(xs) < 2 || len(xs) > 100 {
		return false
	}
	v4, v6 := false, false
	for _, x := range xs {
		p, e := netip.ParsePrefix(x)
		if e != nil || p.Addr().Is4In6() {
			return false
		}
		if p.Addr().Is4() {
			if p.Bits() < 8 {
				return false
			}
			v4 = true
		} else {
			if p.Bits() < 16 {
				return false
			}
			v6 = true
		}
	}
	return v4 && v6
}
func (m *Manager) refreshRanges(ctx context.Context) {
	m.mu.Lock()
	last := m.ranges.UpdatedAt
	if time.Since(m.rangeAttempt) < time.Hour {
		m.mu.Unlock()
		return
	}
	m.rangeAttempt = time.Now()
	failure := m.ranges.Error
	m.mu.Unlock()
	if time.Since(last) < 24*time.Hour && failure == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.cloudflare.com/client/v4/ips", nil)
	c := *m.c.HTTP
	c.Jar = nil
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		m.rangeError()
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		m.rangeError()
		return
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10+1))
	if err != nil || len(b) > 64<<10 {
		m.rangeError()
		return
	}
	var doc struct {
		Success bool `json:"success"`
		Result  struct {
			IPv4 []string `json:"ipv4_cidrs"`
			IPv6 []string `json:"ipv6_cidrs"`
		} `json:"result"`
	}
	if json.Unmarshal(b, &doc) != nil || !doc.Success {
		m.rangeError()
		return
	}
	xs := append(doc.Result.IPv4, doc.Result.IPv6...)
	if !validRanges(xs) {
		m.rangeError()
		return
	}
	r := Ranges{Source: "fetched", UpdatedAt: time.Now().UTC(), CIDRs: xs}
	data, _ := json.Marshal(r)
	if m.c.Store.System().PutSystemSetting(ctx, "waf.cloudflare", data) != nil {
		return
	}
	m.mu.Lock()
	m.ranges = r
	m.mu.Unlock()
	if m.c.Routes != nil {
		_ = m.c.Routes.RefreshRoutes(ctx)
	}
}
func (m *Manager) rangeError() {
	m.mu.Lock()
	m.ranges.Error = "Cloudflare ranges could not be refreshed; previous ranges remain active"
	m.mu.Unlock()
}
