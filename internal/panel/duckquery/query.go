package duckquery

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/evumi/berth/internal/core"
)

const (
	ModeSummary    = "summary"
	ModeTimeseries = "timeseries"
	ModeBreakdown  = "breakdown"
	ModeRows       = "rows"

	defaultQueryLimit      = 50
	defaultTimeseriesLimit = 1200
	maxQueryLimit          = 500
	maxTimeseriesLimit     = 2000
	maxQueryOffset         = 10000
	maxFilterLen           = 256
	maxExplicitParquetArgs = 32
)

// QueryFilters defines strictly typed, non-SQL filter predicates for cold Parquet OLAP queries.
type QueryFilters struct {
	Host          string `json:"host,omitempty"`
	Method        string `json:"method,omitempty"`
	PathPrefix    string `json:"path_prefix,omitempty"`
	RouteKey      string `json:"route_key,omitempty"`
	TrafficClass  string `json:"traffic_class,omitempty"`
	Action        string `json:"action,omitempty"`
	StatusClass   string `json:"status_class,omitempty"` // 2xx | 3xx | 4xx | 5xx
	StatusCode    int    `json:"status_code,omitempty"`
	MinDurationMS int64  `json:"min_duration_ms,omitempty"`
	RequestID     string `json:"request_id,omitempty"`
	TraceID       string `json:"trace_id,omitempty"`
	OnlyErrors    bool   `json:"only_errors,omitempty"`
}

// QueryRequest is the typed analytical query contract accepted by POST /orgs/{org}/telemetry/query.
// Raw SQL strings are intentionally unsupported.
type QueryRequest struct {
	Dataset       string       `json:"dataset"`
	From          string       `json:"from,omitempty"`
	To            string       `json:"to,omitempty"`
	Mode          string       `json:"mode,omitempty"`
	ServiceID     string       `json:"service_id,omitempty"`
	EnvironmentID string       `json:"environment_id,omitempty"`
	ProjectID     string       `json:"project_id,omitempty"`
	GroupBy       string       `json:"group_by,omitempty"`
	Bucket        string       `json:"bucket,omitempty"` // auto | 1m | 5m | 1h | 1d
	Filters       QueryFilters `json:"filters,omitempty"`
	Limit         int          `json:"limit,omitempty"`
	Offset        int          `json:"offset,omitempty"`
	UnionByName   *bool        `json:"union_by_name,omitempty"` // nil: auto-detect whether staged files have differing schemas
}

// QueryResult is the structured JSON payload returned to the panel API and Web Explorer.
type QueryResult struct {
	Dataset        string           `json:"dataset"`
	Mode           string           `json:"mode"`
	From           time.Time        `json:"from"`
	To             time.Time        `json:"to"`
	BucketSeconds  int64            `json:"bucket_seconds,omitempty"`
	GroupBy        string           `json:"group_by,omitempty"`
	Partitions     int              `json:"partitions_scanned"`
	BytesScanned   int64            `json:"bytes_scanned"`
	RowsScanned    int64            `json:"rows_scanned"`
	ExecutionMS    int64            `json:"execution_ms"`
	Rows           []map[string]any `json:"rows"`
	Truncated      bool             `json:"truncated,omitempty"`
}

type normalizedQuery struct {
	Dataset       string
	Mode          string
	From          time.Time
	To            time.Time
	FromDay       string
	ToDay         string
	ServiceID     string
	EnvironmentID string
	ProjectID     string
	GroupBy       string
	BucketSec     int64
	Filters       QueryFilters
	Limit         int
	Offset        int
	UnionByName   *bool
}

