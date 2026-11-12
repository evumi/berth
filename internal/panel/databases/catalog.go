package databases

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Version is one selectable release line of a database kind (source.database_version). Every
// entry runs the kind's member script, proxy, probe and backup tools unchanged; the catalog
// docker test (catalog_docker_test.go) boots each image with them. A version is fixed for a
// database's life: Berth never upgrades a data directory to another major in place.
type Version struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Engine string `json:"engine"` // postgres | mysql | redis | valkey | mongodb | libsql
	Image  string `json:"image"`  // pinned tag; patch releases move with Berth upgrades
	// Mount is the data directory. PostgreSQL 18 images keep PGDATA in a versioned directory
	// under /var/lib/postgresql, so their volume is mounted one level higher.
	Mount string `json:"mount_path"`
	// PGDATA (PostgreSQL) is set on every member by the panel, inside Mount, so a custom image
	// built on another major cannot initialize into an anonymous volume.
	PGDATA  string `json:"pgdata,omitempty"`
	Default bool   `json:"default"`
	// MaxMembers is how many members (primary and replicas) the version runs. 1: no
	// replication or proxy.
	MaxMembers int `json:"max_members"`
	// EOL is the month upstream support ends or ended (YYYY-MM), "" when not announced.
	EOL string `json:"eol,omitempty"`
	// Deprecated versions remain selectable for compatibility but are not recommended.
	Deprecated bool   `json:"deprecated,omitempty"`
	License    string `json:"license"`
}

// catalog lists each kind's versions, newest first. The default entries carry exactly the
// version id and image the single-version catalog had, so existing databases are unchanged.
var catalog = map[string][]Version{
	"postgres": {
		{ID: "18", Label: "PostgreSQL 18", Engine: "postgres", Image: "postgres:18.6-alpine", Mount: "/var/lib/postgresql", PGDATA: "/var/lib/postgresql/18/docker", MaxMembers: MaxMembers, EOL: "2030-11", License: "PostgreSQL"},
		{ID: "17", Label: "PostgreSQL 17", Engine: "postgres", Image: "postgres:17.11-alpine", Mount: "/var/lib/postgresql/data", PGDATA: "/var/lib/postgresql/data", Default: true, MaxMembers: MaxMembers, EOL: "2029-11", License: "PostgreSQL"},
		{ID: "16", Label: "PostgreSQL 16", Engine: "postgres", Image: "postgres:16.15-alpine", Mount: "/var/lib/postgresql/data", PGDATA: "/var/lib/postgresql/data", MaxMembers: MaxMembers, EOL: "2028-11", License: "PostgreSQL"},
		{ID: "15", Label: "PostgreSQL 15", Engine: "postgres", Image: "postgres:15.19-alpine", Mount: "/var/lib/postgresql/data", PGDATA: "/var/lib/postgresql/data", MaxMembers: MaxMembers, EOL: "2027-11", License: "PostgreSQL"},
	},
	"mysql": {
		{ID: "8.4", Label: "MySQL 8.4 LTS", Engine: "mysql", Image: "mysql:8.4.13", Mount: "/var/lib/mysql", Default: true, MaxMembers: MaxMembers, EOL: "2032-04", License: "GPL-2.0"},
		{ID: "8.0", Label: "MySQL 8.0", Engine: "mysql", Image: "mysql:8.0.46", Mount: "/var/lib/mysql", MaxMembers: MaxMembers, EOL: "2026-04", Deprecated: true, License: "GPL-2.0"},
	},
	"redis": {
		{ID: "8", Label: "Redis 8.4", Engine: "redis", Image: "redis:8.4.8-alpine", Mount: "/data", MaxMembers: MaxMembers, License: "RSALv2/SSPLv1/AGPLv3"},
		{ID: "7", Label: "Redis 7.4", Engine: "redis", Image: "redis:7.4.11-alpine", Mount: "/data", Default: true, MaxMembers: MaxMembers, License: "RSALv2/SSPLv1"},
		{ID: "valkey-9", Label: "Valkey 9.0", Engine: "valkey", Image: "valkey/valkey:9.0.7-alpine", Mount: "/data", MaxMembers: MaxMembers, License: "BSD-3-Clause"},
		{ID: "valkey-8", Label: "Valkey 8.1", Engine: "valkey", Image: "valkey/valkey:8.1.11-alpine", Mount: "/data", MaxMembers: MaxMembers, License: "BSD-3-Clause"},
	},
	"mongodb": {
		{ID: "8", Label: "MongoDB 8.0", Engine: "mongodb", Image: "mongo:8.0.34", Mount: "/data/db", Default: true, MaxMembers: MaxMembers, EOL: "2029-10", License: "SSPLv1"},
		{ID: "7", Label: "MongoDB 7.0", Engine: "mongodb", Image: "mongo:7.0.48", Mount: "/data/db", MaxMembers: MaxMembers, EOL: "2027-08", License: "SSPLv1"},
	},
	"libsql": {
		{ID: "0.24", Label: "libSQL server 0.24", Engine: "libsql", Image: "ghcr.io/tursodatabase/libsql-server:v0.24.33", Mount: "/var/lib/sqld", Default: true, MaxMembers: MaxMembers, License: "MIT"},
	},
}

