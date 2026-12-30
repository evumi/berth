package core

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

var validS3BucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// Platform-wide tiered telemetry retention bounds and defaults (up to 3 years).
const (
	TelemetryMinWarmDays          = 30
	TelemetryDefaultWarmDays      = 365
	TelemetryMaxRetentionDays     = 1095 // 3 years
	TelemetryMinEdgeHotDays       = 7
	TelemetryDefaultEdgeHotDays   = 30
	TelemetryMaxEdgeHotDays       = 90
	TelemetryMinMetrics1hDays     = 7
	TelemetryDefaultMetrics1hDays = 90
	TelemetryMaxMetrics1hDays     = 90
	TelemetryDefaultMetrics1mDays = 7
	TelemetryMinWarmMaxMB         = 64
	TelemetryDefaultWarmMaxMB     = 512
	TelemetryMaxStorageMB         = 102400 // 100 GiB per org

	TelemetryMinColdDays          = 90
	TelemetryDefaultColdDays      = 365
	TelemetryMinColdLocalMaxMB    = 64
	TelemetryDefaultColdLocalMaxMB = 1024 // 1 GiB per org local staging / local-only cap

	ColdArchiveModeOff    = "off"
	ColdArchiveModeLocal  = "local"
	ColdArchiveModeS3     = "s3"
	ColdArchiveModeS3Only = "s3_only"

	ColdArchiveEncEncrypted = "encrypted"
	ColdArchiveEncPlaintext = "plaintext"

	ColdArchiveOverflowFIFO  = "fifo_with_alert"
	ColdArchiveOverflowPause = "pause_prune"

	ColdDatasetOTelTraces = "otel-traces"
	ColdDatasetWAFEvents  = "waf-events"
	ColdDatasetEdgeEvents = "edge-events"

	RawIngestMinFlushSeconds     = 5
	RawIngestDefaultFlushSeconds = 20
	RawIngestMaxFlushSeconds     = 300
	RawIngestMinFlushRows        = 1000
	RawIngestDefaultFlushRows    = 32768
	RawIngestMaxFlushRows        = 250000
	RawIngestMinBufferMB         = 16
	RawIngestDefaultBufferMB     = 64
	RawIngestMaxBufferMB         = 1024
	CompactionMinPartsLower      = 2
	CompactionDefaultMinParts    = 8
	CompactionMinPartsUpper      = 200
	CompactionMinTargetMB        = 16
	CompactionDefaultTargetMB    = 128
	CompactionMaxTargetMB        = 512

	DuckDBMinMemoryMB        = 128
	DuckDBDefaultMemoryMB    = 1024
	DuckDBMaxMemoryMB        = 16384
	DuckDBMinThreads         = 1
	DuckDBDefaultThreads     = 2
	DuckDBMaxThreads         = 32
	DuckDBMinTimeoutSeconds  = 5
	DuckDBDefaultTimeoutSec  = 30
	DuckDBMaxTimeoutSeconds  = 300
	DuckDBMinMaxScanMB       = 64
	DuckDBDefaultMaxScanMB   = 4096
	DuckDBMaxMaxScanMB       = 65536
)

// ColdArchiveDatasets lists all supported raw Parquet archive dataset keys in canonical order.
var ColdArchiveDatasets = []string{ColdDatasetOTelTraces, ColdDatasetWAFEvents, ColdDatasetEdgeEvents}

// TelemetryRawIngestConfig controls 100% full-fidelity micro-batch Parquet ingest and
// background compaction for high-traffic workloads (millions of daily visitors).
type TelemetryRawIngestConfig struct {
	Enabled              bool `json:"enabled"`
	FlushIntervalSeconds int  `json:"flush_interval_seconds"`
	FlushMaxRows         int  `json:"flush_max_rows"`
	MaxBufferMBPerNode   int  `json:"max_buffer_mb_per_node"`
	CompactionEnabled    bool `json:"compaction_enabled"`
	CompactionMinParts   int  `json:"compaction_min_parts"`
	CompactionTargetMB   int  `json:"compaction_target_mb"`
}