var allowedGroupBy = map[string]map[string]string{
	core.ColdDatasetEdgeEvents: {
		"service_id":    "service_id",
		"host":          "host",
		"route_key":     "route_key",
		"path":          "path",
		"status":        "CAST(status AS VARCHAR)",
		"method":        "method",
		"traffic_class": "traffic_class",
		"referrer_host": "referrer_host",
		"node_id":       "node_id",
	},
	core.ColdDatasetWAFEvents: {
		"service_id": "service_id",
		"project_id": "project_id",
		"host":       "host",
		"method":     "method",
		"action":     "action",
	},
	core.ColdDatasetOTelTraces: {
		"service_id":     "service_id",
		"environment_id": "environment_id",
		"http_method":    "http_method",
		"http_route":     "http_route",
		"http_status":    "CAST(http_status AS VARCHAR)",
		"status":         "status",
		"root_span_name": "root_span_name",
		"error_type":     "error_type",
	},
}

func normalizeQueryRequest(req QueryRequest, now time.Time) (normalizedQuery, error) {
	now = now.UTC()
	var n normalizedQuery
	n.Dataset = strings.TrimSpace(req.Dataset)
	switch n.Dataset {
	case core.ColdDatasetEdgeEvents, core.ColdDatasetWAFEvents, core.ColdDatasetOTelTraces:
	default:
		return n, fmt.Errorf("unsupported dataset %q: %w", req.Dataset, core.ErrInvalid)
	}

	n.Mode = strings.ToLower(strings.TrimSpace(req.Mode))
	if n.Mode == "" {
		n.Mode = ModeSummary
	}
	switch n.Mode {
	case ModeSummary, ModeTimeseries, ModeBreakdown, ModeRows:
	default:
		return n, fmt.Errorf("unsupported query mode %q: %w", req.Mode, core.ErrInvalid)
	}

	var err error
	if strings.TrimSpace(req.To) == "" {
		n.To = now
	} else {
		n.To, err = parseQueryTime(req.To, true)
		if err != nil {
			return n, fmt.Errorf("invalid to timestamp: %w", err)
		}
	}
	if strings.TrimSpace(req.From) == "" {
		n.From = n.To.Add(-7 * 24 * time.Hour)
	} else {
		n.From, err = parseQueryTime(req.From, false)
		if err != nil {
			return n, fmt.Errorf("invalid from timestamp: %w", err)
		}
	}
	if n.From.After(n.To) {
		return n, fmt.Errorf("from must be before or equal to to: %w", core.ErrInvalid)
	}
	maxSpan := time.Duration(core.TelemetryMaxRetentionDays) * 24 * time.Hour
	if n.To.Sub(n.From) > maxSpan+24*time.Hour {
		return n, fmt.Errorf("query window cannot exceed %d days: %w", core.TelemetryMaxRetentionDays, core.ErrInvalid)
	}
	n.FromDay = n.From.UTC().Format("2006-01-02")
	n.ToDay = n.To.UTC().Format("2006-01-02")

	n.ServiceID = strings.TrimSpace(req.ServiceID)
	n.EnvironmentID = strings.TrimSpace(req.EnvironmentID)
	n.ProjectID = strings.TrimSpace(req.ProjectID)
	if err := validateFilterStr("service_id", n.ServiceID); err != nil {
		return n, err
	}
	if err := validateFilterStr("environment_id", n.EnvironmentID); err != nil {
		return n, err
	}
	if err := validateFilterStr("project_id", n.ProjectID); err != nil {
		return n, err
	}

	n.Filters = QueryFilters{
		Host:          strings.TrimSpace(req.Filters.Host),
		Method:        strings.ToUpper(strings.TrimSpace(req.Filters.Method)),
		PathPrefix:    strings.TrimSpace(req.Filters.PathPrefix),
		RouteKey:      strings.TrimSpace(req.Filters.RouteKey),
		TrafficClass:  strings.ToLower(strings.TrimSpace(req.Filters.TrafficClass)),
		Action:        strings.ToLower(strings.TrimSpace(req.Filters.Action)),
		StatusClass:   strings.ToLower(strings.TrimSpace(req.Filters.StatusClass)),
		StatusCode:    req.Filters.StatusCode,
		MinDurationMS: req.Filters.MinDurationMS,
		RequestID:     strings.TrimSpace(req.Filters.RequestID),
		TraceID:       strings.ToLower(strings.TrimSpace(req.Filters.TraceID)),
		OnlyErrors:    req.Filters.OnlyErrors,
	}
	for name, val := range map[string]string{
		"host":          n.Filters.Host,
		"method":        n.Filters.Method,
		"path_prefix":   n.Filters.PathPrefix,
		"route_key":     n.Filters.RouteKey,
		"traffic_class": n.Filters.TrafficClass,
		"action":        n.Filters.Action,
		"request_id":    n.Filters.RequestID,
		"trace_id":      n.Filters.TraceID,
	} {
		if err := validateFilterStr(name, val); err != nil {
			return n, err
		}
	}
	if n.Filters.StatusClass != "" {
		switch n.Filters.StatusClass {
		case "2xx", "3xx", "4xx", "5xx":
		default:
			return n, fmt.Errorf("status_class must be 2xx, 3xx, 4xx, or 5xx: %w", core.ErrInvalid)
		}
	}
	if n.Filters.StatusCode != 0 && (n.Filters.StatusCode < 100 || n.Filters.StatusCode > 599) {
		return n, fmt.Errorf("status_code must be between 100 and 599: %w", core.ErrInvalid)
	}
	if n.Filters.MinDurationMS < 0 {
		return n, fmt.Errorf("min_duration_ms cannot be negative: %w", core.ErrInvalid)
	}

	if n.Mode == ModeBreakdown {
		gb := strings.ToLower(strings.TrimSpace(req.GroupBy))
		if gb == "" {
			switch n.Dataset {
			case core.ColdDatasetEdgeEvents:
				gb = "route_key"
			case core.ColdDatasetWAFEvents:
				gb = "action"
			case core.ColdDatasetOTelTraces:
				gb = "http_route"
			}
		}
		if _, ok := allowedGroupBy[n.Dataset][gb]; !ok {
			return n, fmt.Errorf("unsupported group_by %q for dataset %s: %w", gb, n.Dataset, core.ErrInvalid)
		}
		n.GroupBy = gb
	}

	if n.Mode == ModeTimeseries {
		b := strings.ToLower(strings.TrimSpace(req.Bucket))
		switch b {
		case "", "auto":
			span := n.To.Sub(n.From)
			switch {
			case span <= 6*time.Hour:
				n.BucketSec = 60
			case span <= 48*time.Hour:
				n.BucketSec = 300
			case span <= 45*24*time.Hour:
				n.BucketSec = 3600
			default:
				n.BucketSec = 86400
			}
		case "1m":
			n.BucketSec = 60
		case "5m":
			n.BucketSec = 300
		case "1h":
			n.BucketSec = 3600
		case "1d":
			n.BucketSec = 86400
		default:
			return n, fmt.Errorf("bucket must be auto, 1m, 5m, 1h, or 1d: %w", core.ErrInvalid)
		}
	}

	n.Limit = req.Limit
	if n.Mode == ModeTimeseries {
		if n.Limit == 0 {
			n.Limit = defaultTimeseriesLimit
		}
		if n.Limit < 1 || n.Limit > maxTimeseriesLimit {
			return n, fmt.Errorf("limit must be between 1 and %d: %w", maxTimeseriesLimit, core.ErrInvalid)
		}
	} else {
		if n.Limit == 0 {
			n.Limit = defaultQueryLimit
		}
		if n.Limit < 1 || n.Limit > maxQueryLimit {
			return n, fmt.Errorf("limit must be between 1 and %d: %w", maxQueryLimit, core.ErrInvalid)
		}
	}
	n.Offset = req.Offset
	if n.Offset < 0 || n.Offset > maxQueryOffset {
		return n, fmt.Errorf("offset must be between 0 and %d: %w", maxQueryOffset, core.ErrInvalid)
	}
	n.UnionByName = req.UnionByName
	return n, nil
}

