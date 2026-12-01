package otelengine

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

const (
	maxEgressAttempts       = 4
	egressChannelSlots      = 1024
	maxEgressGRPCBatchBytes = 2 << 20 // 2 MiB max uncompressed gRPC batch before flush
	maxEgressHTTPBatchBytes = 4 << 20 // 4 MiB max uncompressed HTTP batch before flush
	grpcGzipThresholdBytes  = 1 << 10 // 1 KiB threshold for gzip-compressed gRPC frames
)

type destKey struct {
	orgID  string
	destID string
}

// egressItem is stored ONLY by pointer in the worker channel to avoid preallocating
// large value arrays when idle or lightly loaded.
type egressItem struct {
	signal string
	size   int64
	count  int64
	traces []*tracepb.ResourceSpans
	metrics []*metricspb.ResourceMetrics
	logs   []*logspb.ResourceLogs
}

type destWorker struct {
	key    destKey
	cfg    Config
	pool   *egressPool
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	destMu sync.RWMutex
	dest   otelwire.DestConfig

	// Pointer-only bounded channel + atomic byte cap (8 MiB default).
	ch         chan *egressItem
	queueBytes atomic.Int64
	queuedCnt  atomic.Int64

	tracesSent  atomic.Int64
	metricsSent atomic.Int64
	logsSent    atomic.Int64
	dropped     atomic.Int64
	failed      atomic.Int64

	statMu         sync.Mutex
	lastSuccessAt  int64
	lastErrorAt    int64
	lastErrorClass string
}

type egressPool struct {
	ctx context.Context
	cfg Config

	mu      sync.RWMutex
	workers map[destKey]*destWorker
	byOrg   map[string][]*destWorker
	closed  bool
}

func newEgressPool(ctx context.Context, cfg Config) *egressPool {
	return &egressPool{
		ctx:     ctx,
		cfg:     cfg,
		workers: map[destKey]*destWorker{},
		byOrg:   map[string][]*destWorker{},
	}
}

func (p *egressPool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	ws := make([]*destWorker, 0, len(p.workers))
	for _, w := range p.workers {
		ws = append(ws, w)
	}
	p.workers = map[destKey]*destWorker{}
	p.byOrg = map[string][]*destWorker{}
	p.mu.Unlock()

	for _, w := range ws {
		w.stop()
	}
}

// Reconcile starts, updates, and stops per-destination workers to match orgs.
func (p *egressPool) Reconcile(orgs []otelwire.OrgConfig) {
	desired := map[destKey]otelwire.DestConfig{}
	for _, org := range orgs {
		for _, d := range org.Destinations {
			if !d.Enabled || d.ID == "" {
				continue
			}
			desired[destKey{orgID: org.OrgID, destID: d.ID}] = d
		}
	}

	var toStop []*destWorker
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	for k, w := range p.workers {
		if d, ok := desired[k]; ok {
			w.update(d)
		} else {
			toStop = append(toStop, w)
			delete(p.workers, k)
		}
	}
	for k, d := range desired {
		if _, ok := p.workers[k]; !ok {
			w := newDestWorker(p.ctx, k, d, p.cfg, p)
			p.workers[k] = w
		}
	}
	byOrg := map[string][]*destWorker{}
	for k, w := range p.workers {
		byOrg[k.orgID] = append(byOrg[k.orgID], w)
	}
	p.byOrg = byOrg
	p.mu.Unlock()

	for _, w := range toStop {
		w.stop()
	}
}

func (p *egressPool) matchingWorkers(id verifiedIdentity, signal string) []*destWorker {
	if id.OrgID == "" || p.cfg.EgressClient == nil {
		return nil
	}
	p.mu.RLock()
	list := p.byOrg[id.OrgID]
	p.mu.RUnlock()
	if len(list) == 0 {
		return nil
	}
	var out []*destWorker
	for _, w := range list {
		if w.accepts(id, signal) {
			out = append(out, w)
		}
	}
	return out
}

