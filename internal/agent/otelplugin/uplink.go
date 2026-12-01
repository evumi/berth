package otelplugin

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/selfupdate"
)

const (
	uplinkStateFile     = "otel-state.json"
	maxUplinkQueueBytes = 8 << 20   // 8 MiB in-memory queue cap
	maxUplinkBatchBytes = 512 << 10 // 512 KiB compressed batch cap
	maxStateFileBytes   = 4 << 20   // 4 MiB on-disk state cap
	inflightRetryWindow = 15 * time.Second
)

// queuedBatch is stored exclusively by pointer in Uplink.queue so empty or
// small queues hold minimal memory.
type queuedBatch struct {
	BatchID     string `json:"batch_id"`
	NodeID      string `json:"node_id"`
	GzipPayload []byte `json:"gzip_payload"`
	Priority    int    `json:"priority"` // 2 = RED/error, 1 = normal
	CreatedUnix int64  `json:"created_unix"`
	Retries     int    `json:"retries,omitempty"`
}

type savedUplinkState struct {
	Seq           uint64        `json:"seq"`
	BatchesSent   uint64        `json:"batches_sent"`
	BatchesFailed uint64        `json:"batches_failed"`
	Dropped       uint64        `json:"dropped"`
	Queue         []queuedBatch `json:"queue"`
}

// Uplink manages compressed OtelTelemetryBatch delivery to berth-panel with
// monotonic batch IDs, Ack tracking, throttle_ms backpressure, bounded 8 MiB
// memory queue, and 4 MiB otel-state.json persistence across disconnects/restarts.
type Uplink struct {
	dataDir string
	nodeID  string
	send    func(context.Context, *agentpb.AgentMessage) bool
	now     func() time.Time

	mu            sync.Mutex
	seq           uint64
	queue         []*queuedBatch // pointer-only queue
	queueBytes    int
	inflightID    string
	inflightAt    time.Time
	throttleUntil time.Time
	dirty         bool

	batchesSent   atomic.Uint64
	batchesFailed atomic.Uint64
	dropped       atomic.Uint64
}

// NewUplink initializes Uplink and restores any persisted unacked batches from otel-state.json.
func NewUplink(dataDir, nodeID string, send func(context.Context, *agentpb.AgentMessage) bool) *Uplink {
	u := &Uplink{
		dataDir: dataDir,
		nodeID:  nodeID,
		send:    send,
		now:     time.Now,
	}
	u.LoadState()
	return u
}

// LoadState restores pending unacked batches from DataDir/otel-state.json.
func (u *Uplink) LoadState() {
	if u.dataDir == "" {
		return
	}
	b, err := os.ReadFile(filepath.Join(u.dataDir, uplinkStateFile))
	if err != nil {
		return
	}
	var st savedUplinkState
	if json.Unmarshal(b, &st) != nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.seq = st.Seq
	u.batchesSent.Store(st.BatchesSent)
	u.batchesFailed.Store(st.BatchesFailed)
	u.dropped.Store(st.Dropped)
	total := 0
	for i := range st.Queue {
		qb := st.Queue[i]
		if qb.BatchID == "" || len(qb.GzipPayload) == 0 {
			continue
		}
		if total+len(qb.GzipPayload) > maxUplinkQueueBytes {
			break
		}
		cp := qb
		u.queue = append(u.queue, &cp)
		total += len(cp.GzipPayload)
	}
	u.queueBytes = total
}

// SaveState atomically persists pending unacked batches to DataDir/otel-state.json (<= 4 MiB).
func (u *Uplink) SaveState() {
	if u.dataDir == "" {
		return
	}
	u.mu.Lock()
	if !u.dirty {
		u.mu.Unlock()
		return
	}
	st := savedUplinkState{
		Seq:           u.seq,
		BatchesSent:   u.batchesSent.Load(),
		BatchesFailed: u.batchesFailed.Load(),
		Dropped:       u.dropped.Load(),
	}
	// Cap persisted queue size so JSON + base64 stays within 4 MiB.
	const maxRawPersisted = 2500 << 10
	rawUsed := 0
	for _, qb := range u.queue {
		if rawUsed+len(qb.GzipPayload) > maxRawPersisted {
			break
		}
		// Copy struct by value under lock so concurrent HandleAck (Retries++) never races json.Marshal.
		st.Queue = append(st.Queue, *qb)
		rawUsed += len(qb.GzipPayload)
	}
	u.dirty = false
	u.mu.Unlock()

	markDirty := func() {
		u.mu.Lock()
		u.dirty = true
		u.mu.Unlock()
	}

	data, err := json.Marshal(st)
	for err == nil && len(data) > maxStateFileBytes && len(st.Queue) > 0 {
		st.Queue = st.Queue[:len(st.Queue)/2]
		data, err = json.Marshal(st)
	}
	if err != nil || len(data) > maxStateFileBytes {
		markDirty()
		return
	}
	tmp, err := selfupdate.WriteFileSync(u.dataDir, ".otel-state-*", bytes.NewReader(data), 0o600, maxStateFileBytes, "")
	if err != nil {
		markDirty()
		return
	}
	if err := os.Rename(tmp, filepath.Join(u.dataDir, uplinkStateFile)); err != nil {
		_ = os.Remove(tmp)
		markDirty()
	}
}

