package edge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"

	"github.com/evumi/berth/internal/core"
)

var rawZstdCodec = &zstd.Codec{Level: zstd.DefaultLevel}

// ErrPermanentRawBatch marks a raw Parquet micro-batch rejection that will never succeed on retry
// (e.g. deleted org, invalid dataset/payload, or permission denied) so spool replay discards it
// rather than head-of-line blocking other organizations.
var ErrPermanentRawBatch = errors.New("permanent raw parquet batch error")

const (
	rawIngestShards         = 16
	rawParquetRowGroup      = 65536
	maxSpoolFilesOnDisk     = 256
	estimatedEventBytes     = 256      // the struct; its strings are added (eventBytes)
	maxSafeInlineBatchBytes = 12 << 20 // stay comfortably under gRPC 16 MiB MaxRecvMsgSize
)

// RawParquetBatch is one encoded, Zstd-compressed Parquet micro-batch produced by an ingress node
// for a single (orgID, dataset, dayUTC) partition.
type RawParquetBatch struct {
	OrgID      string `json:"org_id"`
	Dataset    string `json:"dataset"`
	DayUTC     string `json:"day_utc"`
	RowCount   int64  `json:"row_count"`
	MinAtNS    int64  `json:"min_at_ns"`
	MaxAtNS    int64  `json:"max_at_ns"`
	SHA256     string `json:"sha256"`
	SizeBytes  int64  `json:"size_bytes"`
	ParquetRaw []byte `json:"-"`
}

// RawParquetSink delivers encoded Zstd Parquet micro-batches to S3/R2 (via panel-signed presigned
// PUT URL + commit) or directly to berth-panel over mTLS in local/encrypted mode.
type RawParquetSink interface {
	DeliverRawParquetBatch(ctx context.Context, batch RawParquetBatch) error
}

// RawParquetSinkFunc adapts a plain function to RawParquetSink.
type RawParquetSinkFunc func(ctx context.Context, batch RawParquetBatch) error

func (f RawParquetSinkFunc) DeliverRawParquetBatch(ctx context.Context, batch RawParquetBatch) error {
	return f(ctx, batch)
}

// RawIngestRuntimeConfig carries live-updatable micro-batch parameters pushed from berth-panel.
type RawIngestRuntimeConfig struct {
	Enabled              bool
	EdgeHLLPrecision     int
	FlushIntervalSeconds int
	FlushMaxRows         int
	MaxBufferMB          int
}

type edgeRawIngestConfig struct {
	NodeID   string
	SpoolDir string
	Sink     RawParquetSink
	Now      func() time.Time
	Log      *slog.Logger
}

type rawEventShard struct {
	mu     sync.Mutex
	events []core.EdgeTrafficEvent
	bytes  int64 // eventBytes of events
}

// eventBytes is about what a buffered event holds in memory.
func eventBytes(ev *core.EdgeTrafficEvent) int64 {
	return estimatedEventBytes + int64(len(ev.Path)+len(ev.RouteKey)+len(ev.Host)+len(ev.Method)+len(ev.ReferrerHost)+len(ev.RequestID)+len(ev.VisitorHash))
}

// edgeRawIngestor buffers 100% of raw Edge HTTP events across 16 low-contention shards,
// encodes Zstd Parquet micro-batches in pure Go, and delivers them asynchronously with
// local disk spooling on transient uplink/S3 failures.
type edgeRawIngestor struct {
	nodeID   string
	spoolDir string
	now      func() time.Time
	log      *slog.Logger

	sinkMu sync.RWMutex
	sink   RawParquetSink

	enabled       atomic.Bool
	flushMaxRows  atomic.Int64
	maxBufferByte atomic.Int64
	flushSec      atomic.Int64

	pendingRows  atomic.Int64
	pendingBytes atomic.Int64
	dropped      atomic.Uint64
	flushedRows  atomic.Uint64
	flushedParts atomic.Uint64
	spoolSeq     atomic.Uint64

	shards     [rawIngestShards]rawEventShard
	flushCh    chan struct{}
	flushMu    sync.Mutex
	spoolMu    sync.Mutex
	dayStrings map[int64]string

	loopMu     sync.Mutex
	loopCancel context.CancelFunc
	loopDone   chan struct{}
}