func parseQueryTime(raw string, endOfDay bool) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if len(s) == len("2006-01-02") {
		d, err := time.Parse("2006-01-02", s)
		if err == nil {
			d = d.UTC()
			if endOfDay {
				return d.Add(24*time.Hour - time.Nanosecond), nil
			}
			return d, nil
		}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return time.Time{}, fmt.Errorf("must be RFC3339 or YYYY-MM-DD: %w", core.ErrInvalid)
		}
	}
	return t.UTC(), nil
}

func validateFilterStr(name, val string) error {
	if len(val) > maxFilterLen {
		return fmt.Errorf("%s exceeds %d characters: %w", name, maxFilterLen, core.ErrInvalid)
	}
	if strings.IndexByte(val, 0) >= 0 {
		return fmt.Errorf("%s contains invalid NUL byte: %w", name, core.ErrInvalid)
	}
	return nil
}

// sqlLiteral encodes a validated Go string as a safe SQL string literal.
func sqlLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// sqlLikePrefix encodes a validated prefix for a SQL LIKE ... ESCAPE '\' predicate.
func sqlLikePrefix(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return sqlLiteral(r.Replace(s) + "%")
}

// buildHardenedSQL compiles a strictly typed normalizedQuery into a sandboxed DuckDB script.
// Every table scan enforces org_id = <orgID> as defense-in-depth alongside per-org file staging.
func buildHardenedSQL(orgID string, files []string, q normalizedQuery, cfg core.TelemetryDuckDBConfig, allowedDir, spillDir string) (string, error) {
	if len(files) == 0 {
		return "", fmt.Errorf("no files to query: %w", core.ErrInvalid)
	}
	if strings.IndexByte(orgID, 0) >= 0 || strings.IndexByte(allowedDir, 0) >= 0 || strings.IndexByte(spillDir, 0) >= 0 {
		return "", fmt.Errorf("invalid NUL byte in query path or org_id: %w", core.ErrInvalid)
	}
	for _, f := range files {
		if strings.IndexByte(f, 0) >= 0 {
			return "", fmt.Errorf("invalid NUL byte in parquet path: %w", core.ErrInvalid)
		}
	}

	memMB := cfg.MemoryLimitMB
	if memMB < core.DuckDBMinMemoryMB || memMB > core.DuckDBMaxMemoryMB {
		memMB = core.DuckDBDefaultMemoryMB
	}
	threads := cfg.Threads
	if threads < core.DuckDBMinThreads || threads > core.DuckDBMaxThreads {
		threads = core.DuckDBDefaultThreads
	}

	unionByName := needsUnionByName(files, q.UnionByName)
	var source string
	if len(files) > maxExplicitParquetArgs {
		// Use a single glob inside the private per-query allowedDir so thousands of staged
		// micro-parts never blow past Linux MAX_ARG_STRLEN (128 KiB) on execve.
		globPath := strings.TrimRight(allowedDir, "/") + "/p-*.parquet"
		if unionByName {
			source = fmt.Sprintf("read_parquet(%s, union_by_name=true)", sqlLiteral(globPath))
		} else {
			source = fmt.Sprintf("read_parquet(%s)", sqlLiteral(globPath))
		}
	} else {
		fileList := make([]string, len(files))
		for i, f := range files {
			fileList[i] = sqlLiteral(f)
		}
		if unionByName {
			source = fmt.Sprintf("read_parquet([%s], union_by_name=true)", strings.Join(fileList, ", "))
		} else {
			source = fmt.Sprintf("read_parquet([%s])", strings.Join(fileList, ", "))
		}
	}

	whereClause := buildWhereClause(orgID, q)
	var selectSQL string
	switch q.Dataset {
	case core.ColdDatasetEdgeEvents:
		selectSQL = buildEdgeSelectSQL(source, whereClause, q)
	case core.ColdDatasetWAFEvents:
		selectSQL = buildWAFSelectSQL(source, whereClause, q)
	case core.ColdDatasetOTelTraces:
		selectSQL = buildOTelSelectSQL(source, whereClause, q)
	default:
		return "", fmt.Errorf("unsupported dataset %q: %w", q.Dataset, core.ErrInvalid)
	}

	// Hardening preamble:
	// allowed_directories and temp_directory MUST be set before enable_external_access=false
	// and lock_configuration=true so read_parquet can read ONLY the staged per-org files
	// and spill temporary buffers only inside spillDir.
	var sb strings.Builder
	sb.WriteString("SET allowed_directories = [")
	sb.WriteString(sqlLiteral(allowedDir))
	sb.WriteString(", ")
	sb.WriteString(sqlLiteral(spillDir))
	sb.WriteString("];\n")
	sb.WriteString("SET temp_directory = ")
	sb.WriteString(sqlLiteral(spillDir))
	sb.WriteString(";\n")
	sb.WriteString("SET autoinstall_known_extensions = false;\n")
	sb.WriteString("SET autoload_known_extensions = false;\n")
	sb.WriteString("SET enable_external_access = false;\n")
	fmt.Fprintf(&sb, "SET memory_limit = '%dMB';\n", memMB)
	fmt.Fprintf(&sb, "SET threads = %d;\n", threads)
	sb.WriteString("SET lock_configuration = true;\n")
	sb.WriteString(selectSQL)
	sb.WriteString(";\n")
	return sb.String(), nil
}