// TelemetryDuckDBConfig controls the optional on-demand isolated read-only DuckDB query plugin.
// When disabled or idle, zero DuckDB processes or RAM are resident.
type TelemetryDuckDBConfig struct {
	Enabled        bool `json:"enabled"`
	MemoryLimitMB  int  `json:"memory_limit_mb"`
	Threads        int  `json:"threads"`
	TimeoutSeconds int  `json:"timeout_seconds"`
	MaxScanMB      int  `json:"max_scan_mb"`
}

// TelemetryColdS3Config stores non-secret S3/R2 target settings for cold raw archival.
// Access keys are sealed separately via secrets.Box.SealSystemSecret; API responses expose
// only CredentialsConfigured and AccessKeyLast4.
type TelemetryColdS3Config struct {
	Endpoint              string `json:"endpoint"`
	Bucket                string `json:"bucket"`
	Region                string `json:"region"`
	Prefix                string `json:"prefix"`
	ForcePathStyle        bool   `json:"force_path_style"`
	AllowHTTP             bool   `json:"-"` // operator/test-only; never writable via HTTP API
	CredentialsConfigured bool   `json:"credentials_configured,omitempty"`
	AccessKeyLast4        string `json:"access_key_last4,omitempty"`
}

// TelemetryColdArchiveConfig controls Step 2 raw detail Parquet cold archival.
type TelemetryColdArchiveConfig struct {
	Mode           string                `json:"mode"` // off | local | s3 | s3_only
	Datasets       []string              `json:"datasets"`
	RetentionDays  int                   `json:"retention_days"`
	MaxLocalMBOrg  int                   `json:"max_local_mb_per_org"`
	Encryption     string                `json:"encryption"`      // encrypted | plaintext
	OverflowPolicy string                `json:"overflow_policy"` // fifo_with_alert | pause_prune
	S3             TelemetryColdS3Config `json:"s3"`
}

// TelemetryPlatform is the platform-wide configuration for tiered hot/warm/cold telemetry
// stored under <DataDir>/telemetry, <DataDir>/otel, and <DataDir>/archive.
type TelemetryPlatform struct {
	EdgeHotDays      int                        `json:"edge_hot_days"`
	EdgeWarmDays     int                        `json:"edge_warm_days"`
	EdgeHLLPrecision int                        `json:"edge_hll_precision"`
	Metrics1hDays    int                        `json:"metrics_1h_days"`
	MetricsWarmDays  int                        `json:"metrics_warm_days"`
	OTelWarmDays     int                        `json:"otel_warm_days"`
	WAFWarmDays      int                        `json:"waf_warm_days"`
	WarmMaxMBPerOrg  int                        `json:"warm_max_mb_per_org"`
	ColdArchive      TelemetryColdArchiveConfig `json:"cold_archive"`
	RawIngest        TelemetryRawIngestConfig   `json:"raw_ingest"`
	DuckDBQuery      TelemetryDuckDBConfig      `json:"duckdb_query"`
}