// Versions lists kind's versions, newest first (nil for an unknown kind).
func Versions(kind string) []Version { return slices.Clone(catalog[kind]) }

// DefaultVersion is kind's default version.
func DefaultVersion(kind string) (Version, bool) {
	for _, v := range catalog[kind] {
		if v.Default {
			return v, true
		}
	}
	return Version{}, false
}

// LookupVersion returns kind's version id; "" is the default.
func LookupVersion(kind, id string) (Version, bool) {
	if id == "" {
		return DefaultVersion(kind)
	}
	for _, v := range catalog[kind] {
		if v.ID == id {
			return v, true
		}
	}
	return Version{}, false
}

// VersionOf is the catalog version svc runs ("" version: the default).
func VersionOf(svc *core.Service) (Version, bool) {
	return LookupVersion(svc.Source.DatabaseKind, svc.Source.DatabaseVersion)
}

// MemberDataEnv is the panel-owned environment of a member of svc: PGDATA for PostgreSQL. user
// is the PGDATA the member's variables set ("" none). A database created with the catalog
// (Source.DatabaseDataDir) always gets its own directory. One from before keeps a user PGDATA
// under the data mount (a common recipe, PGDATA=/var/lib/postgresql/data/pgdata, holds its data
// there); a user PGDATA outside the mount would put the data outside the volume, so the
// version's directory replaces it and ignored reports that. Empty for other kinds.
func MemberDataEnv(svc *core.Service, user string) (env map[string]string, ignored bool) {
	if svc.Source.DatabaseKind != "postgres" || svc.Platform != "" {
		return nil, false
	}
	v, ok := VersionOf(svc)
	if !ok || v.PGDATA == "" {
		return nil, false
	}
	if d := svc.Source.DatabaseDataDir; d != "" {
		return map[string]string{EnvPGDATA: d}, user != "" && user != d
	}
	if user != "" {
		if UnderDataMount(svc, user) {
			return map[string]string{EnvPGDATA: user}, false
		}
		return map[string]string{EnvPGDATA: v.PGDATA}, true
	}
	return map[string]string{EnvPGDATA: v.PGDATA}, false
}

// UnderDataMount reports whether dir is the data volume's mount path of svc or below it.
func UnderDataMount(svc *core.Service, dir string) bool {
	mount := ""
	for _, vol := range svc.Volumes {
		if vol.Name == "data" {
			mount = vol.MountPath
		}
	}
	if mount == "" || !path.IsAbs(dir) {
		return false
	}
	d := path.Clean(dir)
	return d == mount || strings.HasPrefix(d, strings.TrimSuffix(mount, "/")+"/")
}

// Creatable reports whether new databases may choose v (end-of-life versions stay usable by
// the databases that already run them).
func Creatable(v Version, now time.Time) bool {
	return !v.Deprecated && (v.EOL == "" || v.EOL >= now.UTC().Format("2006-01"))
}

func versionIDs(kind string) string {
	var ids []string
	for _, v := range catalog[kind] {
		ids = append(ids, v.ID)
	}
	return strings.Join(ids, ", ")
}

// Volume size thresholds (core.Volume.SizeGB), in GB.
const (
	MinVolumeGB = 1
	MaxVolumeGB = 16384
	// VolumeWarnPercent is the usage share at which the storage view warns.
	VolumeWarnPercent = 80
)

// ValidateVolumeSize checks a requested size threshold (0: none).
func ValidateVolumeSize(gb int) error {
	if gb != 0 && (gb < MinVolumeGB || gb > MaxVolumeGB) {
		return fmt.Errorf("volume size must be between %d and %d GB", MinVolumeGB, MaxVolumeGB)
	}
	return nil
}

// DataVolumeSize is the size threshold of svc's data volume (0: none).
func DataVolumeSize(svc *core.Service) int {
	for _, v := range svc.Volumes {
		if v.Name == "data" {
			return v.SizeGB
		}
	}
	return 0
}

// CheckChange refuses database changes that would need a data migration Berth does not do:
// another version (a major upgrade, or Redis to Valkey) and a smaller volume threshold. cur is
// the stored service, next the edited one after Normalize.
func CheckChange(cur, next *core.Service) error {
	if !IsDatabase(cur) || !IsDatabase(next) {
		return nil
	}
	from, okFrom := VersionOf(cur)
	to, okTo := VersionOf(next)
	if okFrom && okTo && from.ID != to.ID {
		return &FieldError{Field: "source.database_version", Message: fmt.Sprintf(
			"%s cannot become %s in place: Berth does not upgrade or convert a data directory. Create a new database on %s, restore a backup of this one into it, then link your services to it",
			from.Label, to.Label, to.Label)}
	}
	if a, b := DataVolumeSize(cur), DataVolumeSize(next); b < a {
		return &FieldError{Field: "volume_size_gb", Message: fmt.Sprintf("the volume size threshold can only grow (from %d GB)", a)}
	}
	return nil
}

// FieldError is a refused database change (422 on Field).
type FieldError struct{ Field, Message string }

func (e *FieldError) Error() string { return e.Message }