const maxSchemaProbeFiles = 64

// needsUnionByName avoids DuckDB's costly union_by_name=true schema-merge planning when
// querying a single file or multiple files whose Parquet footers share an identical schema.
func needsUnionByName(files []string, override *bool) bool {
	if override != nil {
		return *override
	}
	if len(files) <= 1 {
		return false
	}
	// Reading every footer here only pays off for a few files; past that DuckDB merges them.
	if len(files) > maxSchemaProbeFiles {
		return true
	}
	var baseline string
	for _, path := range files {
		sig, ok := parquetSchemaSignature(path)
		if !ok {
			// Fall back safely when a file cannot be inspected (e.g. non-existent test paths).
			return true
		}
		if baseline == "" {
			baseline = sig
		} else if sig != baseline {
			return true
		}
	}
	return false
}

func parquetSchemaSignature(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() < 12 {
		return "", false
	}
	pf, err := parquet.OpenFile(f, fi.Size())
	if err != nil {
		return "", false
	}
	return pf.Schema().String(), true
}

func buildWhereClause(orgID string, q normalizedQuery) string {
	tsCol := "at_ns"
	if q.Dataset == core.ColdDatasetOTelTraces {
		tsCol = "started_at_ns"
	}
	conds := []string{
		"org_id = " + sqlLiteral(orgID),
		fmt.Sprintf("%s >= %d", tsCol, q.From.UnixNano()),
		fmt.Sprintf("%s <= %d", tsCol, q.To.UnixNano()),
	}
	if q.ServiceID != "" {
		conds = append(conds, "service_id = "+sqlLiteral(q.ServiceID))
	}
	if q.EnvironmentID != "" {
		conds = append(conds, "environment_id = "+sqlLiteral(q.EnvironmentID))
	}
	if q.ProjectID != "" && q.Dataset == core.ColdDatasetWAFEvents {
		conds = append(conds, "project_id = "+sqlLiteral(q.ProjectID))
	}

	f := q.Filters
	switch q.Dataset {
	case core.ColdDatasetEdgeEvents:
		if f.Host != "" {
			conds = append(conds, "host = "+sqlLiteral(f.Host))
		}
		if f.Method != "" {
			conds = append(conds, "method = "+sqlLiteral(f.Method))
		}
		if f.PathPrefix != "" {
			conds = append(conds, `path LIKE `+sqlLikePrefix(f.PathPrefix)+` ESCAPE '\'`)
		}
		if f.RouteKey != "" {
			conds = append(conds, "route_key = "+sqlLiteral(f.RouteKey))
		}
		if f.TrafficClass != "" {
			conds = append(conds, "traffic_class = "+sqlLiteral(f.TrafficClass))
		}
		if f.StatusCode != 0 {
			conds = append(conds, fmt.Sprintf("status = %d", f.StatusCode))
		}
		if f.StatusClass != "" {
			conds = append(conds, statusClassPredicate("status", f.StatusClass))
		}
		if f.MinDurationMS > 0 {
			conds = append(conds, fmt.Sprintf("duration_us >= %d", f.MinDurationMS*1000))
		}
		if f.RequestID != "" {
			conds = append(conds, "request_id = "+sqlLiteral(f.RequestID))
		}
		if f.OnlyErrors {
			conds = append(conds, "status >= 500")
		}

	case core.ColdDatasetWAFEvents:
		if f.Host != "" {
			conds = append(conds, "host = "+sqlLiteral(f.Host))
		}
		if f.Method != "" {
			conds = append(conds, "method = "+sqlLiteral(f.Method))
		}
		if f.Action != "" {
			conds = append(conds, "action = "+sqlLiteral(f.Action))
		}
		if f.RequestID != "" {
			conds = append(conds, "request_id = "+sqlLiteral(f.RequestID))
		}
		if f.OnlyErrors {
			conds = append(conds, "action = 'block'")
		}

	case core.ColdDatasetOTelTraces:
		if f.Method != "" {
			conds = append(conds, "http_method = "+sqlLiteral(f.Method))
		}
		if f.RouteKey != "" {
			conds = append(conds, "http_route = "+sqlLiteral(f.RouteKey))
		}
		if f.PathPrefix != "" {
			conds = append(conds, `http_route LIKE `+sqlLikePrefix(f.PathPrefix)+` ESCAPE '\'`)
		}
		if f.StatusCode != 0 {
			conds = append(conds, fmt.Sprintf("http_status = %d", f.StatusCode))
		}
		if f.StatusClass != "" {
			conds = append(conds, statusClassPredicate("http_status", f.StatusClass))
		}
		if f.MinDurationMS > 0 {
			conds = append(conds, fmt.Sprintf("duration_us >= %d", f.MinDurationMS*1000))
		}
		if f.RequestID != "" {
			conds = append(conds, "request_id = "+sqlLiteral(f.RequestID))
		}
		if f.TraceID != "" {
			conds = append(conds, "lower(trace_id) = "+sqlLiteral(f.TraceID))
		}
		if f.OnlyErrors {
			conds = append(conds, "status = 'error'")
		}
	}
	return strings.Join(conds, " AND ")
}

