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
	"net/url"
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

// BindingKey marks credentials derived from a live storage binding, so dispatch can refresh them.
const BindingKey = "BERTH_DUCKDB_S3_BINDING_ID"

// Variables Berth sets for the app. Platform values win over variables of the same name.
const (
	DataDirKey  = "DUCKDB_DATA_DIR"
	StorageKey  = "DUCKDB_STORAGE"
	BucketKey   = "DUCKDB_S3_BUCKET"
	EndpointKey = "DUCKDB_S3_ENDPOINT"
	RegionKey   = "DUCKDB_S3_REGION"
	PrefixKey   = "DUCKDB_S3_PREFIX"
	UseSSLKey   = "DUCKDB_S3_USE_SSL"
	// WriterKey names the writer protocol the container is deployed under (unset: one writer at
	// a time). The image must run that protocol or refuse to start: the label only says it can.
	WriterKey = "DUCKDB_WRITER"
)

// Writer protocols (core.DuckDB.Writer). The image lists the ones it implements in its
// dev.berth.duckdb.writer label and the agent refuses to start it otherwise.
const (
	// WriterHandoff: a new instance shares the volume with the old one and takes the database
	// over before the old one stops (the app coordinates through files on the volume).
	WriterHandoff = "handoff-v1"
	// WriterLease: the database lives in object storage and a lease picks the one writer among
	// any number of replicas, so nothing stays on a volume and the service may run on every
	// node. The other instances reach the holder through BERTH_INSTANCE_HOST.
	WriterLease = "lease-v1"
)

// MinStopGrace is the stop grace a writer protocol needs to hand the database over.
const MinStopGrace = 60

// Credential variables the user sets on the service (secret, never platform values).
const (
	AccessKeyIDKey     = "DUCKDB_S3_ACCESS_KEY_ID"
	SecretAccessKeyKey = "DUCKDB_S3_SECRET_ACCESS_KEY"
)

