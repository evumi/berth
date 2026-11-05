// Package duckdb configures embedded DuckDB databases (core.Service.DuckDB). Unlike the
// managed database kinds there is no database container: DuckDB runs inside the service, one
// process owns the files, and Berth provides a private volume and the variables the app reads
// (the conventions Evumi uses). With storage r2 the database itself lives in an S3-compatible
// bucket through the duckdb_object_storage extension; the volume keeps the owner lock, state
// and spill files. Local databases have no Berth backups: only the owning process can take a
// consistent copy, so durability beyond the volume comes from r2.
package duckdb

import (
	"fmt"
	"net"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// DefaultMountPath is where the database volume is mounted when none is given.
const DefaultMountPath = "/data/duckdb"

// VolumeName is the volume Normalize adds when no volume is mounted at the mount path.
const VolumeName = "duckdb"

// Variables Berth sets for the app. Platform values win over variables of the same name.
const (
	DataDirKey          = "DUCKDB_DATA_DIR"
	AnalyticsDataDirKey = "ANALYTICS_DATA_DIR"
	StorageKey          = "DUCKDB_STORAGE"
	BucketKey           = "DUCKDB_S3_BUCKET"
	EndpointKey         = "DUCKDB_S3_ENDPOINT"
	RegionKey           = "DUCKDB_S3_REGION"
	PrefixKey           = "DUCKDB_S3_PREFIX"
	UseSSLKey           = "DUCKDB_S3_USE_SSL"
)

// Credential variables the user sets on the service (secret, never platform values).
const (
	AccessKeyIDKey     = "DUCKDB_S3_ACCESS_KEY_ID"
	SecretAccessKeyKey = "DUCKDB_S3_SECRET_ACCESS_KEY"
)

var (
	handoffCompatibility = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	bucketRe             = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionRe             = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	prefixRe             = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}(/[A-Za-z0-9][A-Za-z0-9_-]{0,63}){0,3}$`)
	hostRe               = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
)

// InvalidError names the offending field (the API maps it to a 422).
type InvalidError struct{ Field, Message string }

func (e *InvalidError) Error() string { return e.Message }

func invalid(field, msg string) error { return &InvalidError{Field: "duckdb." + field, Message: msg} }

// Normalize validates svc.DuckDB and gives the service what a single-writer database needs:
// a volume at the mount path (an existing one is reused), stateful recreate deployments and
// one replica. It runs before the generic service validation, which checks the mount path.
func Normalize(svc *core.Service) error {
	d := svc.DuckDB
	if d == nil {
		return nil
	}
	if svc.Source.Type == core.SourceDatabase {
		return invalid("", "database services cannot hold a DuckDB database; set duckdb on the application that opens it")
	}
	if svc.Source.Type == core.SourceWorker {
		return invalid("", "Workers keep their data in SQLite or libSQL; DuckDB is for image, Git and compose services")
	}
	if d.Handoff != "" && d.Handoff != "evumi-v1" && d.Handoff != LeaseHandoff {
		return invalid("handoff", "unsupported ownership protocol")
	}
	if d.Handoff == LeaseHandoff {
		return normalizeLease(svc)
	}
	if d.Handoff == "evumi-v1" {
		// Keep the previous reviewed digest valid for existing installations and rollback.
		reviewed := slices.Contains([]string{
			"ghcr.io/evumi/evumi@sha256:ba23a68a5283a8bb5d32221b5c0e4f9afbc8b5d1e2d88a1688983c2e4ae00f60", // 0.2.10
			"ghcr.io/evumi/evumi@sha256:ed1f826a8de8420d9878668fbfcf9d606596cf1f0edbabe1f6e6538ccd901a6b", // 0.2.12
		}, svc.Source.Image)
		if !reviewed || !slices.Equal(svc.Command, AnalyticsCommand) {
			return invalid("handoff", "evumi-v1 requires a reviewed Evumi object-storage image digest and analytics entrypoint")
		}
		if !svc.VolumeOverlap || svc.Replicas != 1 || (svc.Strategy != core.StrategyBlueGreen && svc.Strategy != core.StrategyRolling) || svc.Port < 1 || svc.Health.Path != "/_evumi/ready" || svc.StopGrace < 60 {
			return invalid("handoff", "evumi-v1 requires volume overlap, one replica, bluegreen or rolling, an HTTP port, /_evumi/ready and at least 60 seconds stop grace")
		}
	}
	if svc.VolumeOverlap && d.Handoff == "" {
		return invalid("", "DuckDB allows one writer, so volume_overlap is not allowed with duckdb")
	}
	if d.MountPath == "" {
		d.MountPath = DefaultMountPath
	}
	if d.MountPath != path.Clean(d.MountPath) || !strings.HasPrefix(d.MountPath, "/") || d.MountPath == "/" {
		return invalid("mount_path", "mount_path must be a clean absolute path")
	}
	switch d.Storage {
	case "", core.DuckDBStorageLocal:
		d.Storage, d.R2 = core.DuckDBStorageLocal, nil
	case core.DuckDBStorageR2:
		if err := normalizeR2(d.R2); err != nil {
			return err
		}
	default:
		return invalid("storage", "storage must be local or r2")
	}
	mounted := false
	for _, v := range svc.Volumes {
		mounted = mounted || v.MountPath == d.MountPath
	}
	if !mounted {
		for _, v := range svc.Volumes {
			if v.Name == VolumeName {
				return invalid("mount_path", "the service already has a volume named duckdb at another path; set mount_path to it")
			}
		}
		svc.Volumes = append(svc.Volumes, core.Volume{Name: VolumeName, MountPath: d.MountPath})
	}
	if d.Handoff == "evumi-v1" {
		svc.Stateful, svc.Canary = false, 0
	} else {
		svc.Stateful, svc.Replicas, svc.Strategy, svc.Canary = true, 1, core.StrategyRecreate, 0
	}
	return nil
}

// LeaseHandoff is Evumi's multi-node ownership: a Redis lease picks the one writer among any
// number of replicas and the databases live in object storage, so the service keeps nothing on
// a volume and may run on every node (failover and geo routing apply to it).
const LeaseHandoff = "evumi-lease-v1"

// ReviewedLeaseImages are the Evumi object-storage image digests reviewed to implement
// LeaseHandoff. Until a release is reviewed it is empty and the protocol is refused.
var ReviewedLeaseImages []string

// AnalyticsCommand is the reviewed analytics entrypoint of Evumi images.
var AnalyticsCommand = []string{"bun", "--smol", "run", "apps/analytics/src/index.ts"}

func normalizeLease(svc *core.Service) error {
	d := svc.DuckDB
	if !slices.Contains(ReviewedLeaseImages, svc.Source.Image) || !slices.Equal(svc.Command, AnalyticsCommand) {
		return invalid("handoff", LeaseHandoff+" requires a reviewed multi-node Evumi object-storage image digest and the analytics entrypoint")
	}
	if d.Storage != core.DuckDBStorageR2 {
		return invalid("storage", LeaseHandoff+" keeps the databases in object storage; set storage r2")
	}
	if err := normalizeR2(d.R2); err != nil {
		return err
	}
	if d.MountPath == "" {
		d.MountPath = DefaultMountPath
	}
	if d.MountPath != path.Clean(d.MountPath) || !strings.HasPrefix(d.MountPath, "/") || d.MountPath == "/" {
		return invalid("mount_path", "mount_path must be a clean absolute path")
	}
	// The mount path is scratch space in the container: a volume would pin the service to a node.
	if len(svc.Volumes) > 0 || svc.VolumeOverlap {
		return invalid("handoff", LeaseHandoff+" keeps nothing on a volume; remove the service's volumes")
	}
	if svc.Replicas < 1 || (svc.Strategy != core.StrategyBlueGreen && svc.Strategy != core.StrategyRolling) || svc.Port < 1 || svc.Health.Path != "/_evumi/ready" || svc.StopGrace < 60 {
		return invalid("handoff", LeaseHandoff+" requires bluegreen or rolling, an HTTP port, /_evumi/ready and at least 60 seconds stop grace")
	}
	svc.Stateful, svc.Canary = false, 0
	return nil
}

// ValidateLeaseSettings is the shared multi-node contract between templates and deployment.
func ValidateLeaseSettings(vars map[string]string) error {
	if vars["EVUMI_OWNERSHIP"] != "redis" || !handoffCompatibility.MatchString(vars["EVUMI_HANDOFF_COMPATIBILITY"]) || len(vars["INTERNAL_API_SECRET"]) < 32 || vars["EVUMI_MIGRATION_MODE"] != "" || vars["EVUMI_HANDOFF_HOST"] != "" {
		return invalid("handoff", "multi-node Evumi needs EVUMI_OWNERSHIP=redis, a compatibility identifier and an internal secret of at least 32 characters, and no migration mode or fixed handoff host")
	}
	return nil
}

func normalizeR2(r *core.DuckDBR2) error {
	if r == nil {
		return invalid("r2", "storage r2 needs r2.bucket, r2.endpoint and r2.prefix")
	}
	r.Bucket = strings.TrimSpace(r.Bucket)
	r.Endpoint = strings.ToLower(strings.TrimSpace(r.Endpoint))
	r.Region = strings.TrimSpace(r.Region)
	r.Prefix = strings.Trim(strings.TrimSpace(r.Prefix), "/")
	if r.Region == "" {
		r.Region = "auto"
	}
	if !bucketRe.MatchString(r.Bucket) || strings.Contains(r.Bucket, "..") {
		return invalid("r2.bucket", "bucket must be a valid S3 bucket name")
	}
	if !validEndpoint(r.Endpoint) {
		return invalid("r2.endpoint", "endpoint is a host name with an optional port, without https://, e.g. ACCOUNT_ID.r2.cloudflarestorage.com")
	}
	if !regionRe.MatchString(r.Region) {
		return invalid("r2.region", "region must be lowercase letters, digits or '-' (auto for R2)")
	}
	if len(r.Prefix) > 160 || !prefixRe.MatchString(r.Prefix) {
		return invalid("r2.prefix", "prefix is at most 160 characters in up to four path segments of letters, digits, '_' or '-'")
	}
	return nil
}

func validEndpoint(e string) bool {
	host := e
	if h, p, err := net.SplitHostPort(e); err == nil {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
		host = h
	}
	return len(host) <= 253 && hostRe.MatchString(host)
}

// LeaseUpgrade reports whether next is the one storage change Locked refuses that a migration
// makes safe: an evumi-v1 service moving to LeaseHandoff. Its data must already be in next's
// bucket and prefix (native migration, or the same R2 settings); the caller confirms that.
func LeaseUpgrade(cur, next *core.DuckDB) bool {
	return cur != nil && next != nil && cur.Handoff == "evumi-v1" && next.Handoff == LeaseHandoff && next.Storage == core.DuckDBStorageR2
}

// Locked reports whether next changes what decides where cur's data lives. Once a service has
// deployed, a different mount path, backend, bucket, endpoint or prefix would open an empty
// database (and Evumi-style apps refuse to switch targets), so the API refuses it.
func Locked(cur, next *core.DuckDB) bool {
	if cur == nil {
		return false
	}
	if next == nil || cur.MountPath != next.MountPath || cur.Storage != next.Storage || cur.Handoff != next.Handoff {
		return true
	}
	if cur.R2 == nil || next.R2 == nil {
		return cur.R2 != next.R2
	}
	return cur.R2.Bucket != next.R2.Bucket || cur.R2.Endpoint != next.R2.Endpoint || cur.R2.Prefix != next.R2.Prefix
}

// Clone deep-copies d (PATCH decodes into a copy, never into the stored value).
func Clone(d *core.DuckDB) *core.DuckDB {
	if d == nil {
		return nil
	}
	c := *d
	if d.R2 != nil {
		r := *d.R2
		c.R2 = &r
	}
	return &c
}

// EnvPrefix is the object prefix of env: every environment writes its own namespace, so a
// preview never opens production's database (one writer per prefix, rule 7).
func EnvPrefix(prefix string, env *core.Environment) string {
	if env.Kind == core.EnvPreview {
		return prefix + "/preview-" + strings.ToLower(env.ID)
	}
	return prefix + "/production"
}

// Env returns the variables Berth sets for a service with a DuckDB database in env, given the
// service's resolved variables. A preview without the bucket credentials (they are not copied
// from production unless the user does it, rule 7) uses a local database in its own volume;
// note says so for the deployment log. Production without them is an error.
func Env(d *core.DuckDB, env *core.Environment, vars map[string]string) (out map[string]string, note string, err error) {
	if d == nil {
		return nil, "", nil
	}
	out = map[string]string{DataDirKey: d.MountPath, AnalyticsDataDirKey: d.MountPath, StorageKey: "local"}
	if d.Storage != core.DuckDBStorageR2 || d.R2 == nil {
		return out, "", nil
	}
	if vars[AccessKeyIDKey] == "" || vars[SecretAccessKeyKey] == "" {
		if env.Kind == core.EnvPreview {
			return out, "DuckDB: this preview has no " + AccessKeyIDKey + "/" + SecretAccessKeyKey + ", so it uses a local database in its own volume.", nil
		}
		return nil, "", fmt.Errorf("DuckDB storage is r2: set %s and %s on the service in %s", AccessKeyIDKey, SecretAccessKeyKey, env.Name)
	}
	out[StorageKey] = "s3"
	out[BucketKey] = d.R2.Bucket
	out[EndpointKey] = d.R2.Endpoint
	out[RegionKey] = d.R2.Region
	out[PrefixKey] = EnvPrefix(d.R2.Prefix, env)
	out[UseSSLKey] = "true"
	return out, "", nil
}

// VolumeChanged protects the physical data volume as well as its container mount path.
func VolumeChanged(cur, next *core.Service) bool {
	if cur.DuckDB == nil {
		return false
	}
	name := func(s *core.Service) string {
		for _, v := range s.Volumes {
			if v.MountPath == cur.DuckDB.MountPath {
				return v.Name
			}
		}
		return ""
	}
	return name(cur) != name(next)
}

// ValidateHandoff checks the effective image and environment again before any container
// starts. Rollback images and variable changes must not bypass admission validation.
func ValidateHandoff(svc *core.Service, image string, vars map[string]string) error {
	if svc.DuckDB == nil || svc.DuckDB.Handoff == "" {
		return nil
	}
	copy := *svc
	copy.Source.Image = image
	if err := Normalize(&copy); err != nil {
		return err
	}
	if svc.DuckDB.Handoff == LeaseHandoff {
		if err := ValidateLeaseSettings(vars); err != nil {
			return err
		}
		if vars[StorageKey] != "s3" {
			return invalid("handoff", LeaseHandoff+" needs the object storage credentials in this environment")
		}
		return nil
	}
	if err := ValidateHandoffSettings(vars); err != nil {
		return err
	}
	if vars[AnalyticsDataDirKey] != "" && vars[AnalyticsDataDirKey] != svc.DuckDB.MountPath {
		return invalid("handoff", "analytics ownership directory must be on the DuckDB data volume")
	}
	if vars["EVUMI_HANDOFF_HOST"] != "" {
		return invalid("handoff", "handoff host must use the container private address discovery")
	}
	return nil
}

// ValidateHandoffSettings shares the ownership contract between templates and deployment.
func ValidateHandoffSettings(vars map[string]string) error {
	if vars["EVUMI_HANDOFF"] != "1" || !handoffCompatibility.MatchString(vars["EVUMI_HANDOFF_COMPATIBILITY"]) || len(vars["INTERNAL_API_SECRET"]) < 32 || (vars["EVUMI_HANDOFF_BOOTSTRAP"] != "0" && vars["EVUMI_HANDOFF_BOOTSTRAP"] != "1") {
		return invalid("handoff", "missing or invalid shared Evumi ownership settings")
	}
	return nil
}
