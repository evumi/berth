package dbimport

import (
	"fmt"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/evumi/berth/internal/panel/ids"
)

// Staging limits. The staging directory shares the panel's disk with its database, so one
// tenant must not be able to fill it: a per-org quota, a panel-wide cap and a free-space floor
// are checked when an import is created (with its declared or announced size) and while bytes
// are written.
const (
	DefaultOrgMaxBytes   = 100 << 30
	DefaultTotalMaxBytes = 200 << 30
	DefaultMinFreeBytes  = 10 << 30
)

// spaceCheckEvery is how often a download re-checks the limits (a variable for tests).
var spaceCheckEvery int64 = 64 << 20

// Error codes of the staging limits.
const (
	CodeOrgQuota     = "import_quota_exceeded"
	CodeStagingFull  = "import_staging_full"
	CodeDiskSpace    = "insufficient_storage"
	errDiskSpaceText = "the panel's disk does not have room for this dump"
)

func diskFree(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// stageUse is the staging space in use: written bytes, or the claimed size when larger
// (an upload's declared size, a download's announced length). outstanding is what the claims
// will still write.
type stageUse struct{ org, total, outstanding int64 }

// usage walks the staging directory (one file per pending import). skip leaves one import out,
// so a claim can be re-checked against everyone else.
func (m *Manager) usage(orgID, skip string) stageUse {
	var u stageUse
	m.mu.Lock()
	claims := make(map[string]int64, len(m.claims))
	for k, v := range m.claims {
		claims[k] = v
	}
	m.mu.Unlock()
	orgs, err := readDir(m.cfg.Dir)
	if err != nil {
		return u
	}
	for _, o := range orgs {
		if !o.IsDir() || !safeSegment(o.Name()) {
			continue
		}
		files, err := readDir(filepath.Join(m.cfg.Dir, o.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			id, ok := strings.CutSuffix(f.Name(), ".dump")
			if !ok || !ids.Valid("imp", id) || id == skip {
				continue
			}
			var n int64
			if info, err := f.Info(); err == nil {
				n = info.Size()
			}
			if c := claims[id]; c > n {
				u.outstanding += c - n
				n = c
			}
			u.total += n
			if o.Name() == orgID {
				u.org += n
			}
		}
	}
	return u
}

// checkSpace refuses an import that would take the org or the panel over its limits. size is
// what the import will occupy, toWrite what is not on disk yet. The caller holds stageMu.
func (m *Manager) checkSpace(orgID, id string, size, toWrite int64) error {
	u := m.usage(orgID, id)
	switch {
	case u.org+size > m.cfg.OrgMaxBytes:
		return &InputError{Code: CodeOrgQuota, Msg: fmt.Sprintf(
			"the organization's pending imports would exceed its %s staging quota; start or discard them first", gib(m.cfg.OrgMaxBytes))}
	case u.total+size > m.cfg.TotalMaxBytes:
		return &InputError{Code: CodeStagingFull, Msg: "the panel's import staging area is full; try again later"}
	}
	return m.checkFree(u.outstanding + toWrite)
}

// checkFree refuses writing need more bytes when it would leave less than MinFreeBytes.
func (m *Manager) checkFree(need int64) error {
	free, err := m.cfg.FreeBytes(m.cfg.Dir)
	if err != nil {
		m.cfg.Log.Warn("measure free space for imports", "err", err)
		return nil
	}
	if free-need < m.cfg.MinFreeBytes {
		return &InputError{Code: CodeDiskSpace, Msg: errDiskSpaceText}
	}
	return nil
}

func (m *Manager) setClaim(id string, n int64) {
	m.mu.Lock()
	m.claims[id] = n
	m.mu.Unlock()
}

func gib(n int64) string {
	if n >= 1<<30 && n%(1<<30) == 0 {
		return fmt.Sprintf("%d GiB", n>>30)
	}
	if n < 1<<20 {
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d MiB", n>>20)
}