func statusClassPredicate(col, class string) string {
	switch class {
	case "2xx":
		return col + " >= 200 AND " + col + " < 300"
	case "3xx":
		return col + " >= 300 AND " + col + " < 400"
	case "4xx":
		return col + " >= 400 AND " + col + " < 500"
	case "5xx":
		return col + " >= 500 AND " + col + " < 600"
	default:
		return "1 = 1"
	}
}

func buildEdgeSelectSQL(source, where string, q normalizedQuery) string {
	switch q.Mode {
	case ModeSummary:
		return fmt.Sprintf(`SELECT
  CAST(COUNT(*) AS BIGINT) AS total_requests,
  CAST(COUNT(DISTINCT CASE WHEN visitor_hash <> '' THEN visitor_hash END) AS BIGINT) AS unique_visitors,
  CAST(COALESCE(SUM(bytes), 0) AS BIGINT) AS total_bytes,
  CAST(COUNT(*) FILTER (WHERE status >= 200 AND status < 300) AS BIGINT) AS status_2xx,
  CAST(COUNT(*) FILTER (WHERE status >= 300 AND status < 400) AS BIGINT) AS status_3xx,
  CAST(COUNT(*) FILTER (WHERE status >= 400 AND status < 500) AS BIGINT) AS status_4xx,
  CAST(COUNT(*) FILTER (WHERE status >= 500) AS BIGINT) AS status_5xx,
  ROUND(COALESCE(AVG(duration_us) / 1000.0, 0), 2) AS avg_duration_ms,
  ROUND(COALESCE(QUANTILE_CONT(duration_us, 0.50) / 1000.0, 0), 2) AS p50_duration_ms,
  ROUND(COALESCE(QUANTILE_CONT(duration_us, 0.95) / 1000.0, 0), 2) AS p95_duration_ms,
  ROUND(COALESCE(QUANTILE_CONT(duration_us, 0.99) / 1000.0, 0), 2) AS p99_duration_ms
FROM %s
WHERE %s`, source, where)

	case ModeTimeseries:
		bucketNS := q.BucketSec * int64(time.Second)
		return fmt.Sprintf(`SELECT
  CAST(at_ns - (at_ns %% %d) AS BIGINT) AS bucket_ns,
  CAST(COUNT(*) AS BIGINT) AS requests,
  CAST(COUNT(DISTINCT CASE WHEN visitor_hash <> '' THEN visitor_hash END) AS BIGINT) AS unique_visitors,
  CAST(COALESCE(SUM(bytes), 0) AS BIGINT) AS bytes,
  CAST(COUNT(*) FILTER (WHERE status >= 500) AS BIGINT) AS errors,
  ROUND(COALESCE(QUANTILE_CONT(duration_us, 0.95) / 1000.0, 0), 2) AS p95_duration_ms
FROM %s
WHERE %s
GROUP BY 1
ORDER BY 1 ASC
LIMIT %d OFFSET %d`, bucketNS, source, where, q.Limit, q.Offset)

	case ModeBreakdown:
		expr := allowedGroupBy[core.ColdDatasetEdgeEvents][q.GroupBy]
		return fmt.Sprintf(`SELECT
  COALESCE(%s, '') AS group_key,
  CAST(COUNT(*) AS BIGINT) AS requests,
  CAST(COUNT(DISTINCT CASE WHEN visitor_hash <> '' THEN visitor_hash END) AS BIGINT) AS unique_visitors,
  CAST(COALESCE(SUM(bytes), 0) AS BIGINT) AS bytes,
  CAST(COUNT(*) FILTER (WHERE status >= 500) AS BIGINT) AS errors,
  ROUND(COALESCE(QUANTILE_CONT(duration_us, 0.95) / 1000.0, 0), 2) AS p95_duration_ms
FROM %s
WHERE %s
GROUP BY 1
ORDER BY requests DESC, group_key ASC
LIMIT %d OFFSET %d`, expr, source, where, q.Limit, q.Offset)

	default: // ModeRows
		return fmt.Sprintf(`SELECT
  at_ns, service_id, environment_id, node_id, request_id, host, method, path, route_key,
  status, bytes, duration_us, traffic_class, referrer_host
FROM %s
WHERE %s
ORDER BY at_ns DESC
LIMIT %d OFFSET %d`, source, where, q.Limit, q.Offset)
	}
}

