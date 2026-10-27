package agent

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// routerMetrics scrapes Traefik's Prometheus endpoint for the cumulative request count per
// router (successful 2xx/3xx traefik_router_requests_total samples), so the panel can
// tell idle preview environments (P1 sleep/wake). Traefik needs
// --metrics.prometheus=true --metrics.prometheus.addrouterslabels=true and an entrypoint for
// the metrics (deploy/dev/traefik.sh).
type routerMetrics struct {
	url    string // empty: disabled
	client *http.Client
	log    *slog.Logger
	warned bool
}

const (
	routerMetricName = "traefik_router_requests_total"
	maxMetricsBody   = 16 << 20
	maxRouters       = 20000
)

// sample returns nil when scraping is disabled or fails (the heartbeat goes out anyway).
func (m *routerMetrics) sample(ctx context.Context) map[string]int64 {
	if m == nil || m.url == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.url, nil)
	if err != nil {
		return nil
	}
	c := m.client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err == nil && resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		err = &statusErr{resp.StatusCode}
	}
	if err != nil {
		if !m.warned && m.log != nil {
			m.log.Warn("cannot read Traefik router metrics; idle previews will not be detected", "url", m.url, "err", err)
		}
		m.warned = true
		return nil
	}
	defer resp.Body.Close()
	m.warned = false
	return parseRouterRequests(io.LimitReader(resp.Body, maxMetricsBody))
}

type statusErr struct{ code int }

func (e *statusErr) Error() string { return "HTTP " + strconv.Itoa(e.code) }

// parseRouterRequests sums traefik_router_requests_total samples by their router label.
func parseRouterRequests(r io.Reader) map[string]int64 {
	out := map[string]int64{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, routerMetricName+"{") {
			continue
		}
		end := strings.LastIndexByte(line, '}')
		if end < 0 {
			continue
		}
		code, err := strconv.Atoi(labelValue(line[len(routerMetricName)+1:end], "code"))
		if err != nil || code < 200 || code >= 400 {
			continue
		}
		router := labelValue(line[len(routerMetricName)+1:end], "router")
		if router == "" {
			continue
		}
		fields := strings.Fields(line[end+1:])
		if len(fields) == 0 {
			continue
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		if _, ok := out[router]; !ok && len(out) >= maxRouters {
			continue
		}
		out[router] += int64(v)
	}
	return out
}

// labelValue extracts one label from a Prometheus label set (values never contain an
// unescaped quote).
func labelValue(labels, name string) string {
	for labels != "" {
		k, rest, ok := strings.Cut(labels, "=\"")
		if !ok {
			return ""
		}
		var val strings.Builder
		i := 0
		for ; i < len(rest); i++ {
			if rest[i] == '\\' && i+1 < len(rest) {
				i++
				val.WriteByte(rest[i])
				continue
			}
			if rest[i] == '"' {
				break
			}
			val.WriteByte(rest[i])
		}
		if strings.TrimSpace(strings.TrimPrefix(k, ",")) == name {
			return val.String()
		}
		if i >= len(rest) {
			return ""
		}
		labels = strings.TrimPrefix(rest[i+1:], ",")
	}
	return ""
}