// EnqueueBatch compresses batch into one or more <= 512 KiB gzip payloads and queues them.
func (u *Uplink) EnqueueBatch(batch otelwire.UplinkBatch) {
	if len(batch.REDBuckets) == 0 && len(batch.Traces) == 0 {
		return
	}
	if batch.NodeID == "" {
		batch.NodeID = u.nodeID
	}
	if batch.Version == 0 {
		batch.Version = 1
	}
	if batch.GeneratedAtUnix == 0 {
		batch.GeneratedAtUnix = u.now().Unix()
	}

	parts, splitDropped := splitAndCompressBatch(batch, maxUplinkBatchBytes)
	if splitDropped > 0 {
		u.dropped.Add(uint64(splitDropped))
	}
	if len(parts) == 0 {
		return
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	for _, p := range parts {
		sz := len(p.payload)
		if sz == 0 || sz > maxUplinkQueueBytes {
			u.dropped.Add(1)
			continue
		}
		for u.queueBytes+sz > maxUplinkQueueBytes && len(u.queue) > 0 {
			if !u.evictOneLocked(p.priority) {
				u.dropped.Add(1)
				sz = 0
				break
			}
		}
		if sz == 0 {
			continue
		}
		u.seq++
		nodeID := batch.NodeID
		if nodeID == "" {
			nodeID = "node"
		}
		qb := &queuedBatch{
			BatchID:     nodeID + ":" + strconv.FormatUint(u.seq, 10),
			NodeID:      nodeID,
			GzipPayload: p.payload,
			Priority:    p.priority,
			CreatedUnix: u.now().Unix(),
		}
		u.queue = append(u.queue, qb)
		u.queueBytes += sz
		u.dirty = true
	}
}

func (u *Uplink) evictOneLocked(incomingPrio int) bool {
	// Prefer evicting oldest low-priority batch before touching high-priority RED/error batches.
	victim := -1
	for i, qb := range u.queue {
		if qb.BatchID == u.inflightID {
			continue
		}
		if victim == -1 || qb.Priority < u.queue[victim].Priority {
			victim = i
		}
	}
	if victim == -1 {
		if len(u.queue) == 0 {
			return false
		}
		victim = 0
	}
	if u.queue[victim].Priority > incomingPrio {
		return false
	}
	if u.queue[victim].BatchID == u.inflightID {
		u.inflightID = ""
	}
	u.queueBytes -= len(u.queue[victim].GzipPayload)
	u.queue = append(u.queue[:victim], u.queue[victim+1:]...)
	u.dropped.Add(1)
	u.dirty = true
	return true
}

// FlushOne sends the oldest pending batch if not throttled and none is actively in flight.
func (u *Uplink) FlushOne(ctx context.Context) bool {
	u.mu.Lock()
	sendFn := u.send
	if sendFn == nil {
		u.mu.Unlock()
		return false
	}
	now := u.now()
	if now.Before(u.throttleUntil) || len(u.queue) == 0 {
		u.mu.Unlock()
		return false
	}
	if u.inflightID != "" && now.Sub(u.inflightAt) < inflightRetryWindow {
		u.mu.Unlock()
		return false
	}
	qb := u.queue[0]
	u.inflightID = qb.BatchID
	u.inflightAt = now
	msg := &agentpb.AgentMessage{
		Msg: &agentpb.AgentMessage_OtelBatch{
			OtelBatch: &agentpb.OtelTelemetryBatch{
				BatchId:     qb.BatchID,
				NodeId:      qb.NodeID,
				GzipPayload: qb.GzipPayload,
			},
		},
	}
	u.mu.Unlock()

	if !sendFn(ctx, msg) {
		u.mu.Lock()
		if u.inflightID == qb.BatchID {
			u.inflightID = ""
		}
		u.mu.Unlock()
		return false
	}
	return true
}

// HandleAck processes Panel's OtelBatchAck and applies throttle_ms backpressure if requested.
func (u *Uplink) HandleAck(ack *agentpb.OtelBatchAck) {
	if ack == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()

	if ms := ack.GetThrottleMs(); ms > 0 {
		capped := min(int(ms), 60000)
		until := u.now().Add(time.Duration(capped) * time.Millisecond)
		if until.After(u.throttleUntil) {
			u.throttleUntil = until
		}
	}

	bid := ack.GetBatchId()
	if bid == "" {
		return
	}
	if u.inflightID == bid {
		u.inflightID = ""
	}
	for i, qb := range u.queue {
		if qb.BatchID == bid {
			if ack.GetAccepted() {
				u.queueBytes -= len(qb.GzipPayload)
				u.queue = append(u.queue[:i], u.queue[i+1:]...)
				u.dirty = true
				u.batchesSent.Add(1)
			} else if ack.GetThrottleMs() > 0 && qb.Retries < 10 {
				// Panel is busy (backpressure): keep the batch queued and retry after throttleUntil.
				qb.Retries++
				u.dirty = true
			} else {
				u.queueBytes -= len(qb.GzipPayload)
				u.queue = append(u.queue[:i], u.queue[i+1:]...)
				u.dirty = true
				u.batchesFailed.Add(1)
			}
			break
		}
	}
}

// Stats returns uplink counters and current queued batch count.
func (u *Uplink) Stats() (sent, failed, dropped uint64, queued int) {
	u.mu.Lock()
	queued = len(u.queue)
	u.mu.Unlock()
	return u.batchesSent.Load(), u.batchesFailed.Load(), u.dropped.Load(), queued
}

// ThrottledUntil reports the active backpressure deadline (tests & diagnostics).
func (u *Uplink) ThrottledUntil() time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.throttleUntil
}