func (p *egressPool) EnqueueTraces(id verifiedIdentity, rs []*tracepb.ResourceSpans) {
	if len(rs) == 0 {
		return
	}
	ws := p.matchingWorkers(id, core.OTelSignalTraces)
	if len(ws) == 0 {
		return
	}
	var sz, cnt int64
	for _, r := range rs {
		sz += int64(proto.Size(r))
		for _, ss := range r.GetScopeSpans() {
			cnt += int64(len(ss.GetSpans()))
		}
	}
	if sz <= 0 {
		sz = 64
	}
	for _, w := range ws {
		w.enqueue(&egressItem{signal: core.OTelSignalTraces, size: sz, count: cnt, traces: rs})
	}
}

func (p *egressPool) EnqueueMetrics(id verifiedIdentity, rm []*metricspb.ResourceMetrics) {
	if len(rm) == 0 {
		return
	}
	ws := p.matchingWorkers(id, core.OTelSignalMetrics)
	if len(ws) == 0 {
		return
	}
	var sz, cnt int64
	for _, r := range rm {
		sz += int64(proto.Size(r))
		for _, sm := range r.GetScopeMetrics() {
			cnt += int64(len(sm.GetMetrics()))
		}
	}
	if sz <= 0 {
		sz = 64
	}
	for _, w := range ws {
		w.enqueue(&egressItem{signal: core.OTelSignalMetrics, size: sz, count: cnt, metrics: rm})
	}
}

func (p *egressPool) EnqueueLogs(id verifiedIdentity, rl []*logspb.ResourceLogs) {
	if len(rl) == 0 {
		return
	}
	ws := p.matchingWorkers(id, core.OTelSignalLogs)
	if len(ws) == 0 {
		return
	}
	var sz, cnt int64
	for _, r := range rl {
		sz += int64(proto.Size(r))
		for _, sl := range r.GetScopeLogs() {
			cnt += int64(len(sl.GetLogRecords()))
		}
	}
	if sz <= 0 {
		sz = 64
	}
	for _, w := range ws {
		w.enqueue(&egressItem{signal: core.OTelSignalLogs, size: sz, count: cnt, logs: rl})
	}
}

func (p *egressPool) Stats() map[string]core.OTelDestNodeStats {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.workers) == 0 {
		return nil
	}
	out := make(map[string]core.OTelDestNodeStats, len(p.workers))
	for k, w := range p.workers {
		out[k.destID] = w.stats()
	}
	return out
}

func newDestWorker(parent context.Context, key destKey, d otelwire.DestConfig, cfg Config, pool *egressPool) *destWorker {
	ctx, cancel := context.WithCancel(parent)
	w := &destWorker{
		key:    key,
		cfg:    cfg,
		pool:   pool,
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
		dest:   d,
		ch:     make(chan *egressItem, egressChannelSlots),
	}
	go w.run()
	return w
}

func (w *destWorker) update(d otelwire.DestConfig) {
	w.destMu.Lock()
	w.dest = d
	w.destMu.Unlock()
}

func (w *destWorker) stop() {
	w.cancel()
	<-w.done
}

func (w *destWorker) accepts(id verifiedIdentity, signal string) bool {
	w.destMu.RLock()
	d := w.dest
	w.destMu.RUnlock()
	if !d.Enabled {
		return false
	}
	if len(d.Signals) > 0 && !slices.Contains(d.Signals, signal) {
		return false
	}
	if len(d.ProjectIDs) > 0 && !slices.Contains(d.ProjectIDs, id.ProjectID) {
		return false
	}
	if id.EnvKind == string(core.EnvPreview) && !d.IncludePreviews {
		return false
	}
	return true
}

func (w *destWorker) enqueue(item *egressItem) {
	// Atomically reserve queue byte budget and queued counter before enqueueing
	// so concurrent producers cannot overshoot MaxEgressQueueBytes and the worker
	// goroutine can never observe negative queued counts.
	for {
		cur := w.queueBytes.Load()
		if cur+item.size > w.cfg.MaxEgressQueueBytes {
			w.dropped.Add(max(int64(1), item.count))
			return
		}
		if w.queueBytes.CompareAndSwap(cur, cur+item.size) {
			break
		}
	}
	w.queuedCnt.Add(1)
	select {
	case w.ch <- item:
	default:
		w.queuedCnt.Add(-1)
		w.queueBytes.Add(-item.size)
		w.dropped.Add(max(int64(1), item.count))
	}
}