func newEdgeRawIngestor(cfg edgeRawIngestConfig) *edgeRawIngestor {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	in := &edgeRawIngestor{
		nodeID:   cfg.NodeID,
		spoolDir: cfg.SpoolDir,
		sink:     cfg.Sink,
		now:      cfg.Now,
		log:      cfg.Log,
		flushCh:  make(chan struct{}, 1),
	}
	in.flushMaxRows.Store(core.RawIngestDefaultFlushRows)
	in.maxBufferByte.Store(int64(core.RawIngestDefaultBufferMB) << 20)
	in.flushSec.Store(core.RawIngestDefaultFlushSeconds)
	return in
}

func (in *edgeRawIngestor) SetSink(s RawParquetSink) {
	in.sinkMu.Lock()
	in.sink = s
	in.sinkMu.Unlock()
}

func (in *edgeRawIngestor) getSink() RawParquetSink {
	in.sinkMu.RLock()
	s := in.sink
	in.sinkMu.RUnlock()
	return s
}

func (in *edgeRawIngestor) Configure(cfg RawIngestRuntimeConfig) {
	if cfg.FlushIntervalSeconds >= core.RawIngestMinFlushSeconds && cfg.FlushIntervalSeconds <= core.RawIngestMaxFlushSeconds {
		in.flushSec.Store(int64(cfg.FlushIntervalSeconds))
	}
	if cfg.FlushMaxRows >= core.RawIngestMinFlushRows && cfg.FlushMaxRows <= core.RawIngestMaxFlushRows {
		in.flushMaxRows.Store(int64(cfg.FlushMaxRows))
	}
	if cfg.MaxBufferMB >= core.RawIngestMinBufferMB && cfg.MaxBufferMB <= core.RawIngestMaxBufferMB {
		in.maxBufferByte.Store(int64(cfg.MaxBufferMB) << 20)
	}
	in.enabled.Store(cfg.Enabled)
	if cfg.Enabled {
		in.ensureLoop()
	}
}

