package agent

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"sync"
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

var (
	routerMetricPrefix      = []byte(routerMetricName + "{")
	processStartTimePrefix  = []byte("process_start_time_seconds ")
	routerMetricsScannerBuf = sync.Pool{
		New: func() any {
			b := make([]byte, 64<<10)
			return &b
		},
	}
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
	bufPtr := routerMetricsScannerBuf.Get().(*[]byte)
	sc.Buffer(*bufPtr, 1<<20)
	defer func() {
		if cap(*bufPtr) == 64<<10 {
			routerMetricsScannerBuf.Put(bufPtr)
		}
	}()
	s := &routerSample{}
	series := 0
	var unescBuf []byte
	for sc.Scan() {
		line := sc.Bytes()
		if bytes.HasPrefix(line, processStartTimePrefix) {
			val := firstMetricField(line[len(processStartTimePrefix):])
			if len(val) > 0 {
				started, err := strconv.ParseFloat(string(val), 64)
				if err == nil && started > 0 && !math.IsNaN(started) && !math.IsInf(started, 0) {
					s.started = started
				}
			}
			continue
		}
		if !bytes.HasPrefix(line, routerMetricPrefix) {
			continue
		}
		end := bytes.LastIndexByte(line, '}')
		if end < len(routerMetricPrefix) {
			continue
		}
		code, routerBytes, escaped, ok := extractCodeAndRouter(line[len(routerMetricPrefix):end])
		if !ok || code < 100 || code > 599 || len(routerBytes) == 0 {
			continue
		}
		valBytes := firstMetricField(line[end+1:])
		if len(valBytes) == 0 {
			continue
		}
		v, okVal := parseMetricCount(valBytes)
		if !okVal {
			continue
		}
		if escaped {
			unescBuf = unescapePromLabel(unescBuf[:0], routerBytes)
			routerBytes = unescBuf
		}
		m := out[string(routerBytes)]
		if m == nil {
			if len(out) >= maxRouters {
				return nil, fmt.Errorf("too many metric routers")
			}
			router := string(routerBytes)
			m = &agentpb.RouterHTTPMetric{Router: router, StatusCounts: map[int32]int64{}}
			out[router] = m
		}
		counts := m.StatusCounts
		if _, exists := counts[int32(code)]; !exists {
			series++
		}
		if series > 100000 || counts[int32(code)] > math.MaxInt64-v {
			return nil, fmt.Errorf("metric limit exceeded")
		}
		counts[int32(code)] += v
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

func firstMetricField(b []byte) []byte {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	start := i
	for i < len(b) && b[i] != ' ' && b[i] != '\t' && b[i] != '\r' {
		i++
	}
	return b[start:i]
}

func parseMetricCount(b []byte) (int64, bool) {
	// Fast path for non-negative decimal integers (most Prometheus counter lines).
	if len(b) > 0 && len(b) <= 18 {
		var n int64
		allDigits := true
		for i := range b {
			c := b[i]
			if c < '0' || c > '9' {
				allDigits = false
				break
			}
			n = n*10 + int64(c-'0')
		}
		if allDigits {
			return n, true
		}
	}
	v, err := strconv.ParseFloat(string(b), 64)
	if err != nil || v < 0 || v >= math.MaxInt64 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return int64(v), true
}

// extractCodeAndRouter scans a Prometheus label list in a single zero-allocation pass and
// extracts both the integer HTTP status `code` and the raw byte slice of `router`.
func extractCodeAndRouter(labels []byte) (code int, router []byte, routerEscaped bool, ok bool) {
	gotCode, gotRouter := false, false
	i := 0
	for i < len(labels) {
		for i < len(labels) && (labels[i] == ',' || labels[i] == ' ' || labels[i] == '\t') {
			i++
		}
		kStart := i
		for i < len(labels) && labels[i] != '=' {
			i++
		}
		kEnd := i
		for kEnd > kStart && (labels[kEnd-1] == ' ' || labels[kEnd-1] == '\t') {
			kEnd--
		}
		if i+1 >= len(labels) || labels[i] != '=' || labels[i+1] != '"' {
			return 0, nil, false, false
		}
		i += 2
		vStart := i
		escaped := false
		for i < len(labels) {
			if labels[i] == '\\' && i+1 < len(labels) {
				escaped = true
				i += 2
				continue
			}
			if labels[i] == '"' {
				break
			}
			i++
		}
		vEnd := i
		if i < len(labels) && labels[i] == '"' {
			i++
		}
		key := labels[kStart:kEnd]
		if !gotCode && len(key) == 4 && key[0] == 'c' && key[1] == 'o' && key[2] == 'd' && key[3] == 'e' {
			if c, valid := parseSmallInt(labels[vStart:vEnd]); valid {
				code = c
				gotCode = true
			} else {
				return 0, nil, false, false
			}
		} else if !gotRouter && len(key) == 6 && key[0] == 'r' && key[1] == 'o' && key[2] == 'u' && key[3] == 't' && key[4] == 'e' && key[5] == 'r' {
			router = labels[vStart:vEnd]
			routerEscaped = escaped
			gotRouter = true
		}
		if gotCode && gotRouter {
			return code, router, routerEscaped, true
		}
	}
	return code, router, routerEscaped, gotCode && gotRouter
}

func parseSmallInt(b []byte) (int, bool) {
	if len(b) == 0 || len(b) > 6 {
		return 0, false
	}
	n := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

func unescapePromLabel(dst, src []byte) []byte {
	for i := 0; i < len(src); i++ {
		if src[i] == '\\' && i+1 < len(src) {
			i++
		}
		dst = append(dst, src[i])
	}
	return dst
}
