// Package coldarchive implements optional Step 2 cold Parquet + Zstd raw detail archiving
// for OTel traces and WAF inspection events under <DataDir>/archive/orgs/<org-slug>/,
// with optional XChaCha20-Poly1305 encryption and incremental S3/R2 synchronization.
package coldarchive

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/otelstore"
	"github.com/evumi/berth/internal/panel/telemetry"
)

const (
	// DatasetOTelTraces archives full OTel trace summaries and child spans.
	DatasetOTelTraces = core.ColdDatasetOTelTraces
	// DatasetWAFEvents archives full WAF inspection events.
	DatasetWAFEvents = core.ColdDatasetWAFEvents

	manifestVersion = 1
	maxRowsPerGroup = 4096
)

var (
	dayUTCRegex   = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	partNameRegex = regexp.MustCompile(`^part-[0-9]{4,8}\.parquet(\.berth)?$`)
)

// OTelTraceRow is the Parquet schema for archived OTel traces.
type OTelTraceRow = otelstore.ArchivedTraceRow

// WAFEventRow is the Parquet schema for archived WAF inspection events.
type WAFEventRow struct {
	OrgID         string `parquet:"org_id"`
	ProjectID     string `parquet:"project_id"`
	ServiceID     string `parquet:"service_id"`
	EnvironmentID string `parquet:"environment_id"`
	EventID       string `parquet:"event_id"`
	AtNS          int64  `parquet:"at_ns"`
	RequestID     string `parquet:"request_id"`
	Host          string `parquet:"host"`
	Method        string `parquet:"method"`
	ClientIP      string `parquet:"client_ip"`
	Action        string `parquet:"action"`
	Count         int32  `parquet:"count"`
	MatchesJSON   string `parquet:"matches_json"`
}

// OrgManifest is persisted atomically at <DataDir>/archive/orgs/<org-slug>/manifest.json
// and mirrored to S3/R2 when remote sync is enabled.
type OrgManifest struct {
	Version    int                         `json:"version"`
	OrgID      string                      `json:"org_id"`
	OrgSlug    string                      `json:"org_slug"`
	UpdatedAt  time.Time                   `json:"updated_at"`
	Watermarks map[string]int64            `json:"watermarks"` // dataset -> next unarchived UTC day start (unix sec)
	Partitions []core.ColdArchivePartition `json:"partitions"`
}

// ValidateDataset verifies that dataset is one of the supported cold archive datasets.
func ValidateDataset(dataset string) error {
	switch dataset {
	case DatasetOTelTraces, DatasetWAFEvents:
		return nil
	default:
		return fmt.Errorf("unsupported cold archive dataset %q: %w", dataset, core.ErrInvalid)
	}
}

// ValidateDayUTC verifies YYYY-MM-DD syntax and calendar validity.
func ValidateDayUTC(day string) (time.Time, error) {
	if !dayUTCRegex.MatchString(day) {
		return time.Time{}, fmt.Errorf("day_utc must be YYYY-MM-DD: %w", core.ErrInvalid)
	}
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid day_utc %q: %w", day, core.ErrInvalid)
	}
	return t.UTC(), nil
}

// ValidatePartName ensures a partition filename cannot escape its partition directory.
func ValidatePartName(part string) error {
	if !partNameRegex.MatchString(part) || strings.ContainsAny(part, `/\`) || strings.Contains(part, "..") {
		return fmt.Errorf("invalid archive part name %q: %w", part, core.ErrInvalid)
	}
	return nil
}

func orgArchiveDir(dataDir, orgSlug string) string {
	return filepath.Join(dataDir, "archive", "orgs", orgSlug)
}

func manifestPath(dataDir, orgSlug string) string {
	return filepath.Join(orgArchiveDir(dataDir, orgSlug), "manifest.json")
}

func partitionLocalPath(dataDir, orgSlug, dataset, dayUTC, part string) string {
	return filepath.Join(orgArchiveDir(dataDir, orgSlug), dataset, "dt="+dayUTC, part)
}

func partitionRemoteKey(prefix, orgSlug, dataset, dayUTC, part string) string {
	p := strings.Trim(strings.TrimSpace(prefix), "/")
	rel := fmt.Sprintf("orgs/%s/%s/dt=%s/%s", orgSlug, dataset, dayUTC, part)
	if p == "" {
		return rel
	}
	return p + "/" + rel
}

func manifestRemoteKey(prefix, orgSlug string) string {
	p := strings.Trim(strings.TrimSpace(prefix), "/")
	rel := fmt.Sprintf("orgs/%s/manifest.json", orgSlug)
	if p == "" {
		return rel
	}
	return p + "/" + rel
}

func loadManifest(dataDir, orgID, orgSlug string) (*OrgManifest, error) {
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return nil, err
	}
	p := manifestPath(dataDir, orgSlug)
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return &OrgManifest{
			Version:    manifestVersion,
			OrgID:      orgID,
			OrgSlug:    orgSlug,
			Watermarks: map[string]int64{},
			Partitions: []core.ColdArchivePartition{},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	var m OrgManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse cold archive manifest for %s: %w", orgSlug, err)
	}
	if m.OrgID != "" && orgID != "" && m.OrgID != orgID {
		return nil, fmt.Errorf("cold archive manifest org_id mismatch for %s: %w", orgSlug, core.ErrConflict)
	}
	if m.OrgID == "" {
		m.OrgID = orgID
	}
	if m.OrgSlug == "" {
		m.OrgSlug = orgSlug
	}
	if m.Watermarks == nil {
		m.Watermarks = map[string]int64{}
	}
	if m.Partitions == nil {
		m.Partitions = []core.ColdArchivePartition{}
	}
	return &m, nil
}

func saveManifest(dataDir string, m *OrgManifest) error {
	if err := telemetry.ValidateOrgSlug(m.OrgSlug); err != nil {
		return err
	}
	dir := orgArchiveDir(dataDir, m.OrgSlug)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	sort.Slice(m.Partitions, func(i, j int) bool {
		if m.Partitions[i].Dataset != m.Partitions[j].Dataset {
			return m.Partitions[i].Dataset < m.Partitions[j].Dataset
		}
		if m.Partitions[i].DayUTC != m.Partitions[j].DayUTC {
			return m.Partitions[i].DayUTC < m.Partitions[j].DayUTC
		}
		return m.Partitions[i].Part < m.Partitions[j].Part
	})
	m.Version = manifestVersion
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".manifest-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, manifestPath(dataDir, m.OrgSlug)); err != nil {
		return err
	}
	ok = true
	return syncDir(dir)
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