func (in *edgeRawIngestor) ensureLoop() {
	in.loopMu.Lock()
	if in.loopCancel != nil {
		in.loopMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	in.loopCancel = cancel
	in.loopDone = done
	in.loopMu.Unlock()

	go func() {
		defer close(done)
		for {
			wait := time.Duration(in.flushSec.Load()) * time.Second
			if wait < time.Second {
				wait = time.Second
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				flushCtx, c := context.WithTimeout(context.Background(), 15*time.Second)
				_ = in.FlushNow(flushCtx)
				c()
				return
			case <-in.flushCh:
				timer.Stop()
			case <-timer.C:
			}
			if !in.enabled.Load() && in.pendingRows.Load() == 0 {
				continue
			}
			flushCtx, c := context.WithTimeout(ctx, 30*time.Second)
			if err := in.FlushNow(flushCtx); err != nil && !errors.Is(err, context.Canceled) {
				in.log.Warn("edge: raw parquet micro-batch flush deferred", "err", err)
			}
			c()
		}
	}()
}

func (in *edgeRawIngestor) Stop() {
	in.loopMu.Lock()
	cancel := in.loopCancel
	done := in.loopDone
	in.loopCancel = nil
	in.loopDone = nil
	in.loopMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// Enqueue records one 100% full-fidelity raw Edge HTTP event into the sharded ring buffer.
// When raw ingest is disabled, returns after a single atomic load with zero allocations.
func (in *edgeRawIngestor) Enqueue(ev core.EdgeTrafficEvent) {
	if !in.enabled.Load() {
		return
	}
	if ev.OrgID == "" || ev.ServiceID == "" || ev.EnvironmentID == "" {
		return
	}
	if ev.NodeID == "" {
		ev.NodeID = in.nodeID
	}
	if in.pendingBytes.Load() >= in.maxBufferByte.Load() {
		in.dropped.Add(1)
		in.signalFlush()
		return
	}
	idx := trafficShardIndex(ev.OrgID, ev.ServiceID, ev.EnvironmentID) & (rawIngestShards - 1)
	sh := &in.shards[idx]
	sh.mu.Lock()
	sh.events = append(sh.events, ev)
	rows, size := in.pendingRows.Add(1), eventBytes(&ev)
	sh.bytes += size
	in.pendingBytes.Add(size)
	sh.mu.Unlock()

	if rows >= in.flushMaxRows.Load() {
		in.signalFlush()
	}
}

func (in *edgeRawIngestor) signalFlush() {
	select {
	case in.flushCh <- struct{}{}:
	default:
	}
}

// FlushNow drains all buffered raw events, encodes Zstd Parquet micro-batches per (org, dayUTC),
// delivers them through the configured sink, and replays any locally spooled batches.
func (in *edgeRawIngestor) FlushNow(ctx context.Context) error {
	in.flushMu.Lock()
	defer in.flushMu.Unlock()

	var firstErr error
	sink := in.getSink()

	// Replay previously spooled files first so temporal order stays clean.
	if err := in.drainSpoolLocked(ctx, sink); err != nil && firstErr == nil {
		firstErr = err
	}

	taken, total := in.drainShards()
	if total == 0 {
		return firstErr
	}

	type groupKey struct {
		orgID  string
		dayNum int64
	}
	groups := make(map[groupKey][]core.EdgeTrafficEvent, 8)
	for i := range taken {
		evs := taken[i]
		for j := range evs {
			ev := &evs[j]
			gk := groupKey{orgID: ev.OrgID, dayNum: utcDayFromNS(ev.AtNS)}
			groups[gk] = append(groups[gk], *ev)
		}
	}

	type flushJob struct {
		orgID  string
		dayUTC string
		rows   []core.EdgeTrafficEvent
	}
	jobs := make([]flushJob, 0, len(groups))
	for gk, rows := range groups {
		jobs = append(jobs, flushJob{
			orgID:  gk.orgID,
			dayUTC: in.formatUTCDayLocked(gk.dayNum),
			rows:   rows,
		})
	}
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].orgID != jobs[j].orgID {
			return jobs[i].orgID < jobs[j].orgID
		}
		return jobs[i].dayUTC < jobs[j].dayUTC
	})

	runJob := func(job flushJob) error {
		batches, err := encodeBoundedEdgeBatches(job.orgID, job.dayUTC, job.rows, maxSafeInlineBatchBytes)
		if err != nil {
			return err
		}
		var jobErr error
		for _, batch := range batches {
			if sink == nil {
				in.spoolMu.Lock()
				err := in.writeSpoolLocked(batch)
				in.spoolMu.Unlock()
				if err != nil && jobErr == nil {
					jobErr = err
				}
				continue
			}
			if err := sink.DeliverRawParquetBatch(ctx, batch); err != nil {
				if jobErr == nil {
					jobErr = err
				}
				if errors.Is(err, ErrPermanentRawBatch) {
					in.log.Warn("edge: dropping permanently rejected raw parquet batch", "org", job.orgID, "day", job.dayUTC, "err", err)
					continue
				}
				in.spoolMu.Lock()
				spErr := in.writeSpoolLocked(batch)
				in.spoolMu.Unlock()
				if spErr != nil {
					in.log.Warn("edge: failed to spool undelivered raw parquet batch", "org", job.orgID, "err", spErr)
				}
				continue
			}
			in.flushedRows.Add(uint64(batch.RowCount))
			in.flushedParts.Add(1)
		}
		return jobErr
	}

	if len(jobs) == 1 {
		if err := runJob(jobs[0]); err != nil && firstErr == nil {
			firstErr = err
		}
		return firstErr
	}

	const maxFlushWorkers = 4
	workers := min(len(jobs), maxFlushWorkers)
	jobCh := make(chan flushJob, len(jobs))
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)

	var errMu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for job := range jobCh {
				if err := runJob(job); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

func utcDayFromNS(ns int64) int64 {
	const dayNS = int64(24 * time.Hour)
	if ns >= 0 {
		return ns / dayNS
	}
	return (ns - dayNS + 1) / dayNS
}

func (in *edgeRawIngestor) formatUTCDayLocked(dayNum int64) string {
	if s, ok := in.dayStrings[dayNum]; ok {
		return s
	}
	if in.dayStrings == nil || len(in.dayStrings) >= 32 {
		in.dayStrings = make(map[int64]string, 8)
	}
	s := time.Unix(dayNum*86400, 0).UTC().Format("2006-01-02")
	in.dayStrings[dayNum] = s
	return s
}

func encodeBoundedEdgeBatches(orgID, dayUTC string, rows []core.EdgeTrafficEvent, maxBytes int64) ([]RawParquetBatch, error) {
	b, err := encodeEdgeEventsParquet(orgID, dayUTC, rows)
	if err != nil {
		return nil, err
	}
	if maxBytes <= 0 || b.SizeBytes <= maxBytes || len(rows) <= 1 {
		return []RawParquetBatch{b}, nil
	}
	mid := len(rows) / 2
	left, err := encodeBoundedEdgeBatches(orgID, dayUTC, rows[:mid], maxBytes)
	if err != nil {
		return nil, err
	}
	right, err := encodeBoundedEdgeBatches(orgID, dayUTC, rows[mid:], maxBytes)
	if err != nil {
		return nil, err
	}
	return append(left, right...), nil
}

func (in *edgeRawIngestor) drainShards() ([rawIngestShards][]core.EdgeTrafficEvent, int) {
	var taken [rawIngestShards][]core.EdgeTrafficEvent
	total := 0
	for i := range in.shards {
		sh := &in.shards[i]
		sh.mu.Lock()
		if n := len(sh.events); n > 0 {
			taken[i] = sh.events
			sh.events = nil
			// Decrement under sh.mu so increments and decrements stay strictly balanced.
			in.pendingRows.Add(-int64(n))
			in.pendingBytes.Add(-sh.bytes)
			sh.bytes = 0
			total += n
		}
		sh.mu.Unlock()
	}
	return taken, total
}

// encodeEdgeEventsParquet sorts events by (service_id, at_ns) for optimal Parquet RowGroup
// min/max pruning and encodes them into a Zstd-compressed Parquet payload in memory.
func encodeEdgeEventsParquet(orgID, dayUTC string, rows []core.EdgeTrafficEvent) (RawParquetBatch, error) {
	if len(rows) == 0 {
		return RawParquetBatch{}, errors.New("empty edge event batch")
	}
	slices.SortFunc(rows, func(a, b core.EdgeTrafficEvent) int {
		if a.ServiceID != b.ServiceID {
			if a.ServiceID < b.ServiceID {
				return -1
			}
			return 1
		}
		if a.AtNS < b.AtNS {
			return -1
		}
		if a.AtNS > b.AtNS {
			return 1
		}
		return 0
	})
	minAt := rows[0].AtNS
	maxAt := rows[0].AtNS
	for i := 1; i < len(rows); i++ {
		if rows[i].AtNS < minAt {
			minAt = rows[i].AtNS
		}
		if rows[i].AtNS > maxAt {
			maxAt = rows[i].AtNS
		}
	}

	var buf bytes.Buffer
	pw := parquet.NewGenericWriter[core.EdgeTrafficEvent](
		&buf,
		parquet.Compression(rawZstdCodec),
		parquet.MaxRowsPerRowGroup(rawParquetRowGroup),
	)
	if _, err := pw.Write(rows); err != nil {
		return RawParquetBatch{}, fmt.Errorf("encode edge events parquet: %w", err)
	}
	if err := pw.Close(); err != nil {
		return RawParquetBatch{}, fmt.Errorf("close edge events parquet: %w", err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return RawParquetBatch{
		OrgID:      orgID,
		Dataset:    core.ColdDatasetEdgeEvents,
		DayUTC:     dayUTC,
		RowCount:   int64(len(rows)),
		MinAtNS:    minAt,
		MaxAtNS:    maxAt,
		SHA256:     hex.EncodeToString(sum[:]),
		SizeBytes:  int64(len(raw)),
		ParquetRaw: raw,
	}, nil
}

func (in *edgeRawIngestor) writeSpoolLocked(batch RawParquetBatch) error {
	if in.spoolDir == "" {
		return nil
	}
	if err := os.MkdirAll(in.spoolDir, 0o700); err != nil {
		return err
	}
	entries, _ := os.ReadDir(in.spoolDir)
	pqCount := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".parquet") {
			pqCount++
		}
	}
	if pqCount >= maxSpoolFilesOnDisk {
		in.dropped.Add(uint64(batch.RowCount))
		return errors.New("edge raw parquet spool directory full")
	}
	stem := fmt.Sprintf("%020d-%06d", in.now().UTC().UnixNano(), in.spoolSeq.Add(1))
	pqPath := filepath.Join(in.spoolDir, stem+".parquet")
	metaPath := filepath.Join(in.spoolDir, stem+".json")
	if err := os.WriteFile(pqPath+".tmp", batch.ParquetRaw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(pqPath+".tmp", pqPath); err != nil {
		_ = os.Remove(pqPath + ".tmp")
		return err
	}
	metaBytes, err := json.Marshal(batch)
	if err != nil {
		_ = os.Remove(pqPath)
		return err
	}
	if err := os.WriteFile(metaPath+".tmp", metaBytes, 0o600); err != nil {
		_ = os.Remove(pqPath)
		return err
	}
	if err := os.Rename(metaPath+".tmp", metaPath); err != nil {
		_ = os.Remove(metaPath + ".tmp")
		_ = os.Remove(pqPath)
		return err
	}
	return nil
}

func (in *edgeRawIngestor) drainSpoolLocked(ctx context.Context, sink RawParquetSink) error {
	if in.spoolDir == "" || sink == nil {
		return nil
	}
	entries, err := os.ReadDir(in.spoolDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var metas []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			metas = append(metas, e.Name())
		}
	}
	sort.Strings(metas)
	var firstErr error
	failedOrgs := make(map[string]bool)
	for _, name := range metas {
		metaPath := filepath.Join(in.spoolDir, name)
		pqPath := filepath.Join(in.spoolDir, strings.TrimSuffix(name, ".json")+".parquet")
		mb, err := os.ReadFile(metaPath)
		if err != nil {
			_ = os.Remove(metaPath)
			_ = os.Remove(pqPath)
			continue
		}
		var batch RawParquetBatch
		if err := json.Unmarshal(mb, &batch); err != nil {
			_ = os.Remove(metaPath)
			_ = os.Remove(pqPath)
			continue
		}
		// Skip further batches for an org that already failed transiently in this pass,
		// while letting other organizations' spooled batches drain cleanly.
		if failedOrgs[batch.OrgID] {
			continue
		}
		raw, err := os.ReadFile(pqPath)
		if err != nil {
			_ = os.Remove(metaPath)
			continue
		}
		sum := sha256.Sum256(raw)
		if batch.SHA256 != "" && hex.EncodeToString(sum[:]) != batch.SHA256 {
			_ = os.Remove(metaPath)
			_ = os.Remove(pqPath)
			continue
		}
		batch.ParquetRaw = raw
		batch.SizeBytes = int64(len(raw))
		if err := sink.DeliverRawParquetBatch(ctx, batch); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if errors.Is(err, ErrPermanentRawBatch) {
				in.log.Warn("edge: removing permanently rejected spool file", "org", batch.OrgID, "file", name, "err", err)
				_ = os.Remove(metaPath)
				_ = os.Remove(pqPath)
				continue
			}
			failedOrgs[batch.OrgID] = true
			continue
		}
		_ = os.Remove(metaPath)
		_ = os.Remove(pqPath)
		in.flushedRows.Add(uint64(batch.RowCount))
		in.flushedParts.Add(1)
	}
	return firstErr
}

