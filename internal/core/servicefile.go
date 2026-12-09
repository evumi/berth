package core

import (
	"fmt"
	"path"
	"strings"
	"time"
	"unicode"
)

// Limits of a service's config files (ARCHITECTURE "Service config files").
const (
	MaxServiceFiles     = 16
	MaxServiceFileBytes = 64 << 10
	MaxServiceFilesSize = 256 << 10
	// DefaultServiceFileMode is the mode of a file that names none.
	DefaultServiceFileMode = 0o444
)

// ServiceFile is a file the panel writes into a service's container before it starts. Like a
// Variable it belongs to one (environment, service), is encrypted at rest and leaves the server
// only as metadata (never the content or a content digest): the content travels to the agent
// over the mTLS stream.
type ServiceFile struct {
	ID            string `json:"id"`
	OrgID         string `json:"org_id"`
	ProjectID     string `json:"project_id"`
	EnvironmentID string `json:"environment_id"`
	ServiceID     string `json:"service_id"`
	// Path is a clean absolute path inside the container.
	Path string `json:"path"`
	Mode int    `json:"mode"`
	UID  int    `json:"uid"`
	GID  int    `json:"gid"`
	// Size describes the plaintext. There is deliberately no content hash: a hash of a small file
	// is an offline guess oracle for whoever can read the metadata.
	Size       int       `json:"size"`
	Ciphertext []byte    `json:"-"`
	Nonce      []byte    `json:"-"`
	UpdatedBy  string    `json:"updated_by,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// ValidServiceFilePath checks a config file's target. Unlike a volume mount, a file under /etc
// or /usr is fine: it is written into the container's own filesystem and nothing is mounted.
func ValidServiceFilePath(p string) error {
	bad := len(p) > 512 || !strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "/" ||
		strings.ContainsFunc(p, func(r rune) bool { return unicode.IsControl(r) })
	if !bad {
		for _, f := range []string{"/proc", "/sys", "/dev"} {
			if p == f || strings.HasPrefix(p, f+"/") {
				bad = true
				break
			}
		}
	}
	if bad {
		return fmt.Errorf("file path must be a clean absolute path to a file, not under /proc, /sys or /dev")
	}
	return nil
}

// ValidateServiceFile checks one file's path, mode, owner and size.
func ValidateServiceFile(p string, mode, uid, gid, size int) error {
	if err := ValidServiceFilePath(p); err != nil {
		return err
	}
	switch {
	case mode < 0 || mode > 0o777:
		return fmt.Errorf("file mode must be between 0 and 0777")
	case uid < 0 || gid < 0 || uid > 1<<31-1 || gid > 1<<31-1:
		return fmt.Errorf("file uid and gid must not be negative")
	case size < 0 || size > MaxServiceFileBytes:
		return fmt.Errorf("a file is limited to %d KiB", MaxServiceFileBytes>>10)
	}
	return nil
}

// PathsOverlap reports whether clean absolute paths a and b are equal or one is an ancestor
// directory of the other.
func PathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// CheckServiceFileVolumes rejects a config file path that overlaps any volume mount path in
// either direction (a file under a volume is hidden by it; a file above a volume prevents the
// mount directory from existing).
func CheckServiceFileVolumes(filePath string, vols []Volume) error {
	for _, v := range vols {
		if v.MountPath == "" {
			continue
		}
		if PathsOverlap(filePath, v.MountPath) {
			return fmt.Errorf("path %s overlaps the volume mounted at %s", filePath, v.MountPath)
		}
	}
	return nil
}

// ValidateServiceFileSet checks the paths of one service's files together: unique, no file
// inside another file's path, and the count and total size limits.
func ValidateServiceFileSet(files []ServiceFile) error {
	if len(files) > MaxServiceFiles {
		return fmt.Errorf("at most %d config files per service", MaxServiceFiles)
	}
	total := 0
	seen := map[string]bool{}
	for _, f := range files {
		if seen[f.Path] {
			return fmt.Errorf("duplicate file path %s", f.Path)
		}
		seen[f.Path] = true
		total += f.Size
	}
	for _, f := range files {
		for p := path.Dir(f.Path); p != "/" && p != "."; p = path.Dir(p) {
			if seen[p] {
				return fmt.Errorf("%s is a file, so %s cannot be inside it", p, f.Path)
			}
		}
	}
	if total > MaxServiceFilesSize {
		return fmt.Errorf("config files are limited to %d KiB in total", MaxServiceFilesSize>>10)
	}
	return nil
}

// ServiceFileContent is a stored file with its decrypted content, for the agent command.
type ServiceFileContent struct {
	File    ServiceFile
	Content []byte
}