// DefaultTelemetryPlatform returns safe default settings (1-year warm rollups, cold archive off).
func DefaultTelemetryPlatform() TelemetryPlatform {
	return TelemetryPlatform{
		EdgeHotDays:      TelemetryDefaultEdgeHotDays,
		EdgeWarmDays:     TelemetryDefaultWarmDays,
		EdgeHLLPrecision: EdgeTrafficHLLPrecision,
		Metrics1hDays:    TelemetryDefaultMetrics1hDays,
		MetricsWarmDays:  TelemetryDefaultWarmDays,
		OTelWarmDays:     TelemetryDefaultWarmDays,
		WAFWarmDays:      TelemetryDefaultWarmDays,
		WarmMaxMBPerOrg:  TelemetryDefaultWarmMaxMB,
		ColdArchive: TelemetryColdArchiveConfig{
			Mode:           ColdArchiveModeOff,
			Datasets:       []string{ColdDatasetOTelTraces, ColdDatasetWAFEvents},
			RetentionDays:  TelemetryDefaultColdDays,
			MaxLocalMBOrg:  TelemetryDefaultColdLocalMaxMB,
			Encryption:     ColdArchiveEncEncrypted,
			OverflowPolicy: ColdArchiveOverflowFIFO,
			S3: TelemetryColdS3Config{
				Prefix: "berth-cold-archive",
			},
		},
		RawIngest: TelemetryRawIngestConfig{
			Enabled:              false,
			FlushIntervalSeconds: RawIngestDefaultFlushSeconds,
			FlushMaxRows:         RawIngestDefaultFlushRows,
			MaxBufferMBPerNode:   RawIngestDefaultBufferMB,
			CompactionEnabled:    true,
			CompactionMinParts:   CompactionDefaultMinParts,
			CompactionTargetMB:   CompactionDefaultTargetMB,
		},
		DuckDBQuery: TelemetryDuckDBConfig{
			Enabled:        false,
			MemoryLimitMB:  DuckDBDefaultMemoryMB,
			Threads:        DuckDBDefaultThreads,
			TimeoutSeconds: DuckDBDefaultTimeoutSec,
			MaxScanMB:      DuckDBDefaultMaxScanMB,
		},
	}
}