type compressedPart struct {
	payload  []byte
	priority int
}

func splitAndCompressBatch(batch otelwire.UplinkBatch, maxBytes int) ([]compressedPart, int) {
	if gz, ok := compressBatch(&batch); ok && len(gz) <= maxBytes {
		prio := 1
		if len(batch.REDBuckets) > 0 || hasErrorTrace(batch.Traces) {
			prio = 2
		}
		return []compressedPart{{payload: gz, priority: prio}}, 0
	}

	var out []compressedPart
	dropped := 0
	base := otelwire.UplinkBatch{
		Version:         batch.Version,
		NodeID:          batch.NodeID,
		GeneratedAtUnix: batch.GeneratedAtUnix,
	}

	// Emit RED buckets first using binary halving if they exceed maxBytes.
	if len(batch.REDBuckets) > 0 {
		parts, d := compressREDBuckets(base, batch.REDBuckets, maxBytes)
		out = append(out, parts...)
		dropped += d
	}

	// Partition traces into estimated chunks in O(N) and halve any chunk that still
	// compresses above maxBytes, avoiding O(N^2) re-marshaling.
	if len(batch.Traces) > 0 {
		targetRaw := max(maxBytes*2, 4096)
		start := 0
		est := 0
		for i := range batch.Traces {
			sz := estimateTraceBundleBytes(&batch.Traces[i])
			if i > start && est+sz > targetRaw {
				parts, d := compressTracesHalving(base, batch.Traces[start:i], maxBytes)
				out = append(out, parts...)
				dropped += d
				start = i
				est = 0
			}
			est += sz
		}
		if start < len(batch.Traces) {
			parts, d := compressTracesHalving(base, batch.Traces[start:], maxBytes)
			out = append(out, parts...)
			dropped += d
		}
	}
	return out, dropped
}

func compressREDBuckets(base otelwire.UplinkBatch, buckets []otelwire.REDBucket, maxBytes int) ([]compressedPart, int) {
	sub := base
	sub.REDBuckets = buckets
	if gz, ok := compressBatch(&sub); ok && len(gz) <= maxBytes {
		return []compressedPart{{payload: gz, priority: 2}}, 0
	}
	if len(buckets) <= 1 {
		return nil, len(buckets)
	}
	mid := len(buckets) / 2
	left, d1 := compressREDBuckets(base, buckets[:mid], maxBytes)
	right, d2 := compressREDBuckets(base, buckets[mid:], maxBytes)
	return append(left, right...), d1 + d2
}

func compressTracesHalving(base otelwire.UplinkBatch, traces []otelwire.TraceBundle, maxBytes int) ([]compressedPart, int) {
	sub := base
	sub.Traces = traces
	if gz, ok := compressBatch(&sub); ok && len(gz) <= maxBytes {
		prio := 1
		if hasErrorTrace(traces) {
			prio = 2
		}
		return []compressedPart{{payload: gz, priority: prio}}, 0
	}
	if len(traces) <= 1 {
		return nil, len(traces)
	}
	mid := len(traces) / 2
	left, d1 := compressTracesHalving(base, traces[:mid], maxBytes)
	right, d2 := compressTracesHalving(base, traces[mid:], maxBytes)
	return append(left, right...), d1 + d2
}

func estimateTraceBundleBytes(tb *otelwire.TraceBundle) int {
	sz := 256 + len(tb.RootSpanName) + len(tb.ErrorType) + len(tb.ErrorMessage)
	for i := range tb.Spans {
		s := &tb.Spans[i]
		sz += 160 + len(s.Name) + len(s.StatusMessage)
		for k, v := range s.Attributes {
			sz += len(k) + len(v) + 8
		}
		for _, ev := range s.Events {
			sz += 48 + len(ev.Name)
			for k, v := range ev.Attributes {
				sz += len(k) + len(v) + 8
			}
		}
	}
	return sz
}

func compressBatch(b *otelwire.UplinkBatch) ([]byte, bool) {
	raw, err := json.Marshal(b)
	if err != nil {
		return nil, false
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, false
	}
	if err := zw.Close(); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

func hasErrorTrace(ts []otelwire.TraceBundle) bool {
	for _, t := range ts {
		if t.Status == "error" || t.ErrorSpanCount > 0 {
			return true
		}
	}
	return false
}
