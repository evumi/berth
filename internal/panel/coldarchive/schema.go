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
	// DatasetEdgeEvents archives 100% full-fidelity privacy-preserving Edge HTTP events.
	DatasetEdgeEvents = core.ColdDatasetEdgeEvents

	manifestVersion = 1
	maxRowsPerGroup = 4096
)

// ErrPartitionFilteredEmpty wraps core.ErrNotFound when a partition exists in the manifest but
// contains zero remaining rows after applying pending service/project purges.
var ErrPartitionFilteredEmpty = fmt.Errorf("cold archive partition has no remaining rows after pending purges: %w", core.ErrNotFound)

var (
	dayUTCRegex    = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	partNameRegex  = regexp.MustCompile(`^part-[0-9]{4,8}\.parquet(\.berth)?$`)
	sha256HexRegex = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// OTelTraceRow is the Parquet schema for archived OTel traces.
type OTelTraceRow = otelstore.ArchivedTraceRow

// EdgeEventRow is the Parquet schema for 100% full-fidelity Edge HTTP events.
type EdgeEventRow = core.EdgeTrafficEvent

// WAFEventRow is the Parquet schema for archived WAF inspection events.
type WAFEventRow struct {
	OrgID         string `parquet:"org_id" json:"-"`
	ProjectID     string `parquet:"project_id" json:"project_id"`
	ServiceID     string `parquet:"service_id" json:"service_id,omitempty"`
	EnvironmentID string `parquet:"environment_id" json:"environment_id,omitempty"`
	EventID       string `parquet:"event_id" json:"event_id"`
	AtNS          int64  `parquet:"at_ns" json:"at_ns"`
	RequestID     string `parquet:"request_id" json:"request_id,omitempty"`
	Host          string `parquet:"host" json:"host,omitempty"`
	Method        string `parquet:"method" json:"method,omitempty"`
	ClientIP      string `parquet:"client_ip" json:"client_ip,omitempty"`
	Action        string `parquet:"action" json:"action"`
	Count         int32  `parquet:"count" json:"count"`
	MatchesJSON   string `parquet:"matches_json" json:"matches_json,omitempty"`
}

// PendingPurge records a deleted service or project whose cold Parquet rows must be scrubbed
// from local and S3 partitions. Persisting it in manifest.json guarantees crash-safe retries
// if S3 is temporarily unreachable at deletion time.
type PendingPurge struct {
	ServiceID   string    `json:"service_id,omitempty"`
	ProjectID   string    `json:"project_id,omitempty"`
	RequestedAt time.Time `json:"requested_at"`
}

// PendingDelete records a superseded cold partition file/object from a Case B rewrite whose
// local or S3 deletion must complete before cleanup finishes, preventing orphaned files.
type PendingDelete struct {
	Dataset      string `json:"dataset"`
	DayUTC       string `json:"day_utc"`
	Part         string `json:"part"`
	LocalPresent bool   `json:"local_present,omitempty"`
	RemoteKey    string `json:"remote_key,omitempty"`
}

// OrgManifest is persisted atomically at <DataDir>/archive/orgs/<org-slug>/manifest.json
// and mirrored to S3/R2 when remote sync is enabled.
type OrgManifest struct {
	Version        int                         `json:"version"`
	OrgID          string                      `json:"org_id"`
	OrgSlug        string                      `json:"org_slug"`
	UpdatedAt      time.Time                   `json:"updated_at"`
	Watermarks     map[string]int64            `json:"watermarks"` // dataset -> next unarchived UTC day start (unix sec)
	Partitions     []core.ColdArchivePartition `json:"partitions"`
	PendingPurges         []PendingPurge              `json:"pending_purges,omitempty"`
	PendingDeletes        []PendingDelete             `json:"pending_deletes,omitempty"`
	RemoteManifestPending bool                        `json:"remote_manifest_pending,omitempty"`
}

// ValidateDataset verifies that dataset is one of the supported cold archive datasets.
func ValidateDataset(dataset string) error {
	switch dataset {
	case DatasetOTelTraces, DatasetWAFEvents, DatasetEdgeEvents:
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

// ValidateSHA256Hex verifies a 64-character lowercase hexadecimal SHA-256 digest.
func ValidateSHA256Hex(sum string) error {
	if !sha256HexRegex.MatchString(sum) {
		return fmt.Errorf("invalid archive sha256 digest: %w", core.ErrInvalid)
	}
	return nil
}

// validatePartitionMeta verifies partition metadata fields before trusting them for
// local filesystem paths, remote S3 keys, or checksum verification.
func validatePartitionMeta(p core.ColdArchivePartition, expectedOrgID, expectedOrgSlug string) error {
	if p.OrgID == "" {
		return fmt.Errorf("cold archive partition missing org_id: %w", core.ErrConflict)
	}
	if expectedOrgID != "" && p.OrgID != expectedOrgID {
		return fmt.Errorf("cold archive partition org_id mismatch: %w", core.ErrConflict)
	}
	if p.OrgSlug != "" && expectedOrgSlug != "" && p.OrgSlug != expectedOrgSlug {
		return fmt.Errorf("cold archive partition org_slug mismatch: %w", core.ErrConflict)
	}
	if err := ValidateDataset(p.Dataset); err != nil {
		return err
	}
	if _, err := ValidateDayUTC(p.DayUTC); err != nil {
		return err
	}
	if err := ValidatePartName(p.Part); err != nil {
		return err
	}
	if err := ValidateSHA256Hex(p.SHA256); err != nil {
		return err
	}
	if p.SizeBytes < 0 {
		return fmt.Errorf("cold archive partition invalid size_bytes: %w", core.ErrInvalid)
	}
	if p.Encrypted != strings.HasSuffix(p.Part, ".parquet.berth") {
		return fmt.Errorf("cold archive partition encryption/extension mismatch: %w", core.ErrConflict)
	}
	if p.RemoteKey != "" && expectedOrgSlug != "" {
		if err := validateRemoteKeyScope(p.RemoteKey, "", false, expectedOrgSlug, p.Dataset, p.DayUTC, p.Part); err != nil {
			return err
		}
	}
	return nil
}

func validatePendingDelete(pd PendingDelete, expectedOrgSlug string) error {
	if err := ValidateDataset(pd.Dataset); err != nil {
		return err
	}
	if _, err := ValidateDayUTC(pd.DayUTC); err != nil {
		return err
	}
	if err := ValidatePartName(pd.Part); err != nil {
		return err
	}
	if pd.RemoteKey != "" && expectedOrgSlug != "" {
		if err := validateRemoteKeyScope(pd.RemoteKey, "", false, expectedOrgSlug, pd.Dataset, pd.DayUTC, pd.Part); err != nil {
			return err
		}
	}
	return nil
}

// rejectSymlinkComponents ensures neither root nor any existing path component between
// root and target is a symbolic link, preventing symlink traversal out of <DataDir>/archive.
func rejectSymlinkComponents(root, target string) error {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("archive path escapes root: %w", core.ErrInvalid)
	}
	cur := cleanRoot
	if st, err := os.Lstat(cur); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("archive root is a symlink: %w", core.ErrInvalid)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if rel == "." {
		return nil
	}
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		st, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink not allowed in cold archive path: %w", core.ErrInvalid)
		}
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
	if err := rejectSymlinkComponents(filepath.Join(dataDir, "archive"), p); err != nil {
		return nil, err
	}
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
	if m.OrgID == "" {
		return nil, fmt.Errorf("cold archive manifest missing org_id for %s: %w", orgSlug, core.ErrConflict)
	}
	if orgID != "" && m.OrgID != orgID {
		return nil, fmt.Errorf("cold archive manifest org_id mismatch for %s: %w", orgSlug, core.ErrConflict)
	}
	if m.OrgSlug != "" && m.OrgSlug != orgSlug {
		return nil, fmt.Errorf("cold archive manifest org_slug mismatch for %s: %w", orgSlug, core.ErrConflict)
	}
	m.OrgSlug = orgSlug
	if m.Watermarks == nil {
		m.Watermarks = map[string]int64{}
	}
	if m.Partitions == nil {
		m.Partitions = []core.ColdArchivePartition{}
	}
	for _, p := range m.Partitions {
		if err := validatePartitionMeta(p, m.OrgID, orgSlug); err != nil {
			return nil, err
		}
	}
	for _, pd := range m.PendingDeletes {
		if err := validatePendingDelete(pd, orgSlug); err != nil {
			return nil, err
		}
	}
	return &m, nil
}

func saveManifest(dataDir string, m *OrgManifest) error {
	if err := telemetry.ValidateOrgSlug(m.OrgSlug); err != nil {
		return err
	}
	if m.OrgID == "" {
		return fmt.Errorf("cold archive manifest missing org_id for %s: %w", m.OrgSlug, core.ErrInvalid)
	}
	dst := manifestPath(dataDir, m.OrgSlug)
	if err := rejectSymlinkComponents(filepath.Join(dataDir, "archive"), dst); err != nil {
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