func (w *destWorker) stats() core.OTelDestNodeStats {
	w.statMu.Lock()
	st := core.OTelDestNodeStats{
		TracesSent:     w.tracesSent.Load(),
		MetricsSent:    w.metricsSent.Load(),
		LogsSent:       w.logsSent.Load(),
		Dropped:        w.dropped.Load(),
		Failed:         w.failed.Load(),
		Queued:         int(w.queuedCnt.Load()),
		LastSuccessAt:  w.lastSuccessAt,
		LastErrorAt:    w.lastErrorAt,
		LastErrorClass: w.lastErrorClass,
	}
	w.statMu.Unlock()
	return st
}

func (w *destWorker) maxBatchBytes() int64 {
	w.destMu.RLock()
	proto := w.dest.Protocol
	w.destMu.RUnlock()
	if proto == core.OTelProtocolGRPC {
		return maxEgressGRPCBatchBytes
	}
	return maxEgressHTTPBatchBytes
}

func (w *destWorker) run() {
	defer close(w.done)
	var (
		traces               []*tracepb.ResourceSpans
		metrics              []*metricspb.ResourceMetrics
		logs                 []*logspb.ResourceLogs
		tCnt, mCnt, lCnt     int64
		tBytes, mBytes, lBytes int64
	)
	flushSignal := func(sig string) {
		switch sig {
		case core.OTelSignalTraces:
			if len(traces) == 0 {
				return
			}
			w.sendBatch(sig, &coltracepb.ExportTraceServiceRequest{ResourceSpans: traces}, tCnt)
			traces, tCnt, tBytes = nil, 0, 0
		case core.OTelSignalMetrics:
			if len(metrics) == 0 {
				return
			}
			w.sendBatch(sig, &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: metrics}, mCnt)
			metrics, mCnt, mBytes = nil, 0, 0
		case core.OTelSignalLogs:
			if len(logs) == 0 {
				return
			}
			w.sendBatch(sig, &collogspb.ExportLogsServiceRequest{ResourceLogs: logs}, lCnt)
			logs, lCnt, lBytes = nil, 0, 0
		}
	}
	flushAll := func() {
		flushSignal(core.OTelSignalTraces)
		flushSignal(core.OTelSignalMetrics)
		flushSignal(core.OTelSignalLogs)
	}

	ticker := time.NewTicker(w.cfg.FlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-w.ctx.Done():
			// Best-effort drain on shutdown with a short bounded context is skipped if cancelled;
			// flush only if parent wasn't cancelled, else return immediately.
			return
		case item := <-w.ch:
			w.queueBytes.Add(-item.size)
			w.queuedCnt.Add(-1)
			maxBytes := w.maxBatchBytes()
			switch item.signal {
			case core.OTelSignalTraces:
				if len(traces) > 0 && tBytes+item.size > maxBytes {
					flushSignal(core.OTelSignalTraces)
				}
				traces = append(traces, item.traces...)
				tCnt += item.count
				tBytes += item.size
				if int(tCnt) >= w.cfg.BatchSize || tBytes >= maxBytes {
					flushSignal(core.OTelSignalTraces)
				}
			case core.OTelSignalMetrics:
				if len(metrics) > 0 && mBytes+item.size > maxBytes {
					flushSignal(core.OTelSignalMetrics)
				}
				metrics = append(metrics, item.metrics...)
				mCnt += item.count
				mBytes += item.size
				if int(mCnt) >= w.cfg.BatchSize || mBytes >= maxBytes {
					flushSignal(core.OTelSignalMetrics)
				}
			case core.OTelSignalLogs:
				if len(logs) > 0 && lBytes+item.size > maxBytes {
					flushSignal(core.OTelSignalLogs)
				}
				logs = append(logs, item.logs...)
				lCnt += item.count
				lBytes += item.size
				if int(lCnt) >= w.cfg.BatchSize || lBytes >= maxBytes {
					flushSignal(core.OTelSignalLogs)
				}
			}
		case <-ticker.C:
			flushAll()
		}
	}
}