// NormalizeTelemetryPlatform fills defaults and validates all bounds (up to 1095 days / 3 years).
func NormalizeTelemetryPlatform(p TelemetryPlatform) (TelemetryPlatform, error) {
	def := DefaultTelemetryPlatform()
	if p.EdgeHotDays == 0 {
		p.EdgeHotDays = def.EdgeHotDays
	}
	if p.EdgeWarmDays == 0 {
		p.EdgeWarmDays = def.EdgeWarmDays
	}
	if p.EdgeHLLPrecision == 0 {
		p.EdgeHLLPrecision = def.EdgeHLLPrecision
	}
	if p.Metrics1hDays == 0 {
		p.Metrics1hDays = def.Metrics1hDays
	}
	if p.MetricsWarmDays == 0 {
		p.MetricsWarmDays = def.MetricsWarmDays
	}
	if p.OTelWarmDays == 0 {
		p.OTelWarmDays = def.OTelWarmDays
	}
	if p.WAFWarmDays == 0 {
		p.WAFWarmDays = def.WAFWarmDays
	}
	if p.WarmMaxMBPerOrg == 0 {
		p.WarmMaxMBPerOrg = def.WarmMaxMBPerOrg
	}

	if !ValidEdgeHLLPrecision(p.EdgeHLLPrecision) {
		return p, fmt.Errorf("edge_hll_precision must be 10, 12, or 14: %w", ErrInvalid)
	}

	if p.EdgeHotDays < TelemetryMinEdgeHotDays || p.EdgeHotDays > TelemetryMaxEdgeHotDays {
		return p, fmt.Errorf("edge_hot_days must be %d to %d: %w", TelemetryMinEdgeHotDays, TelemetryMaxEdgeHotDays, ErrInvalid)
	}
	if p.EdgeWarmDays < TelemetryMinWarmDays || p.EdgeWarmDays > TelemetryMaxRetentionDays {
		return p, fmt.Errorf("edge_warm_days must be %d to %d: %w", TelemetryMinWarmDays, TelemetryMaxRetentionDays, ErrInvalid)
	}
	if p.EdgeWarmDays < p.EdgeHotDays {
		return p, fmt.Errorf("edge_warm_days cannot be shorter than edge_hot_days: %w", ErrInvalid)
	}
	if p.Metrics1hDays < TelemetryMinMetrics1hDays || p.Metrics1hDays > TelemetryMaxMetrics1hDays {
		return p, fmt.Errorf("metrics_1h_days must be %d to %d: %w", TelemetryMinMetrics1hDays, TelemetryMaxMetrics1hDays, ErrInvalid)
	}
	if p.MetricsWarmDays < TelemetryMinWarmDays || p.MetricsWarmDays > TelemetryMaxRetentionDays {
		return p, fmt.Errorf("metrics_warm_days must be %d to %d: %w", TelemetryMinWarmDays, TelemetryMaxRetentionDays, ErrInvalid)
	}
	if p.OTelWarmDays < TelemetryMinWarmDays || p.OTelWarmDays > TelemetryMaxRetentionDays {
		return p, fmt.Errorf("otel_warm_days must be %d to %d: %w", TelemetryMinWarmDays, TelemetryMaxRetentionDays, ErrInvalid)
	}
	if p.WAFWarmDays < TelemetryMinWarmDays || p.WAFWarmDays > TelemetryMaxRetentionDays {
		return p, fmt.Errorf("waf_warm_days must be %d to %d: %w", TelemetryMinWarmDays, TelemetryMaxRetentionDays, ErrInvalid)
	}
	if p.WarmMaxMBPerOrg < TelemetryMinWarmMaxMB || p.WarmMaxMBPerOrg > TelemetryMaxStorageMB {
		return p, fmt.Errorf("warm_max_mb_per_org must be %d to %d: %w", TelemetryMinWarmMaxMB, TelemetryMaxStorageMB, ErrInvalid)
	}

	ca := p.ColdArchive
	ca.Mode = strings.ToLower(strings.TrimSpace(ca.Mode))
	if ca.Mode == "" {
		ca.Mode = ColdArchiveModeOff
	}
	switch ca.Mode {
	case ColdArchiveModeOff, ColdArchiveModeLocal, ColdArchiveModeS3, ColdArchiveModeS3Only:
	default:
		return p, fmt.Errorf("cold_archive.mode must be off, local, s3, or s3_only: %w", ErrInvalid)
	}

	if ca.RetentionDays == 0 {
		ca.RetentionDays = def.ColdArchive.RetentionDays
	}
	if ca.RetentionDays < TelemetryMinColdDays || ca.RetentionDays > TelemetryMaxRetentionDays {
		return p, fmt.Errorf("cold_archive.retention_days must be %d to %d: %w", TelemetryMinColdDays, TelemetryMaxRetentionDays, ErrInvalid)
	}
	if ca.MaxLocalMBOrg == 0 {
		ca.MaxLocalMBOrg = def.ColdArchive.MaxLocalMBOrg
	}
	if ca.MaxLocalMBOrg < TelemetryMinColdLocalMaxMB || ca.MaxLocalMBOrg > TelemetryMaxStorageMB {
		return p, fmt.Errorf("cold_archive.max_local_mb_per_org must be %d to %d: %w", TelemetryMinColdLocalMaxMB, TelemetryMaxStorageMB, ErrInvalid)
	}

	ca.Encryption = strings.ToLower(strings.TrimSpace(ca.Encryption))
	if ca.Encryption == "" {
		ca.Encryption = ColdArchiveEncEncrypted
	}
	if ca.Encryption != ColdArchiveEncEncrypted && ca.Encryption != ColdArchiveEncPlaintext {
		return p, fmt.Errorf("cold_archive.encryption must be encrypted or plaintext: %w", ErrInvalid)
	}

	ca.OverflowPolicy = strings.ToLower(strings.TrimSpace(ca.OverflowPolicy))
	if ca.OverflowPolicy == "" {
		ca.OverflowPolicy = ColdArchiveOverflowFIFO
	}
	if ca.OverflowPolicy != ColdArchiveOverflowFIFO && ca.OverflowPolicy != ColdArchiveOverflowPause {
		return p, fmt.Errorf("cold_archive.overflow_policy must be fifo_with_alert or pause_prune: %w", ErrInvalid)
	}

	if len(ca.Datasets) == 0 {
		ca.Datasets = slices.Clone(def.ColdArchive.Datasets)
	} else {
		seen := make(map[string]bool, len(ca.Datasets))
		normDS := make([]string, 0, len(ca.Datasets))
		for _, ds := range ca.Datasets {
			ds = strings.ToLower(strings.TrimSpace(ds))
			if !slices.Contains(ColdArchiveDatasets, ds) {
				return p, fmt.Errorf("unknown cold_archive dataset %q: %w", ds, ErrInvalid)
			}
			if !seen[ds] {
				seen[ds] = true
				normDS = append(normDS, ds)
			}
		}
		ca.Datasets = normDS
	}

	ca.S3.Endpoint = strings.TrimSpace(ca.S3.Endpoint)
	ca.S3.Bucket = strings.TrimSpace(ca.S3.Bucket)
	ca.S3.Region = strings.TrimSpace(ca.S3.Region)
	ca.S3.Prefix = strings.Trim(strings.TrimSpace(ca.S3.Prefix), "/")
	if ca.S3.Prefix == "" {
		ca.S3.Prefix = "berth-cold-archive"
	}
	if strings.Contains(ca.S3.Prefix, "..") || strings.ContainsAny(ca.S3.Prefix, "\\\r\n\x00?# ") {
		return p, fmt.Errorf("cold_archive.s3.prefix contains invalid characters: %w", ErrInvalid)
	}
	if ca.S3.Region != "" && strings.ContainsAny(ca.S3.Region, "/\\\r\n\x00?# ") {
		return p, fmt.Errorf("cold_archive.s3.region contains invalid characters: %w", ErrInvalid)
	}
	if ca.S3.Bucket != "" && !validS3BucketName.MatchString(ca.S3.Bucket) {
		return p, fmt.Errorf("cold_archive.s3.bucket must be a valid bucket name (3–63 lowercase letters, digits, dots, or hyphens): %w", ErrInvalid)
	}
	if ca.S3.Endpoint != "" {
		u, err := url.Parse(ca.S3.Endpoint)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			(u.Path != "" && u.Path != "/") ||
			(u.Scheme != "https" && !(ca.S3.AllowHTTP && u.Scheme == "http")) {
			return p, fmt.Errorf("cold_archive.s3.endpoint must be an HTTPS origin: %w", ErrInvalid)
		}
	}
	if ca.Mode == ColdArchiveModeS3 || ca.Mode == ColdArchiveModeS3Only {
		if ca.S3.Endpoint == "" || ca.S3.Bucket == "" {
			return p, fmt.Errorf("cold_archive.s3.endpoint and bucket are required for %s mode: %w", ca.Mode, ErrInvalid)
		}
	}
	p.ColdArchive = ca

	ri := p.RawIngest
	if ri.FlushIntervalSeconds == 0 {
		ri.FlushIntervalSeconds = def.RawIngest.FlushIntervalSeconds
	}
	if ri.FlushMaxRows == 0 {
		ri.FlushMaxRows = def.RawIngest.FlushMaxRows
	}
	if ri.MaxBufferMBPerNode == 0 {
		ri.MaxBufferMBPerNode = def.RawIngest.MaxBufferMBPerNode
	}
	if ri.CompactionMinParts == 0 {
		ri.CompactionMinParts = def.RawIngest.CompactionMinParts
	}
	if ri.CompactionTargetMB == 0 {
		ri.CompactionTargetMB = def.RawIngest.CompactionTargetMB
	}
	if ri.FlushIntervalSeconds < RawIngestMinFlushSeconds || ri.FlushIntervalSeconds > RawIngestMaxFlushSeconds {
		return p, fmt.Errorf("raw_ingest.flush_interval_seconds must be %d to %d: %w", RawIngestMinFlushSeconds, RawIngestMaxFlushSeconds, ErrInvalid)
	}
	if ri.FlushMaxRows < RawIngestMinFlushRows || ri.FlushMaxRows > RawIngestMaxFlushRows {
		return p, fmt.Errorf("raw_ingest.flush_max_rows must be %d to %d: %w", RawIngestMinFlushRows, RawIngestMaxFlushRows, ErrInvalid)
	}
	if ri.MaxBufferMBPerNode < RawIngestMinBufferMB || ri.MaxBufferMBPerNode > RawIngestMaxBufferMB {
		return p, fmt.Errorf("raw_ingest.max_buffer_mb_per_node must be %d to %d: %w", RawIngestMinBufferMB, RawIngestMaxBufferMB, ErrInvalid)
	}
	if ri.CompactionMinParts < CompactionMinPartsLower || ri.CompactionMinParts > CompactionMinPartsUpper {
		return p, fmt.Errorf("raw_ingest.compaction_min_parts must be %d to %d: %w", CompactionMinPartsLower, CompactionMinPartsUpper, ErrInvalid)
	}
	if ri.CompactionTargetMB < CompactionMinTargetMB || ri.CompactionTargetMB > CompactionMaxTargetMB {
		return p, fmt.Errorf("raw_ingest.compaction_target_mb must be %d to %d: %w", CompactionMinTargetMB, CompactionMaxTargetMB, ErrInvalid)
	}
	if ri.Enabled && ca.Mode == ColdArchiveModeOff {
		return p, fmt.Errorf("raw_ingest requires cold_archive.mode to be local, s3, or s3_only: %w", ErrInvalid)
	}
	p.RawIngest = ri

	dq := p.DuckDBQuery
	if dq.MemoryLimitMB == 0 {
		dq.MemoryLimitMB = def.DuckDBQuery.MemoryLimitMB
	}
	if dq.Threads == 0 {
		dq.Threads = def.DuckDBQuery.Threads
	}
	if dq.TimeoutSeconds == 0 {
		dq.TimeoutSeconds = def.DuckDBQuery.TimeoutSeconds
	}
	if dq.MaxScanMB == 0 {
		dq.MaxScanMB = def.DuckDBQuery.MaxScanMB
	}
	if dq.MemoryLimitMB < DuckDBMinMemoryMB || dq.MemoryLimitMB > DuckDBMaxMemoryMB {
		return p, fmt.Errorf("duckdb_query.memory_limit_mb must be %d to %d: %w", DuckDBMinMemoryMB, DuckDBMaxMemoryMB, ErrInvalid)
	}
	if dq.Threads < DuckDBMinThreads || dq.Threads > DuckDBMaxThreads {
		return p, fmt.Errorf("duckdb_query.threads must be %d to %d: %w", DuckDBMinThreads, DuckDBMaxThreads, ErrInvalid)
	}
	if dq.TimeoutSeconds < DuckDBMinTimeoutSeconds || dq.TimeoutSeconds > DuckDBMaxTimeoutSeconds {
		return p, fmt.Errorf("duckdb_query.timeout_seconds must be %d to %d: %w", DuckDBMinTimeoutSeconds, DuckDBMaxTimeoutSeconds, ErrInvalid)
	}
	if dq.MaxScanMB < DuckDBMinMaxScanMB || dq.MaxScanMB > DuckDBMaxMaxScanMB {
		return p, fmt.Errorf("duckdb_query.max_scan_mb must be %d to %d: %w", DuckDBMinMaxScanMB, DuckDBMaxMaxScanMB, ErrInvalid)
	}
	p.DuckDBQuery = dq

	return p, nil
}