var (
	bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionRe = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	prefixRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}(/[A-Za-z0-9][A-Za-z0-9_-]{0,63}){0,3}$`)
	hostRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
)

// InvalidError names the offending field (the API maps it to a 422).
type InvalidError struct{ Field, Message string }

func (e *InvalidError) Error() string { return e.Message }

func invalid(field, msg string) error { return &InvalidError{Field: "duckdb." + field, Message: msg} }

// Normalize validates svc.DuckDB and gives the service what its writer protocol needs. A single
// writer gets a volume at the mount path (an existing one is reused), stateful recreate
// deployments and one replica; the protocols get their structural requirements checked. It runs
// before the generic service validation, which checks the mount path.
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
	switch d.Writer {
	case "":
	case WriterLease:
		return normalizeLease(svc)
	case WriterHandoff:
		if !svc.VolumeOverlap || svc.Replicas != 1 || !overlapping(svc) {
			return invalid("writer", WriterHandoff+" requires volume_overlap, one replica, bluegreen or rolling, an HTTP port, a health check path and at least 60 seconds stop grace")
		}
	default:
		return invalid("writer", "writer must be "+WriterHandoff+", "+WriterLease+" or empty (one writer at a time)")
	}
	if svc.VolumeOverlap && d.Writer == "" {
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
	if d.Writer == WriterHandoff {
		svc.Stateful, svc.Canary = false, 0
	} else {
		svc.Stateful, svc.Replicas, svc.Strategy, svc.Canary = true, 1, core.StrategyRecreate, 0
	}
	return nil
}

func normalizeLease(svc *core.Service) error {
	d := svc.DuckDB
	if d.Storage != core.DuckDBStorageR2 {
		return invalid("storage", WriterLease+" keeps the databases in object storage; set storage r2")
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
		return invalid("writer", WriterLease+" keeps nothing on a volume; remove the service's volumes")
	}
	if svc.Replicas < 1 || !overlapping(svc) {
		return invalid("writer", WriterLease+" requires bluegreen or rolling, an HTTP port, a health check path and at least 60 seconds stop grace")
	}
	// Non-holders forward to the holder, which may run on another node.
	svc.Stateful, svc.Canary, svc.InstanceAddressing = false, 0, true
	return nil
}

// overlapping reports whether svc deploys the way a writer protocol needs: the new instance is
// healthy (it reports it once it holds or can reach the database) before the old one stops, and
// the old one has time to hand over.
func overlapping(svc *core.Service) bool {
	return (svc.Strategy == core.StrategyBlueGreen || svc.Strategy == core.StrategyRolling) && svc.Port > 0 && svc.Health.Path != "" && svc.StopGrace >= MinStopGrace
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
// makes safe: a single-writer or handoff-v1 service moving to lease-v1. Its data must already
// be in next's bucket and prefix (native migration, or the same R2 settings); the caller
// confirms that. A single-writer predecessor stops before the first lease writer starts.
func LeaseUpgrade(cur, next *core.DuckDB) bool {
	return cur != nil && next != nil && (cur.Writer == "" || cur.Writer == WriterHandoff) && next.Writer == WriterLease && next.Storage == core.DuckDBStorageR2
}

// Locked reports whether next changes what decides where cur's data lives. The writer protocol
// is not part of it: a deployment under another protocol stops the old writer first. Once a service has
// deployed, a different mount path, backend, bucket, endpoint or prefix would open an empty
// database (and apps that record their target refuse to switch), so the API refuses it.
func Locked(cur, next *core.DuckDB) bool {
	if cur == nil {
		return false
	}
	if next == nil || cur.MountPath != next.MountPath || cur.Storage != next.Storage {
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
	out = map[string]string{DataDirKey: d.MountPath, StorageKey: "local"}
	if d.Writer != "" {
		out[WriterKey] = d.Writer
	}
	if d.Storage != core.DuckDBStorageR2 || d.R2 == nil {
		return out, "", nil
	}
	accessKey, secretKey := vars[AccessKeyIDKey], vars[SecretAccessKeyKey]
	bindingID := vars["BERTH_S3_BINDING_ID"]
	derived := vars[BindingKey] != ""
	if derived && vars[BindingKey] != bindingID {
		return nil, "", fmt.Errorf("DuckDB storage binding changed; redeploy with the current binding")
	}
	if derived || accessKey == "" && secretKey == "" {
		endpoint, parseErr := url.Parse(vars["BERTH_S3_ENDPOINT"])
		matches := parseErr == nil && endpoint.Scheme == "https" && endpoint.User == nil &&
			(endpoint.Path == "" || endpoint.Path == "/") && endpoint.RawQuery == "" && endpoint.Fragment == "" &&
			strings.EqualFold(endpoint.Host, d.R2.Endpoint) && vars["BERTH_S3_BUCKET"] == d.R2.Bucket
		if bindingID != "" && matches {
			if vars["BERTH_S3_PERMISSION"] != "write" {
				return nil, "", fmt.Errorf("DuckDB storage requires a writable bucket binding")
			}
			accessKey, secretKey = vars["BERTH_S3_ACCESS_KEY_ID"], vars["BERTH_S3_SECRET_ACCESS_KEY"]
			out[AccessKeyIDKey], out[SecretAccessKeyKey], out[BindingKey] = accessKey, secretKey, bindingID
		} else if derived {
			return nil, "", fmt.Errorf("DuckDB storage binding no longer matches its bucket and endpoint")
		}
	}
	if accessKey == "" || secretKey == "" {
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

// EnvMismatch lists the keys of out (Env's variables) whose value differs from what the running
// service already has in cur. Keys missing from cur are not compared; a caller that knows the
// app's defaults fills them in first. Platform values win, so a difference here would move the
// app to another database.
func EnvMismatch(out, cur map[string]string) []string {
	var keys []string
	for k, want := range out {
		have, ok := cur[k]
		if !ok {
			continue
		}
		same := have == want
		switch k {
		case StorageKey:
			same = orDefault(have, "local") == want
		case EndpointKey:
			same = strings.EqualFold(have, want)
		case RegionKey:
			same = orDefault(have, "auto") == want
		case UseSSLKey:
			same = (have != "false") == (want != "false")
		case DataDirKey:
			same = have != "" && path.Clean(have) == want
		}
		if !same {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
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

// ValidateWriter checks svc's writer protocol again before any container starts, with the
// deployment's resolved platform variables: settings that changed since the service was saved
// must not bypass Normalize, and a lease writer needs its bucket in this environment.
func ValidateWriter(svc *core.Service, vars map[string]string) error {
	if svc.DuckDB == nil || svc.DuckDB.Writer == "" {
		return nil
	}
	copy := *svc
	copy.DuckDB = Clone(svc.DuckDB)
	copy.Volumes = slices.Clone(svc.Volumes)
	if err := Normalize(&copy); err != nil {
		return err
	}
	if svc.DuckDB.Writer == WriterLease && vars[StorageKey] != "s3" {
		return invalid("writer", WriterLease+" needs the object storage credentials in this environment")
	}
	return nil
}
