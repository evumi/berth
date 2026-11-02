package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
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
	s, _ := m.sampleHTTP(ctx)
	return successfulRouterRequests(s)
}

func successfulRouterRequests(s *routerSample) map[string]int64 {
	if s == nil {
		return nil
	}
	out := map[string]int64{}
	for _, r := range s.routers {
		for code, count := range r.StatusCounts {
			if code >= 200 && code < 400 {
				out[r.Router] += count
			}
		}
	}
	return out
}

type routerSample struct {
	routers []*agentpb.RouterHTTPMetric
	at      time.Time
	started float64
}

func (m *routerMetrics) sampleHTTP(ctx context.Context) (*routerSample, error) {
	if m == nil || m.url == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.url, nil)
	if err != nil {
		return nil, err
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
		return nil, err
	}
	defer resp.Body.Close()
	m.warned = false
	return parseRouterHTTP(resp.Body)
}

type statusErr struct{ code int }

func (e *statusErr) Error() string { return "HTTP " + strconv.Itoa(e.code) }

// parseRouterRequests sums traefik_router_requests_total samples by their router label.
func parseRouterRequests(r io.Reader) map[string]int64 {
	s, _ := parseRouterHTTP(r)
	return successfulRouterRequests(s)
}

func parseRouterHTTP(r io.Reader) (*routerSample, error) {
	out := map[string]*agentpb.RouterHTTPMetric{}
	limited := &io.LimitedReader{R: r, N: maxMetricsBody + 1}
	sc := bufio.NewScanner(limited)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	s := &routerSample{}
	series := 0
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "process_start_time_seconds ") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				started, err := strconv.ParseFloat(fields[1], 64)
				if err == nil && started > 0 && !math.IsNaN(started) && !math.IsInf(started, 0) {
					s.started = started
				}
			}
		}
		if !strings.HasPrefix(line, routerMetricName+"{") {
			continue
		}
		end := strings.LastIndexByte(line, '}')
		if end < 0 {
			continue
		}
		code, err := strconv.Atoi(labelValue(line[len(routerMetricName)+1:end], "code"))
		if err != nil || code < 100 || code > 599 {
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
		if err != nil || v < 0 || v >= math.MaxInt64 || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		if _, ok := out[router]; !ok && len(out) >= maxRouters {
			return nil, fmt.Errorf("too many metric routers")
		}
		if out[router] == nil {
			out[router] = &agentpb.RouterHTTPMetric{Router: router, StatusCounts: map[int32]int64{}}
		}
		counts := out[router].StatusCounts
		if _, ok := counts[int32(code)]; !ok {
			series++
		}
		if series > 100000 || counts[int32(code)] > math.MaxInt64-int64(v) {
			return nil, fmt.Errorf("metric limit exceeded")
		}
		counts[int32(code)] += int64(v)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if limited.N <= 0 {
		return nil, fmt.Errorf("metrics body too large")
	}
	for _, metric := range out {
		s.routers = append(s.routers, metric)
	}
	s.at = time.Now()
	return s, nil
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