// ServiceMetricRollupPoint is a service/environment-scoped 1h or 1d resource rollup.
type ServiceMetricRollupPoint struct {
	At          time.Time `json:"at"`
	CPUMilliAvg int64     `json:"cpu_milli_avg"`
	CPUMilliMax int64     `json:"cpu_milli_max"`
	MemoryMBAvg int64     `json:"memory_mb_avg"`
	MemoryMBMax int64     `json:"memory_mb_max"`
	NetRxBytes  int64     `json:"net_rx_bytes"`
	NetTxBytes  int64     `json:"net_tx_bytes"`
	ReplicasAvg float64   `json:"replicas_avg"`
	ReplicasMax int       `json:"replicas_max"`
	SampleCount int64     `json:"sample_count"`
}

// NodeMetricRollupPoint is a node-scoped 1h or 1d memory rollup.
type NodeMetricRollupPoint struct {
	NodeID           string    `json:"node_id,omitempty"`
	At               time.Time `json:"at"`
	Detailed         bool      `json:"detailed"`
	TotalMB          int64     `json:"total_mb"`
	UsedMBAvg        int64     `json:"used_mb_avg"`
	UsedMBMax        int64     `json:"used_mb_max"`
	WorkloadsMBAvg   int64     `json:"workloads_mb_avg"`
	WorkloadsMBMax   int64     `json:"workloads_mb_max"`
	BuildkitMBAvg    int64     `json:"buildkit_mb_avg"`
	IngressMBAvg     int64     `json:"ingress_mb_avg"`
	ProxiesMBAvg     int64     `json:"proxies_mb_avg"`
	RegistryMBAvg    int64     `json:"registry_mb_avg"`
	AgentMBAvg       int64     `json:"agent_mb_avg"`
	PanelMBAvg       int64     `json:"panel_mb_avg"`
	SystemOtherMBAvg int64     `json:"system_other_mb_avg"`
	HeadscaleMBAvg   *int64    `json:"headscale_mb_avg"` // nil: never reported in this span
	SampleCount      int64     `json:"sample_count"`
}