func buildWAFSelectSQL(source, where string, q normalizedQuery) string {
	switch q.Mode {
	case ModeSummary:
		return fmt.Sprintf(`SELECT
  CAST(COUNT(*) AS BIGINT) AS total_events,
  CAST(COALESCE(SUM(count), 0) AS BIGINT) AS total_hits,
  CAST(COUNT(*) FILTER (WHERE action = 'block') AS BIGINT) AS blocked_events,
  CAST(COUNT(*) FILTER (WHERE action <> 'block') AS BIGINT) AS observed_events,
  CAST(COUNT(DISTINCT host) AS BIGINT) AS unique_hosts
FROM %s
WHERE %s`, source, where)

	case ModeTimeseries:
		bucketNS := q.BucketSec * int64(time.Second)
		return fmt.Sprintf(`SELECT
  CAST(at_ns - (at_ns %% %d) AS BIGINT) AS bucket_ns,
  CAST(COUNT(*) AS BIGINT) AS events,
  CAST(COALESCE(SUM(count), 0) AS BIGINT) AS hits,
  CAST(COUNT(*) FILTER (WHERE action = 'block') AS BIGINT) AS blocked
FROM %s
WHERE %s
GROUP BY 1
ORDER BY 1 ASC
LIMIT %d OFFSET %d`, bucketNS, source, where, q.Limit, q.Offset)

	case ModeBreakdown:
		expr := allowedGroupBy[core.ColdDatasetWAFEvents][q.GroupBy]
		return fmt.Sprintf(`SELECT
  COALESCE(%s, '') AS group_key,
  CAST(COUNT(*) AS BIGINT) AS events,
  CAST(COALESCE(SUM(count), 0) AS BIGINT) AS hits,
  CAST(COUNT(*) FILTER (WHERE action = 'block') AS BIGINT) AS blocked
FROM %s
WHERE %s
GROUP BY 1
ORDER BY hits DESC, group_key ASC
LIMIT %d OFFSET %d`, expr, source, where, q.Limit, q.Offset)

	default: // ModeRows
		return fmt.Sprintf(`SELECT
  at_ns, project_id, service_id, environment_id, event_id, request_id, host, method, action, count
FROM %s
WHERE %s
ORDER BY at_ns DESC
LIMIT %d OFFSET %d`, source, where, q.Limit, q.Offset)
	}
}