// truncateString caps s to at most maxLen bytes without splitting multi-byte UTF-8 runes.

// ConfigureEdgeIngest applies live HLL precision and 100% raw Parquet ingest settings pushed by berth-panel.
func (s *Server) ConfigureEdgeIngest(cfg RawIngestRuntimeConfig) {
	if s.traffic != nil && cfg.EdgeHLLPrecision > 0 {
		s.traffic.setHLLPrecision(cfg.EdgeHLLPrecision)
	}
	if s.rawIngest != nil {
		s.rawIngest.Configure(cfg)
		// Attach or detach rawSink so disabled nodes pay zero per-request preprocessing cost.
		if s.traffic != nil {
			if cfg.Enabled {
				s.traffic.setRawSink(s.rawIngest.Enqueue)
			} else {
				s.traffic.setRawSink(nil)
			}
		}
	}
}

// SetRawParquetSink installs or replaces the raw Parquet micro-batch delivery sink.
func (s *Server) SetRawParquetSink(sink RawParquetSink) {
	if s.rawIngest != nil {
		s.rawIngest.SetSink(sink)
	}
}

// FlushRawEvents triggers an immediate raw Parquet micro-batch flush (used on shutdown and tests).
func (s *Server) FlushRawEvents(ctx context.Context) error {
	if s.rawIngest == nil {
		return nil
	}
	return s.rawIngest.FlushNow(ctx)
}

// StopRawIngest stops the background micro-batch flusher cleanly.
func (s *Server) StopRawIngest() {
	if s.rawIngest != nil {
		s.rawIngest.Stop()
	}
}

// RawIngestEnabled reports whether 100% raw Edge Parquet ingest is currently enabled.
func (s *Server) RawIngestEnabled() bool {
	return s.rawIngest != nil && s.rawIngest.enabled.Load()
}