// HTTPMetricRollupPoint is a service/environment-scoped 1h or 1d HTTP router rollup.
type HTTPMetricRollupPoint struct {
	At        time.Time     `json:"at"`
	Requests  int64         `json:"requests"`
	AvgQPS    float64       `json:"avg_qps"`
	PeakQPS   float64       `json:"peak_qps"`
	Status2xx int64         `json:"status_2xx"`
	Status3xx int64         `json:"status_3xx"`
	Status4xx int64         `json:"status_4xx"`
	Status5xx int64         `json:"status_5xx"`
	Statuses  map[int]int64 `json:"statuses"`
}

// WAFDailyStat is one daily WAF event count row aggregated by (project, service, env, day, action, rule).
type WAFDailyStat struct {
	Day           time.Time `json:"day"`
	ProjectID     string    `json:"project_id"`
	ServiceID     string    `json:"service_id"`
	EnvironmentID string    `json:"environment_id"`
	Action        string    `json:"action"`
	RuleID        int       `json:"rule_id"`
	Count         int64     `json:"count"`
}

// TelemetryOrgUsage reports one organization's hot, warm, and cold telemetry storage footprint.
type TelemetryOrgUsage struct {
	OrgID           string `json:"org_id"`
	OrgSlug         string `json:"org_slug"`
	HotBytes        int64  `json:"hot_bytes"`
	WarmBytes       int64  `json:"warm_bytes"`
	WarmYears       []int  `json:"warm_years"`
	OTelWarmBytes   int64  `json:"otel_warm_bytes"`
	ColdLocalBytes  int64  `json:"cold_local_bytes"`
	ColdRemoteBytes int64  `json:"cold_remote_bytes"`
	ColdPartitions  int    `json:"cold_partitions"`
	TotalBytes      int64  `json:"total_bytes"`
}

// ColdArchivePartition describes one sealed daily Parquet partition in cold storage.
type ColdArchivePartition struct {
	OrgID         string    `json:"org_id"`
	OrgSlug       string    `json:"org_slug"`
	Dataset       string    `json:"dataset"`    // otel-traces | waf-events | edge-events
	DayUTC        string    `json:"day_utc"`    // YYYY-MM-DD
	Part          string    `json:"part"`       // part-0001.parquet.berth | part-0001.parquet
	Encrypted     bool      `json:"encrypted"`
	Compacted     bool      `json:"compacted,omitempty"`
	RowCount      int64     `json:"row_count"`
	SizeBytes     int64     `json:"size_bytes"`
	SHA256        string    `json:"sha256"`
	MinTime       time.Time `json:"min_time"`
	MaxTime       time.Time `json:"max_time"`
	LocalPresent  bool      `json:"local_present"`
	RemoteKey     string    `json:"remote_key,omitempty"`
	RemoteSynced  bool      `json:"remote_synced"`
	CreatedAt     time.Time `json:"created_at"`
}