func buildOTelSelectSQL(source, where string, q normalizedQuery) string {
	switch q.Mode {
	case ModeSummary:
		return fmt.Sprintf(`SELECT
  CAST(COUNT(*) AS BIGINT) AS total_traces,
  CAST(COUNT(*) FILTER (WHERE status = 'error') AS BIGINT) AS error_traces,
  CAST(COALESCE(SUM(span_count), 0) AS BIGINT) AS total_spans,
  ROUND(COALESCE(AVG(duration_us) / 1000.0, 0), 2) AS avg_duration_ms,
  ROUND(COALESCE(QUANTILE_CONT(duration_us, 0.50) / 1000.0, 0), 2) AS p50_duration_ms,
  ROUND(COALESCE(QUANTILE_CONT(duration_us, 0.95) / 1000.0, 0), 2) AS p95_duration_ms,
  ROUND(COALESCE(QUANTILE_CONT(duration_us, 0.99) / 1000.0, 0), 2) AS p99_duration_ms
FROM %s
WHERE %s`, source, where)

	case ModeTimeseries:
		bucketNS := q.BucketSec * int64(time.Second)
		return fmt.Sprintf(`SELECT
  CAST(started_at_ns - (started_at_ns %% %d) AS BIGINT) AS bucket_ns,
  CAST(COUNT(*) AS BIGINT) AS traces,
  CAST(COUNT(*) FILTER (WHERE status = 'error') AS BIGINT) AS errors,
  ROUND(COALESCE(QUANTILE_CONT(duration_us, 0.95) / 1000.0, 0), 2) AS p95_duration_ms
FROM %s
WHERE %s
GROUP BY 1
ORDER BY 1 ASC
LIMIT %d OFFSET %d`, bucketNS, source, where, q.Limit, q.Offset)

	case ModeBreakdown:
		expr := allowedGroupBy[core.ColdDatasetOTelTraces][q.GroupBy]
		return fmt.Sprintf(`SELECT
  COALESCE(%s, '') AS group_key,
  CAST(COUNT(*) AS BIGINT) AS traces,
  CAST(COUNT(*) FILTER (WHERE status = 'error') AS BIGINT) AS errors,
  ROUND(COALESCE(QUANTILE_CONT(duration_us, 0.95) / 1000.0, 0), 2) AS p95_duration_ms
FROM %s
WHERE %s
GROUP BY 1
ORDER BY traces DESC, group_key ASC
LIMIT %d OFFSET %d`, expr, source, where, q.Limit, q.Offset)

	default: // ModeRows
		return fmt.Sprintf(`SELECT
  started_at_ns, trace_id, request_id, service_id, service_name, environment_id,
  root_span_name, http_method, http_route, http_status, status, duration_us,
  span_count, error_span_count, error_type
FROM %s
WHERE %s
ORDER BY started_at_ns DESC
LIMIT %d OFFSET %d`, source, where, q.Limit, q.Offset)
	}
}