func (w *destWorker) sendBatch(signal string, msg proto.Message, count int64) {
	w.destMu.RLock()
	protocol := w.dest.Protocol
	w.destMu.RUnlock()

	raw, err := proto.Marshal(msg)
	if err != nil {
		w.recordFailure("rejected", count)
		return
	}

	var (
		payload  []byte
		encoding string
	)
	if protocol == core.OTelProtocolGRPC {
		if len(raw) > grpcGzipThresholdBytes {
			var buf bytes.Buffer
			zw := gzip.NewWriter(&buf)
			_, _ = zw.Write(raw)
			_ = zw.Close()
			comp := buf.Bytes()
			// 5-byte gRPC length-prefixed gzip-compressed frame (flag=1).
			payload = make([]byte, 5+len(comp))
			payload[0] = 1
			binary.BigEndian.PutUint32(payload[1:5], uint32(len(comp)))
			copy(payload[5:], comp)
		} else {
			// 5-byte gRPC length-prefixed uncompressed frame (flag=0).
			payload = make([]byte, 5+len(raw))
			payload[0] = 0
			binary.BigEndian.PutUint32(payload[1:5], uint32(len(raw)))
			copy(payload[5:], raw)
		}
		encoding = otelwire.EncodingGRPCFrame
	} else {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(raw)
		_ = zw.Close()
		payload = buf.Bytes()
		encoding = otelwire.EncodingProtobufGzip
	}

	var lastClass string
	for attempt := range maxEgressAttempts {
		if w.ctx.Err() != nil {
			return
		}
		resp, err := w.postEgress(signal, encoding, payload)
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.ErrorClass == "" {
			sent := max(int64(0), count-resp.RejectedCount)
			switch signal {
			case core.OTelSignalTraces:
				w.tracesSent.Add(sent)
			case core.OTelSignalMetrics:
				w.metricsSent.Add(sent)
			case core.OTelSignalLogs:
				w.logsSent.Add(sent)
			}
			if resp.RejectedCount > 0 {
				w.failed.Add(resp.RejectedCount)
			}
			w.statMu.Lock()
			w.lastSuccessAt = w.cfg.Now().Unix()
			w.statMu.Unlock()
			return
		}
		retryable := false
		var retryAfter time.Duration
		if err != nil {
			lastClass = "network"
			retryable = true
		} else {
			lastClass = resp.ErrorClass
			if lastClass == "" {
				lastClass = "server_error"
			}
			retryable = resp.Retryable
			if resp.RetryAfterSec > 0 {
				retryAfter = time.Duration(min(resp.RetryAfterSec, 60)) * time.Second
			}
		}
		if !retryable || attempt == maxEgressAttempts-1 {
			w.recordFailure(lastClass, count)
			return
		}
		delay := w.backoffDelay(attempt)
		if retryAfter > delay {
			delay = retryAfter
		}
		t := time.NewTimer(delay)
		select {
		case <-w.ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (w *destWorker) backoffDelay(attempt int) time.Duration {
	d := w.cfg.BackoffBase
	for i := 0; i < attempt && d < w.cfg.BackoffMax; i++ {
		d *= 2
	}
	if d > w.cfg.BackoffMax {
		d = w.cfg.BackoffMax
	}
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + time.Duration(rand.Int64N(int64(d-half)+1))
}

func (w *destWorker) recordFailure(class string, count int64) {
	w.failed.Add(max(int64(1), count))
	w.statMu.Lock()
	w.lastErrorAt = w.cfg.Now().Unix()
	w.lastErrorClass = class
	w.statMu.Unlock()
}

func (w *destWorker) postEgress(signal, encoding string, payload []byte) (otelwire.EgressResponse, error) {
	reqCtx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, w.cfg.EgressURL, bytes.NewReader(payload))
	if err != nil {
		return otelwire.EgressResponse{}, err
	}
	req.Header.Set(otelwire.HeaderOrgID, w.key.orgID)
	req.Header.Set(otelwire.HeaderDestID, w.key.destID)
	req.Header.Set(otelwire.HeaderSignal, signal)
	req.Header.Set(otelwire.HeaderEncoding, encoding)
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := w.cfg.EgressClient.Do(req)
	if err != nil {
		return otelwire.EgressResponse{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return otelwire.EgressResponse{}, err
	}
	var er otelwire.EgressResponse
	if json.Unmarshal(body, &er) == nil && (er.StatusCode != 0 || er.ErrorClass != "") {
		return er, nil
	}
	er.StatusCode = resp.StatusCode
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		er.Retryable = true
		er.ErrorClass = "unavailable"
	} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		er.ErrorClass = "rejected"
	}
	return er, nil
}
