// Package databases creates project database services (source.type = database): Postgres,
// MySQL, Redis, MongoDB and libSQL on pinned images, stateful (recreate) with one named volume,
// generated credentials stored as variables of the database service, and a connection URL
// variable (<KIND>_URL; libSQL also LIBSQL_AUTH_TOKEN) injected into every linked service.
//
// Credentials are per environment: each environment (production and every preview) gets its
// own randomly generated password the first time the database is created or deployed there,
// so previews never see production credentials (AGENTS.md rule 7).
package databases

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/serviceaddress"
	"github.com/evumi/berth/internal/panel/store"
)

// Kind describes one supported database engine.
type Kind struct {
	Name    string
	Version string // the only supported major version
	Image   string // pinned tag
	Port    int
	Mount   string // data directory inside the container
	URLKey  string // variable injected into linked services
	Ext     string // backup file extension (before .gz)
	// MemoryMB is the default memory limit.
	MemoryMB int
	// StartTimeout covers first-boot initialisation.
	StartTimeout int
	// HealthPath is the HTTP health check path; empty means a TCP check.
	HealthPath string
}

var kinds = map[string]Kind{
	"postgres": {Name: "postgres", Version: "17", Image: "postgres:17.11-alpine", Port: 5432, Mount: "/var/lib/postgresql/data",
		URLKey: "POSTGRES_URL", Ext: "sql", MemoryMB: 512, StartTimeout: 180},
	"mysql": {Name: "mysql", Version: "8.4", Image: "mysql:8.4.13", Port: 3306, Mount: "/var/lib/mysql",
		URLKey: "MYSQL_URL", Ext: "sql", MemoryMB: 1024, StartTimeout: 300},
	"redis": {Name: "redis", Version: "7", Image: "redis:7.4.11-alpine", Port: 6379, Mount: "/data",
		URLKey: "REDIS_URL", Ext: "rdb", MemoryMB: 256, StartTimeout: 120},
	"mongodb": {Name: "mongodb", Version: "8", Image: "mongo:8.0.34", Port: 27017, Mount: "/data/db",
		URLKey: "MONGODB_URL", Ext: "archive", MemoryMB: 1024, StartTimeout: 180},
	// sqld's HTTP port serves Hrana over HTTP and WebSocket; /health answers without a token.
	"libsql": {Name: "libsql", Version: "0.24", Image: "ghcr.io/tursodatabase/libsql-server:v0.24.33", Port: 8080, Mount: "/var/lib/sqld",
		URLKey: LibSQLURLKey, Ext: "sql", MemoryMB: 256, StartTimeout: 120, HealthPath: "/health"},
}

// Lookup returns the kind for name.
func Lookup(name string) (Kind, bool) {
	k, ok := kinds[name]
	return k, ok
}

// Kinds lists the supported kinds in a stable order.
func Kinds() []Kind {
	return []Kind{kinds["postgres"], kinds["mysql"], kinds["redis"], kinds["mongodb"], kinds["libsql"]}
}

// Variable keys of the database service itself. Users are fixed names; passwords are random.
const (
	dbUser = "app"
	dbName = "app"
)

// DefaultDatabaseName is the application database Berth generates for a database that has one
// (PostgreSQL, MySQL and, since MongoDatabaseKey, MongoDB).
const DefaultDatabaseName = dbName

// HasMongoDatabase reports whether the MongoDB service serviceID has an application database in
// vars (the variables of one environment): true only for a MongoDB created after the marker.
func HasMongoDatabase(vars []core.Variable, serviceID string) bool {
	return hasVar(vars, serviceID, MongoDatabaseKey)
}

// serviceScoped drops a MongoDB application database that does not come from the service's own
// variable. Resolve merges environment-wide variables in, so an environment-wide
// MONGO_INITDB_DATABASE (set for another container) would otherwise name a database in the URL
// of a MongoDB that was created without one.
func (c Credentials) serviceScoped(kind string, vars []core.Variable, serviceID string) Credentials {
	if kind == "mongodb" && !HasMongoDatabase(vars, serviceID) {
		c.Database = ""
	}
	return c
}

// ApplicationDatabase returns the application database of the MongoDB db in envID: the value of
// its own MONGO_INITDB_DATABASE variable, "" for one created without it (or another engine).
func (m *Manager) ApplicationDatabase(ctx context.Context, os store.OrgStore, db *core.Service, envID string) (string, error) {
	if db.Source.DatabaseKind != "mongodb" {
		return "", nil
	}
	vars, err := os.Variables(ctx, envID)
	if err != nil {
		return "", err
	}
	if !HasMongoDatabase(vars, db.ID) {
		return "", nil
	}
	resolved, _, err := m.Secrets.Resolve(ctx, os, envID, db.ID)
	if err != nil {
		return "", err
	}
	return resolved[MongoDatabaseKey], nil
}

// RedisMaxMemory returns the Redis db's own RedisMaxMemoryKey variable in envID, "" without one.
func (m *Manager) RedisMaxMemory(ctx context.Context, os store.OrgStore, db *core.Service, envID string) (string, error) {
	vars, err := os.Variables(ctx, envID)
	if err != nil || !hasVar(vars, db.ID, RedisMaxMemoryKey) {
		return "", err
	}
	resolved, _, err := m.Secrets.Resolve(ctx, os, envID, db.ID)
	if err != nil {
		return "", err
	}
	return resolved[RedisMaxMemoryKey], nil
}

// Credentials are the values generated for one environment.
type Credentials struct {
	User     string
	Password string
	Database string
	// RootPassword is set for MySQL (root) and is the root password for MongoDB.
	RootPassword string
	// MaxMemory is a new Redis's RedisMaxMemoryKey; "" stores none (no limit of its own).
	MaxMemory string
	// key is libSQL's token signing key, set only on freshly generated credentials. It is
	// stored sealed (database_signing_keys), never as a variable.
	key ed25519.PrivateKey
}

// Generate returns fresh credentials for kind. For libSQL, Password is the full-access token.
func Generate(kind string) Credentials {
	if kind == "libsql" {
		return newLibSQLCredentials(time.Now())
	}
	c := Credentials{User: dbUser, Password: Password(32), Database: dbName}
	switch kind {
	case "mysql":
		c.RootPassword = Password(32)
	case "mongodb":
		c.User, c.RootPassword = "root", c.Password
	case "redis":
		c.User, c.Database, c.MaxMemory = "default", "0", RedisMaxMemoryAuto
	}
	return c
}

const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// Password returns n random alphanumeric characters (URL-safe, shell-safe, ~5.95 bits each).
// From n >= 3 it holds at least one upper-case letter, one lower-case letter and one digit, so
// an application's password policy accepts it; a draw without one is discarded and repeated
// (about 1.5% of 24-character draws), which keeps the rest uniform.
func Password(n int) string {
	b := make([]byte, n)
	max := big.NewInt(int64(len(alnum)))
	for {
		var upper, lower, digit bool
		for i := range b {
			v, err := rand.Int(rand.Reader, max)
			if err != nil {
				panic("databases: crypto/rand failed: " + err.Error())
			}
			c := alnum[v.Int64()]
			b[i] = c
			switch {
			case c >= 'A' && c <= 'Z':
				upper = true
			case c >= 'a' && c <= 'z':
				lower = true
			default:
				digit = true
			}
		}
		if n < 3 || upper && lower && digit {
			return string(b)
		}
	}
}

// ServiceVariables are the variables stored on the database service (the image reads them).
func ServiceVariables(kind string, c Credentials) map[string]string {
	switch kind {
	case "postgres":
		return map[string]string{"POSTGRES_USER": c.User, "POSTGRES_PASSWORD": c.Password, "POSTGRES_DB": c.Database}
	case "mysql":
		return map[string]string{"MYSQL_ROOT_PASSWORD": c.RootPassword, "MYSQL_USER": c.User, "MYSQL_PASSWORD": c.Password, "MYSQL_DATABASE": c.Database}
	case "redis":
		vals := map[string]string{"REDIS_PASSWORD": c.Password}
		if c.MaxMemory != "" {
			vals[RedisMaxMemoryKey] = c.MaxMemory
		}
		return vals
	case "mongodb":
		vals := map[string]string{"MONGO_INITDB_ROOT_USERNAME": c.User, "MONGO_INITDB_ROOT_PASSWORD": c.Password, MongoReplicaKey: Password(64)}
		if c.Database != "" {
			vals[MongoDatabaseKey] = c.Database
		}
		return vals
	case "libsql":
		return libsqlServiceVariables(c)
	}
	return nil
}

// CredentialKeys are the variables of the database service that hold its credentials for kind
// (the keys ServiceVariables generates). They are the only variables the panel may reveal
// (secrets.Box.RevealDatabaseCredentials; ARCHITECTURE §5). libSQL's are the token only: its
// public key and node mode are not secrets, and its private key is never a variable.
func CredentialKeys(kind string) []string {
	switch kind {
	case "postgres":
		return []string{"POSTGRES_USER", "POSTGRES_PASSWORD", "POSTGRES_DB"}
	case "mysql":
		return []string{"MYSQL_ROOT_PASSWORD", "MYSQL_USER", "MYSQL_PASSWORD", "MYSQL_DATABASE"}
	case "redis":
		return []string{"REDIS_PASSWORD"}
	case "mongodb":
		return []string{"MONGO_INITDB_ROOT_USERNAME", "MONGO_INITDB_ROOT_PASSWORD", MongoDatabaseKey}
	case "libsql":
		return []string{LibSQLTokenKey}
	}
	return nil
}

// credentialKey is the variable whose presence means an environment is provisioned.
func credentialKey(kind string) string {
	switch kind {
	case "postgres":
		return "POSTGRES_PASSWORD"
	case "mysql":
		return "MYSQL_PASSWORD"
	case "redis":
		return "REDIS_PASSWORD"
	case "mongodb":
		return "MONGO_INITDB_ROOT_PASSWORD"
	case "libsql":
		return LibSQLTokenKey
	}
	return ""
}

// CredentialsFromEnv reads credentials back from the database service's resolved variables.
func CredentialsFromEnv(kind string, env map[string]string) (Credentials, bool) {
	var c Credentials
	switch kind {
	case "postgres":
		c = Credentials{User: env["POSTGRES_USER"], Password: env["POSTGRES_PASSWORD"], Database: env["POSTGRES_DB"]}
		if c.User == "" {
			c.User = "postgres"
		}
		if c.Database == "" {
			c.Database = c.User
		}
	case "mysql":
		c = Credentials{User: env["MYSQL_USER"], Password: env["MYSQL_PASSWORD"], Database: env["MYSQL_DATABASE"], RootPassword: env["MYSQL_ROOT_PASSWORD"]}
	case "redis":
		c = Credentials{User: "default", Password: env["REDIS_PASSWORD"], Database: "0"}
	case "mongodb":
		c = Credentials{User: env["MONGO_INITDB_ROOT_USERNAME"], Password: env["MONGO_INITDB_ROOT_PASSWORD"], RootPassword: env["MONGO_INITDB_ROOT_PASSWORD"], Database: env[MongoDatabaseKey]}
	case "libsql":
		c = Credentials{Password: env[LibSQLTokenKey]}
	default:
		return c, false
	}
	return c, c.Password != ""
}

// URL is the connection string linked services receive. host is the database service slug,
// which resolves on the environment's network.
//
// libSQL's URL carries no credentials (the token is LIBSQL_AUTH_TOKEN) and is http://: the
// server has no TLS, and the official clients read libsql:// as TLS (https/wss) unless ?tls=0
// is added, while http:// (Hrana over HTTP) works as is (checked with @libsql/client 0.18).
//
// MongoDB names its replica set: mongosh (and any client that treats one seed without it as a
// direct connection) otherwise talks to whichever member the slug resolves to, often a
// secondary ("not primary"); with it, every client discovers the set and follows the primary.
func URL(kind, host string, c Credentials) string {
	return InternalURL(kind, host, kinds[kind].Port, c)
}

// MongoDatabaseKey is the database service variable that names a MongoDB's application
// database (the official image's own name for it). It is the marker of a MongoDB created with
// one: databases from before it have no such variable, so their URLs keep naming no database
// (their applications already wrote into whatever database that URL led to).
const MongoDatabaseKey = "MONGO_INITDB_DATABASE"

// MongoDatabasePlaceholder stands for the application database in a URL template: the name is
// the (encrypted) value of the service's own MONGO_INITDB_DATABASE, which only the reveal
// endpoint decrypts, so the connection view cannot print it.
const MongoDatabasePlaceholder = "<MONGO_INITDB_DATABASE>"

// MongoReplicaSet is the replica set every MongoDB member runs (mongoMemberScript).
const MongoReplicaSet = "rs0"

// RunsAsReplicaSet reports whether db's MongoDB in env is (or will be, on its first deployment)
// a replica-set member. A legacy container from before replication (running, no member rows
// yet) is a standalone mongod until a deployment migrates it, and it rejects clients that name
// the set, so URLs written meanwhile must not. True for every other kind (nothing to name).
func RunsAsReplicaSet(ctx context.Context, os store.OrgStore, db *core.Service, envID string) (bool, error) {
	if db.Source.DatabaseKind != "mongodb" {
		return true, nil
	}
	ms, err := os.DBMembers(ctx, db.ID, envID)
	if err != nil || len(ms) > 0 {
		return err == nil, err
	}
	insts, err := os.ServiceInstances(ctx, db.ID, envID)
	if err != nil {
		return false, err
	}
	for _, in := range insts {
		if in.State == core.InstanceStarting || in.State == core.InstanceHealthy || in.State == core.InstanceDraining {
			return false, nil
		}
	}
	return true, nil
}

// InternalURL is URLAt on the database's own environment network, where every member's alias
// resolves: for MongoDB it names the replica set (see URL). Not for a gateway or an external
// address, where the members cannot be reached by name.
func InternalURL(kind, host string, port int, c Credentials) string {
	u := URLAt(kind, host, port, c)
	if kind == "mongodb" {
		u += "&replicaSet=" + MongoReplicaSet
	}
	return u
}

// URLAt is URL for an explicit host and port (the external address, or a database whose
// service port differs from the default). IPv6 hosts are bracketed.
func URLAt(kind, host string, port int, c Credentials) string {
	hp := net.JoinHostPort(host, strconv.Itoa(port))
	u := url.UserPassword(c.User, c.Password).String()
	switch kind {
	case "libsql":
		return "http://" + hp
	case "postgres":
		return "postgres://" + u + "@" + hp + "/" + url.PathEscape(c.Database) + "?sslmode=disable"
	case "mysql":
		return "mysql://" + u + "@" + hp + "/" + url.PathEscape(c.Database)
	case "redis":
		return "redis://" + u + "@" + hp + "/0"
	case "mongodb":
		// The root user authenticates against admin whatever database the URL names.
		path := "/"
		if c.Database != "" {
			path += url.PathEscape(c.Database)
		}
		return "mongodb://" + u + "@" + hp + path + "?authSource=admin"
	}
	return ""
}

// redisURLAt is URLAt("redis", ...) but at c.Database's logical database index instead of the
// fixed "/0" every other redis URL in this package uses (URLAt itself never changes: a "new"
// database's own admin connection is always index 0). Only PrefixedLinkVariables's bound-redis
// path (a different index allocated to one application; databases.LinkExisting) calls this.
func redisURLAt(host string, port int, c Credentials) string {
	hp := net.JoinHostPort(host, strconv.Itoa(port))
	u := url.UserPassword(c.User, c.Password).String()
	db := c.Database
	if db == "" {
		db = "0"
	}
	return "redis://" + u + "@" + hp + "/" + url.PathEscape(db)
}

// LinkVariables are the variables a service linked to the database receives. prefix is "" for
// an ordinary link (unchanged: only the kind's <KIND>_URL key, and libSQL's token); see
// PrefixedLinkVariables for a template's bound-existing-database link.
//
// host is on the database's own environment network, so a MongoDB URL names the replica set
// (InternalURL).
func LinkVariables(kind, prefix, host string, c Credentials) map[string]string {
	return LinkVariablesFor(kind, prefix, host, c, true)
}

// LinkVariablesFor is LinkVariables for a database that may not run as a replica set yet
// (RunsAsReplicaSet): a standalone MongoDB gets the URL without the set's name.
func LinkVariablesFor(kind, prefix, host string, c Credentials, replicaSet bool) map[string]string {
	vals := PrefixedLinkVariables(kind, prefix, host, kinds[kind].Port, c)
	if prefix == "" && ReadURLKey(kind) != "" {
		// On the database's own network the read entry is a route of its own; every other
		// address (a gateway, a bound database) only has the primary's.
		vals[ReadURLKey(kind)] = ReadURLAt(kind, host, kinds[kind].Port, c)
	}
	if kind == "mongodb" && replicaSet {
		u := InternalURL(kind, host, kinds[kind].Port, c)
		vals[kinds[kind].URLKey] = u
		if prefix != "" {
			vals[prefix+"_URL"] = u
		}
	}
	return vals
}

// PrefixedLinkVariables is LinkVariables for an explicit port (a shared preview's gateway port,
// or a bound existing database at its own port), additionally emitting, when prefix is not "",
// <PREFIX>_HOST/_PORT/_USER/_PASSWORD/_NAME/_URL (redis also _DB: the logical database index in
// c.Database) alongside the kind's ordinary key. A template's compose file reads these split
// fields instead of a baked-in literal so a bound database's current host and (for redis) its
// shared password keep reaching the application after a redeploy (ARCHITECTURE "template
// databases"); a freshly created ("new") database still gets its variables baked into compose at
// install time, unchanged, and never calls this with a non-empty prefix.
func PrefixedLinkVariables(kind, prefix, host string, port int, c Credentials) map[string]string {
	u := URLAt(kind, host, port, c)
	if kind == "redis" && prefix != "" {
		// A bound redis link's own allocated index, not every other redis URL's fixed "/0".
		u = redisURLAt(host, port, c)
	}
	vals := map[string]string{kinds[kind].URLKey: u}
	if k := ReadURLKey(kind); k != "" {
		vals[k] = u // no read route here: reads use the address this link has (LinkVariables narrows it)
	}
	if kind == "libsql" {
		vals[LibSQLTokenKey] = c.Password
	}
	if prefix == "" {
		return vals
	}
	vals[prefix+"_HOST"] = host
	vals[prefix+"_PORT"] = strconv.Itoa(port)
	vals[prefix+"_USER"] = c.User
	vals[prefix+"_PASSWORD"] = c.Password
	vals[prefix+"_NAME"] = c.Database
	vals[prefix+"_URL"] = u
	if kind == "redis" {
		vals[prefix+"_DB"] = c.Database
	}
	return vals
}

// LinkKeys are the keys LinkVariables(kind, prefix, ...) can set.
func LinkKeys(kind, prefix string) []string {
	keys := []string{kinds[kind].URLKey}
	if k := ReadURLKey(kind); k != "" {
		keys = append(keys, k)
	}
	if kind == "libsql" {
		keys = append(keys, LibSQLTokenKey)
	}
	if prefix == "" {
		return keys
	}
	keys = append(keys, prefix+"_HOST", prefix+"_PORT", prefix+"_USER", prefix+"_PASSWORD", prefix+"_NAME", prefix+"_URL")
	if kind == "redis" {
		keys = append(keys, prefix+"_DB")
	}
	return keys
}

// DumpEnv is what the agent's dump tool needs (RunBackup.db_env); never sent anywhere else.
func DumpEnv(kind string, c Credentials) map[string]string {
	switch kind {
	case "postgres":
		return map[string]string{"PGUSER": c.User, "PGPASSWORD": c.Password, "PGDATABASE": c.Database}
	case "mysql":
		return map[string]string{"MYSQL_PWD": c.RootPassword, "BERTH_DB_USER": "root", "BERTH_DB_NAME": c.Database}
	case "redis":
		return map[string]string{"REDISCLI_AUTH": c.Password}
	case "mongodb":
		return map[string]string{"BERTH_DB_USER": c.User, "BERTH_DB_PASSWORD": c.Password}
	case "libsql":
		return map[string]string{"BERTH_DB_TOKEN": c.Password}
	}
	return nil
}

// IsDatabase reports whether svc is a database service.
func IsDatabase(svc *core.Service) bool { return svc.Source.Type == core.SourceDatabase }

// Normalize forces the fields a database service must have, after core.Service.Defaults. It
// is used on create and on every update so a database never becomes public or loses its
// volume. Resources and the health timing remain configurable.
func Normalize(svc *core.Service) error {
	k, ok := kinds[svc.Source.DatabaseKind]
	if !ok {
		return fmt.Errorf("database_kind must be postgres, mysql, redis, mongodb or libsql")
	}
	ver, ok := LookupVersion(k.Name, svc.Source.DatabaseVersion)
	if !ok {
		return &FieldError{Field: "source.database_version", Message: fmt.Sprintf("%s version %s is not available; supported: %s", k.Name, svc.Source.DatabaseVersion, versionIDs(k.Name))}
	}
	if err := ValidatePoolMode(k.Name, svc.Source.DatabasePoolMode); err != nil {
		return err
	}
	size := DataVolumeSize(svc)
	if err := ValidateVolumeSize(size); err != nil {
		return &FieldError{Field: "volume_size_gb", Message: err.Error()}
	}
	src := core.Source{Type: core.SourceDatabase, DatabaseKind: k.Name, DatabaseVersion: ver.ID, Image: ver.Image, DatabasePoolMode: svc.Source.DatabasePoolMode}
	if svc.Source.DatabaseCustomImage {
		// The caller validates the reference itself (syntax, reserved names, credential).
		if svc.Source.Image == "" {
			return &FieldError{Field: "source.image", Message: "a custom database image needs source.image"}
		}
		if svc.Platform != "" {
			return &FieldError{Field: "source.image", Message: "platform databases run Berth's pinned image"}
		}
		src.Image, src.DatabaseCustomImage, src.RegistryCredentialID = svc.Source.Image, true, svc.Source.RegistryCredentialID
	}
	if k.Name == "postgres" {
		src.DatabaseDataDir = svc.Source.DatabaseDataDir // server-owned: Create sets it, PATCH keeps it
	}
	svc.Source = src
	svc.Public = false
	svc.Port = k.Port
	svc.Stateful = true
	svc.Canary = 0
	if Clustered(k.Name) {
		// Replicas counts members; the cluster strategy replaces them one at a time.
		if k.Name == "mongodb" && svc.Replicas == 2 {
			return fmt.Errorf("MongoDB requires one member or at least three voting members for rolling updates")
		}
		if svc.Replicas > ver.MaxMembers {
			if ver.MaxMembers <= 1 {
				return fmt.Errorf("%s runs as a single member (no replication)", ver.Label)
			}
			return fmt.Errorf("a %s database runs at most %d members (one primary and %d replicas)", ver.Label, ver.MaxMembers, ver.MaxMembers-1)
		}
		svc.Replicas = max(svc.Replicas, 1)
		svc.Strategy = core.StrategyRolling
	} else if k.Name == "libsql" && svc.Platform == core.PlatformD2 {
		// A project D2 database runs sqld's own primary and replicas (libsql_members.go).
		if svc.Replicas > MaxMembers {
			return fmt.Errorf("a D2 database runs at most %d members (one primary and %d replicas)", MaxMembers, MaxMembers-1)
		}
		svc.Replicas = max(svc.Replicas, 1)
		svc.Strategy = core.StrategyRecreate
		if svc.Replicas > 1 {
			svc.Strategy = core.StrategyRolling
		}
	} else {
		svc.Replicas = 1
		svc.Strategy = core.StrategyRecreate
	}
	svc.Health.Path = k.HealthPath // "" = TCP
	if svc.Health.StartTimeoutSecs < k.StartTimeout {
		svc.Health.StartTimeoutSecs = k.StartTimeout
	}
	svc.Command = memberCommand(k.Name, ver.Engine)
	svc.Volumes = []core.Volume{{Name: "data", MountPath: ver.Mount, SizeGB: size}}
	return nil
}

// Encrypter is the slice of secrets.Box that stores variables (*secrets.Box satisfies it).
type Encrypter interface {
	EncryptVariable(ctx context.Context, v *core.Variable, value []byte) error
}

// Resolver decrypts the variables a service sees (*secrets.Box satisfies it). It is used to
// read a database's credentials when a link is added later and to build backup commands.
type Resolver interface {
	Resolve(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, []string, error)
}

// Secrets is all three.
type Secrets interface {
	Encrypter
	Resolver
	KeySealer
}

// Manager provisions database services.
type Manager struct {
	Store   store.Store
	Secrets Secrets
	Now     func() time.Time
	// DefaultBackupHour opts new databases into daily backups at a UTC hour (0-23)
	// when the org has backup storage. Nil keeps them off.
	DefaultBackupHour *int
	// Push re-pushes environment config when shared preview database gateways change; nil: the
	// periodic resync picks changes up.
	Push EnvPusher
	// Isolator provisions the dedicated Postgres database/role LinkExisting creates for an
	// application bound to an existing database; nil: binding an existing postgres database
	// fails closed (ErrUnavailable) instead of ever sharing the instance's own admin credentials.
	Isolator PostgresIsolator
	// Log is used only for best-effort failures that have nowhere better to go (e.g. a failed
	// rollback of an already-provisioned isolated database); nil means slog.Default().
	Log *slog.Logger

	// sharedLocks serializes org-shared link/unlink per database (orgshare.go).
	sharedLocks keyedLocks
}

// ErrUnavailable means the panel cannot do something a bound database needs (no Isolator).
var ErrUnavailable = errors.New("unavailable")

// BuiltinBackupHour keeps new databases unscheduled until explicitly enabled.
const BuiltinBackupHour = -1

func (m *Manager) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

// ErrNotDatabase is returned when an operation needs a database service.
var ErrNotDatabase = fmt.Errorf("the service is not a database: %w", core.ErrInvalid)

// activeEnvs are the project's environments that can run services.
func activeEnvs(ctx context.Context, os store.OrgStore, projectID string) ([]core.Environment, error) {
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := envs[:0]
	for _, e := range envs {
		if e.Status != core.EnvDeleted && !e.CapabilityScope {
			out = append(out, e)
		}
	}
	return out, nil
}

// CreateOptions are the inputs of Create beyond the service itself.
type CreateOptions struct {
	LinkTo []string // service ids in the same project
	// Credentials, when set, are used for the production environment (templates generate them
	// up front so their other services can reference them).
	Credentials *Credentials
	UpdatedBy   string
	// PerEnvironmentPreviews keeps one copy of the database per preview (the mode databases had
	// before shared previews). Default: previews share one copy in the capability scope.
	PerEnvironmentPreviews bool
}

// Create stores svc (already Normalized, with ProjectID and Slug set) with its credentials in
// every active environment, its backup schedule and links, in one transaction on st (which
// may already be a transaction, e.g. a template install).
func (m *Manager) Create(ctx context.Context, st store.Store, orgID string, svc *core.Service, opt CreateOptions) error {
	if !IsDatabase(svc) {
		return ErrNotDatabase
	}
	if svc.CreatedAt.IsZero() {
		svc.CreatedAt = m.now()
	}
	svc.OrgID = orgID
	// New PostgreSQL databases get the version's PGDATA for good; a PGDATA variable never moves it.
	svc.Source.DatabaseDataDir = ""
	if v, ok := VersionOf(svc); ok && svc.Source.DatabaseKind == "postgres" && svc.Platform == "" {
		svc.Source.DatabaseDataDir = v.PGDATA
	}
	return st.Tx(ctx, func(st store.Store) error {
		os := st.Org(orgID)
		for _, id := range opt.LinkTo {
			t, err := os.Service(ctx, id)
			if err != nil {
				return err
			}
			if t.ProjectID != svc.ProjectID {
				return fmt.Errorf("link_to: service %s: %w", id, core.ErrNotFound)
			}
			if IsDatabase(t) {
				return fmt.Errorf("link_to: %s is a database; link applications to databases: %w", t.Name, core.ErrInvalid)
			}
		}
		if err := os.CreateService(ctx, svc); err != nil {
			return err
		}
		envs, err := activeEnvs(ctx, os, svc.ProjectID)
		if err != nil {
			return err
		}
		var shared *store.PreviewDatabase
		if svc.Platform == "" {
			mode := store.PreviewDatabaseShared
			if opt.PerEnvironmentPreviews {
				mode = store.PreviewDatabaseEnvironment
			}
			avoid, err := gatewayPortsInUse(ctx, st.System())
			if err != nil {
				return err
			}
			p := &store.PreviewDatabase{ServiceID: svc.ID, ProjectID: svc.ProjectID, Mode: mode, UpdatedBy: opt.UpdatedBy, UpdatedAt: m.now(), Avoid: avoid}
			if err := os.SetPreviewDatabase(ctx, p); err != nil {
				return err
			}
			if mode == store.PreviewDatabaseShared {
				shared = p
			}
		}
		// Where the database runs and has credentials; envs below are where links get values.
		hosts := envs
		var scope *core.Environment
		if shared != nil {
			if scope, err = capabilityscope.Preview(ctx, os, svc.ProjectID); err != nil {
				return err
			}
			hosts = []core.Environment{*scope}
			for _, e := range envs {
				if !prPreview(&e) {
					hosts = append(hosts, e)
				}
			}
		}
		if svc.Platform == core.PlatformD2 {
			prod, err := capabilityscope.Resolve(ctx, os, svc.ProjectID, "production")
			if err != nil {
				return err
			}
			preview, err := capabilityscope.Preview(ctx, os, svc.ProjectID)
			if err != nil {
				return err
			}
			envs = []core.Environment{*prod, *preview}
			hosts = envs
		}
		creds := map[string]Credentials{}
		for _, e := range hosts {
			c := Generate(svc.Source.DatabaseKind)
			if opt.Credentials != nil && e.Kind == core.EnvProduction {
				c = *opt.Credentials
			}
			creds[e.ID] = c
			if err := m.provision(ctx, os, &e, svc, c, opt.UpdatedBy); err != nil {
				return err
			}
		}
		hour := BuiltinBackupHour
		if m.DefaultBackupHour != nil {
			if _, err := os.BackupTarget(ctx); err == nil {
				hour = *m.DefaultBackupHour
			} else if !errors.Is(err, core.ErrNotFound) {
				return err
			}
		}
		if err := os.SetBackupSchedule(ctx, svc.ID, hour); err != nil {
			return err
		}
		for _, id := range opt.LinkTo {
			if _, err := os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: svc.ID, ServiceID: id, CreatedAt: m.now(), RedisDB: -1}); err != nil {
				return err
			}
			for _, e := range envs {
				host, err := serviceaddress.Hostname(ctx, os, st.System(), svc.ID, &e)
				if err != nil {
					return err
				}
				vals, err := m.linkVars(ctx, os, svc, &e, host, creds[e.ID])
				if err != nil {
					return err
				}
				if shared != nil && prPreview(&e) {
					vals = SharedLinkVariables(svc.Source.DatabaseKind, "", GatewayHost(svc.ID, scope.ID), shared.GatewayPort, creds[scope.ID])
				}
				if err := m.setVars(ctx, os, &e, id, vals, opt.UpdatedBy); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// linkVars are the link variables of db at host in env (LinkVariablesFor with the database's
// current replica-set state).
func (m *Manager) linkVars(ctx context.Context, os store.OrgStore, db *core.Service, env *core.Environment, host string, c Credentials) (map[string]string, error) {
	rs, err := RunsAsReplicaSet(ctx, os, db, env.ID)
	if err != nil {
		return nil, err
	}
	return LinkVariablesFor(db.Source.DatabaseKind, "", host, c, rs), nil
}

// provision stores freshly generated credentials of db in env: its variables and, for libSQL,
// the sealed signing key.
func (m *Manager) provision(ctx context.Context, os store.OrgStore, env *core.Environment, db *core.Service, c Credentials, by string) error {
	kind := db.Source.DatabaseKind
	if kind == "libsql" {
		if err := m.storeKey(ctx, os, db.ID, env.ID, c); err != nil {
			return err
		}
	}
	return m.setVars(ctx, os, env, db.ID, ServiceVariables(kind, c), by)
}

func (m *Manager) setVars(ctx context.Context, os store.OrgStore, env *core.Environment, serviceID string, vals map[string]string, by string) error {
	for k, v := range vals {
		vr := &core.Variable{ID: ids.New(ids.Variable), OrgID: os.OrgID(), ProjectID: env.ProjectID, EnvironmentID: env.ID, ServiceID: serviceID, Key: k,
			UpdatedBy: by, UpdatedAt: m.now()}
		if err := m.Secrets.EncryptVariable(ctx, vr, []byte(v)); err != nil {
			return err
		}
		if err := os.SetVariable(ctx, vr); err != nil {
			return err
		}
	}
	return nil
}

func hasVar(vars []core.Variable, serviceID, key string) bool {
	for _, v := range vars {
		if v.ServiceID == serviceID && v.Key == key {
			return true
		}
	}
	return false
}

// ensureCredentials provisions the database in env if it has no credentials there yet and
// returns them.
func (m *Manager) ensureCredentials(ctx context.Context, os store.OrgStore, db *core.Service, env *core.Environment) (Credentials, error) {
	if db.Platform == core.PlatformD2 {
		var err error
		env, err = capabilityscope.Resolve(ctx, os, db.ProjectID, env.ID)
		if err != nil {
			return Credentials{}, err
		}
	}
	vars, err := os.Variables(ctx, env.ID)
	if err != nil {
		return Credentials{}, err
	}
	kind := db.Source.DatabaseKind
	if !hasVar(vars, db.ID, credentialKey(kind)) {
		c := Generate(kind)
		return c, m.provision(ctx, os, env, db, c, "")
	}
	if kind == "libsql" {
		if err := m.repairLibSQL(ctx, os, db, env, vars); err != nil {
			return Credentials{}, err
		}
	}
	if kind == "mongodb" && !hasVar(vars, db.ID, MongoReplicaKey) {
		// A MongoDB created before replica sets.
		if err := m.setVars(ctx, os, env, db.ID, map[string]string{MongoReplicaKey: Password(64)}, ""); err != nil {
			return Credentials{}, err
		}
	}
	resolved, _, err := m.Secrets.Resolve(ctx, os, env.ID, db.ID)
	if err != nil {
		return Credentials{}, err
	}
	c, ok := CredentialsFromEnv(kind, resolved)
	c = c.serviceScoped(kind, vars, db.ID)
	if !ok {
		return Credentials{}, fmt.Errorf("the credentials of database %s are incomplete in %s: %w", db.Name, env.Name, core.ErrInvalid)
	}
	return c, nil
}

// Link links serviceID to the database and sets the URL variable in every active environment.
// An application of another project of the org links to an org-shared database only (orgshare.go).
func (m *Manager) Link(ctx context.Context, orgID, databaseID, serviceID, by string) error {
	os := m.Store.Org(orgID)
	db, err := os.Service(ctx, databaseID)
	if err != nil {
		return err
	}
	if !IsDatabase(db) {
		return ErrNotDatabase
	}
	t, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	if t.ProjectID != db.ProjectID {
		return m.linkShared(ctx, orgID, db, t, by)
	}
	err = m.Store.Tx(ctx, func(st store.Store) error {
		return m.LinkIn(ctx, st, orgID, databaseID, serviceID, by)
	})
	if err == nil {
		m.pushDatabase(ctx, orgID, databaseID)
	}
	return err
}

// pushDatabase re-pushes the previews' gateway entries after a shared database's links changed
// (a database without links has no gateway).
func (m *Manager) pushDatabase(ctx context.Context, orgID, databaseID string) {
	os := m.Store.Org(orgID)
	db, err := os.Service(ctx, databaseID)
	if err != nil {
		return
	}
	if _, shared, err := SharedPreview(ctx, os, db); err == nil && shared {
		m.PushPreviews(ctx, orgID, db.ProjectID)
	}
	m.pushConsumers(ctx, orgID, db)
}

// LinkIn is Link on st, which may already be a transaction the caller commits with its own writes.
func (m *Manager) LinkIn(ctx context.Context, st store.Store, orgID, databaseID, serviceID, by string) error {
	os := st.Org(orgID)
	db, err := os.Service(ctx, databaseID)
	if err != nil {
		return err
	}
	if !IsDatabase(db) {
		return ErrNotDatabase
	}
	t, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	if t.ProjectID != db.ProjectID {
		return fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
	}
	if IsDatabase(t) {
		return fmt.Errorf("%s is a database; link applications to databases: %w", t.Name, core.ErrInvalid)
	}
	if err := checkLinkConflict(ctx, os, t, db, false); err != nil {
		return err
	}
	if _, err := os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: db.ID, ServiceID: t.ID, CreatedAt: m.now(), RedisDB: -1}); err != nil {
		return err
	}
	envs, err := activeEnvs(ctx, os, db.ProjectID)
	if err != nil {
		return err
	}
	for _, e := range envs {
		vals, err := m.linkValues(ctx, os, st.System(), db, &e)
		if err != nil {
			return err
		}
		if err := m.setVars(ctx, os, &e, t.ID, vals, by); err != nil {
			return err
		}
	}
	return nil
}

// Unlink removes the link. Within a project the URL variable is left in place (the user may rely
// on it) and can be deleted like any variable; an org-shared link's variables are removed with
// it (unlinkShared), since their gateway address goes away.
func (m *Manager) Unlink(ctx context.Context, orgID, databaseID, serviceID string) error {
	os := m.Store.Org(orgID)
	db, err := os.Service(ctx, databaseID)
	if err != nil {
		return err
	}
	if !IsDatabase(db) {
		return ErrNotDatabase
	}
	target, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	if db.OwnerServiceID == serviceID || db.Platform == core.PlatformD2 && target.Source.Type == core.SourceWorker {
		return core.ErrConflict
	}
	if target.ProjectID != db.ProjectID {
		err := m.unlinkShared(ctx, os, db, target)
		if !errors.Is(err, core.ErrNotFound) {
			m.pushDatabase(ctx, orgID, databaseID)
		}
		return err
	}
	if err := os.DeleteServiceLink(ctx, databaseID, serviceID); err != nil {
		return err
	}
	m.pushDatabase(ctx, orgID, databaseID)
	return nil
}

// ServiceDeleting removes, when db is a database being deleted, the link variables it gave its
// linked services in every environment (their values name a host that no longer exists). A key
// another remaining database linked to the same service also sets (two databases of one kind)
// is kept. The linked services keep running with the old values until their next deployment.
// When the deleted service is instead an application with a template-bound isolated link (its
// own dedicated Postgres database/role in a database it never owned), that isolated
// database/role is dropped here too (unbindApp); the bound database itself is never touched.
// Wire it as deploy.Hooks.ServiceDeleting. It returns "<service>/<environment>/<key>" for each
// variable removed, never a value.
func (m *Manager) ServiceDeleting(ctx context.Context, os store.OrgStore, db *core.Service) ([]string, error) {
	if !IsDatabase(db) {
		shared, serr := m.unbindShared(ctx, os, db)
		own, err := m.unbindApp(ctx, os, db)
		return append(shared, own...), errors.Join(serr, err)
	}
	// Other projects' consumers lose it even when its own project is being deleted.
	consumers, cerr := m.dropConsumers(ctx, os, db)
	if cerr != nil {
		m.log().Warn("drop org-shared database consumers", "service", db.ID, "err", cerr)
	}
	// The service is marked deleting: the previews lose its gateway now, not at the next sync.
	if _, shared, err := SharedPreview(ctx, os, db); err == nil && shared {
		m.PushPreviews(ctx, os.OrgID(), db.ProjectID)
	}
	if p, err := os.Project(ctx, db.ProjectID); err != nil || p.Deleting {
		return consumers, err // the whole project goes: nothing else to keep consistent
	}
	links, err := os.ServiceLinks(ctx, db.ID)
	if err != nil || len(links) == 0 {
		return consumers, err
	}
	// Keys still owned by another database linked to the same service.
	svcs, err := os.Services(ctx, db.ProjectID)
	if err != nil {
		return nil, err
	}
	keep := map[string]map[string]bool{} // service -> key
	for i := range svcs {
		other := &svcs[i]
		if other.ID == db.ID || other.Deleting || !IsDatabase(other) {
			continue
		}
		ol, err := os.ServiceLinks(ctx, other.ID)
		if err != nil {
			return nil, err
		}
		for _, l := range ol {
			for _, k := range LinkKeys(other.Source.DatabaseKind, l.EnvPrefix) {
				if keep[l.ServiceID] == nil {
					keep[l.ServiceID] = map[string]bool{}
				}
				keep[l.ServiceID][k] = true
			}
		}
	}
	// keysFor is per linked service: a prefixed template bind also removes its split fields.
	keysFor := map[string][]string{}
	for _, l := range links {
		keysFor[l.ServiceID] = LinkKeys(db.Source.DatabaseKind, l.EnvPrefix)
	}
	envs, err := os.Environments(ctx, db.ProjectID)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, e := range envs {
		vars, err := os.Variables(ctx, e.ID)
		if err != nil {
			return removed, err
		}
		for _, v := range vars {
			keys, ok := keysFor[v.ServiceID]
			if !ok || !slices.Contains(keys, v.Key) || keep[v.ServiceID][v.Key] {
				continue
			}
			if err := os.DeleteVariable(ctx, v.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
				errs = append(errs, err)
				continue
			}
			removed = append(removed, v.ServiceID+"/"+e.ID+"/"+v.Key)
		}
	}
	for _, l := range links {
		if err := os.DeleteServiceLink(ctx, db.ID, l.ServiceID); err != nil && !errors.Is(err, core.ErrNotFound) {
			errs = append(errs, err)
		}
	}
	removed = append(removed, consumers...)
	sort.Strings(removed)
	return removed, errors.Join(errs...)
}

// unbindApp drops the isolated Postgres database/role a template install created for svc (an
// application, never a database itself) when it bound an existing database. It never touches
// the bound database otherwise: a plain ordinary link, or a redis allocation, leaves nothing to
// drop here (the link row itself goes with svc's own rows, like any other cascade). An error is
// a warning only (deleting svc is never blocked by it; the caller already required an explicit
// confirmation before tearing svc down with a dedicated database/role: api.deleteService).
func (m *Manager) unbindApp(ctx context.Context, os store.OrgStore, svc *core.Service) ([]string, error) {
	if p, err := os.Project(ctx, svc.ProjectID); err != nil || p.Deleting {
		return nil, err
	}
	svcs, err := os.Services(ctx, svc.ProjectID)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for i := range svcs {
		db := &svcs[i]
		if !IsDatabase(db) || db.Source.DatabaseKind != "postgres" {
			continue
		}
		links, err := os.ServiceLinks(ctx, db.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, l := range links {
			if l.ServiceID != svc.ID || l.IsolatedDB == "" {
				continue
			}
			if m.Isolator == nil {
				errs = append(errs, fmt.Errorf("%s: cannot drop isolated database %s: %w", db.Name, l.IsolatedDB, ErrUnavailable))
				continue
			}
			envs, err := activeEnvs(ctx, os, db.ProjectID)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			for _, e := range envs {
				if err := m.Isolator.Deprovision(ctx, db, e.ID, l.IsolatedDB); err != nil {
					errs = append(errs, fmt.Errorf("%s/%s: drop isolated database %s: %w", db.Name, e.Name, l.IsolatedDB, err))
					continue
				}
				removed = append(removed, db.ID+"/"+e.ID+"/isolated:"+l.IsolatedDB)
			}
		}
	}
	sort.Strings(removed)
	return removed, errors.Join(errs...)
}

// HasIsolatedLinks reports whether svc has a template-bound link with a dedicated (isolated)
// database/role created for it, so deleting svc also drops that database/role. Callers (e.g.
// api.deleteService) use it to require an explicit confirmation first.
func (m *Manager) HasIsolatedLinks(ctx context.Context, os store.OrgStore, projectID, serviceID string) (bool, error) {
	shared, err := os.ProjectSharedLinks(ctx, projectID)
	if err != nil {
		return false, err
	}
	for _, l := range shared {
		if l.ServiceID == serviceID && l.IsolatedDB != "" {
			return true, nil
		}
	}
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return false, err
	}
	for i := range svcs {
		if !IsDatabase(&svcs[i]) {
			continue
		}
		links, err := os.ServiceLinks(ctx, svcs[i].ID)
		if err != nil {
			return false, err
		}
		for _, l := range links {
			if l.ServiceID == serviceID && l.IsolatedDB != "" {
				return true, nil
			}
		}
	}
	return false, nil
}

// PrepareDeploy runs before a deployment resolves its variables. A database deployed in an
// environment for the first time (e.g. a new preview) gets fresh credentials there; a service
// linked to databases gets their URL variables in that environment if it lacks them.
func (m *Manager) PrepareDeploy(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) error {
	if IsDatabase(svc) {
		if svc.Platform == core.PlatformD2 && prPreview(env) {
			return core.ErrConflict
		}
		if _, shared, err := SharedPreview(ctx, os, svc); err != nil {
			return err
		} else if shared && prPreview(env) {
			return fmt.Errorf("%s is shared by the project's previews and runs in its preview resource scope, not in a pull request: %w", svc.Name, core.ErrConflict)
		}
		_, err := m.ensureCredentials(ctx, os, svc, env)
		return err
	}
	if err := m.restoreShared(ctx, os, svc, env); err != nil {
		return err
	}
	svcs, err := os.Services(ctx, svc.ProjectID)
	if err != nil {
		return err
	}
	var vars []core.Variable
	for i := range svcs {
		db := &svcs[i]
		if !IsDatabase(db) {
			continue
		}
		links, err := os.ServiceLinks(ctx, db.ID)
		if err != nil {
			return err
		}
		var link *store.ServiceLink
		for i := range links {
			if links[i].ServiceID == svc.ID {
				link = &links[i]
				break
			}
		}
		if link == nil {
			continue
		}
		bound := link.EnvPrefix != ""
		_, shared, err := SharedPreview(ctx, os, db)
		if err != nil {
			return err
		}
		if shared && prPreview(env) {
			scope, err := capabilityscope.Preview(ctx, os, db.ProjectID)
			if err != nil {
				return err
			}
			if _, err := m.ensureDeployment(ctx, os, db, scope); err != nil {
				return err
			}
		}
		if db.Platform == core.PlatformD2 {
			scope, err := capabilityscope.Resolve(ctx, os, db.ProjectID, env.ID)
			if err != nil {
				return err
			}
			ds, err := os.Deployments(ctx, db.ID, scope.ID, 1)
			if err != nil {
				return err
			}
			live, liveErr := os.LiveDeployment(ctx, db.ID, scope.ID)
			if liveErr != nil && !errors.Is(liveErr, core.ErrNotFound) {
				return liveErr
			}
			if live == nil && (len(ds) == 0 || ds[0].Status.Terminal()) {
				if err := os.CreateDeployment(ctx, &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: db.ID, EnvironmentID: scope.ID, Trigger: "manual", Status: core.DeployQueued, CreatedAt: m.now()}); err != nil {
					return err
				}
			}
		}
		if vars == nil {
			if vars, err = os.Variables(ctx, env.ID); err != nil {
				return err
			}
		}
		kind := db.Source.DatabaseKind
		var missing []string
		for _, key := range LinkKeys(kind, link.EnvPrefix) {
			if db.Platform == core.PlatformD2 || bound || !hasVar(vars, svc.ID, key) {
				missing = append(missing, key)
			}
		}
		if len(missing) == 0 {
			continue
		}
		if bound {
			// A template-bound link: always recompute (like D2), so the current host (it can
			// move) and, for redis, the instance's current shared password keep reaching the
			// application. Postgres keeps its isolated role's own stable password.
			all, err := m.boundLinkValues(ctx, os, m.Store.System(), db, env, link, svc.ID)
			if err != nil {
				return err
			}
			vals := map[string]string{}
			for _, key := range missing {
				vals[key] = all[key]
			}
			if err := m.setVars(ctx, os, env, svc.ID, vals, ""); err != nil {
				return err
			}
			continue
		}
		if db.Platform != core.PlatformD2 {
			all, err := m.linkValues(ctx, os, m.Store.System(), db, env)
			if err != nil {
				return err
			}
			vals := map[string]string{}
			for _, key := range missing {
				vals[key] = all[key]
			}
			if err := m.setVars(ctx, os, env, svc.ID, vals, ""); err != nil {
				return err
			}
			continue
		}
		c, err := m.ensureCredentials(ctx, os, db, env)
		if err != nil {
			return err
		}
		host, err := serviceaddress.Hostname(ctx, os, m.Store.System(), db.ID, env)
		if err != nil {
			return err
		}
		if db.Platform == core.PlatformD2 && env.Kind == core.EnvPreview {
			host = "berth-d2-gateway.invalid"
		}
		all, err := m.linkVars(ctx, os, db, env, host, c)
		if err != nil {
			return err
		}
		if host == "berth-d2-gateway.invalid" {
			all["LIBSQL_URL"] = "http://berth-d2-gateway.invalid/v1/d2"
		}
		vals := map[string]string{}
		for _, key := range missing {
			vals[key] = all[key]
		}
		if err := m.setVars(ctx, os, env, svc.ID, vals, ""); err != nil {
			return err
		}
	}
	return nil
}

// boundLinkValues recomputes the variables a template-bound link gives serviceID for db in env:
// the current host always wins (it can move, or point at the preview gateway); postgres keeps
// its isolated role's own stable password, read back from serviceID's existing variables (never
// regenerated here: LinkExisting is the only place that creates it); redis always re-reads the
// instance's own current shared password (its rotation is the database's, unlike a dedicated
// Postgres role that is this application's alone) at its allocated index.
func (m *Manager) boundLinkValues(ctx context.Context, os store.OrgStore, sys store.SystemStore, db *core.Service, env *core.Environment, link *store.ServiceLink, serviceID string) (map[string]string, error) {
	kind := db.Source.DatabaseKind
	p, shared, err := SharedPreview(ctx, os, db)
	if err != nil {
		return nil, err
	}
	var host string
	var port int
	var base Credentials
	if shared && prPreview(env) {
		scope, err := capabilityscope.Preview(ctx, os, db.ProjectID)
		if err != nil {
			return nil, err
		}
		if base, err = m.ensureCredentials(ctx, os, db, scope); err != nil {
			return nil, err
		}
		if p == nil {
			return nil, errors.New("shared preview database has no gateway port")
		}
		host, port = GatewayHost(db.ID, scope.ID), p.GatewayPort
	} else {
		if base, err = m.ensureCredentials(ctx, os, db, env); err != nil {
			return nil, err
		}
		if host, err = serviceaddress.Hostname(ctx, os, sys, db.ID, env); err != nil {
			return nil, err
		}
		port = kinds[kind].Port
	}
	c := base
	switch kind {
	case "postgres":
		resolved, _, err := m.Secrets.Resolve(ctx, os, env.ID, serviceID)
		if err != nil {
			return nil, err
		}
		if u := resolved[link.EnvPrefix+"_USER"]; u != "" {
			c = Credentials{User: u, Password: resolved[link.EnvPrefix+"_PASSWORD"], Database: resolved[link.EnvPrefix+"_NAME"]}
		} else {
			// Defensive only: LinkExisting always sets these in every active environment.
			c = Credentials{User: link.IsolatedDB, Database: link.IsolatedDB}
		}
	case "redis":
		c = Credentials{User: base.User, Password: base.Password, Database: strconv.Itoa(link.RedisDB)}
	}
	return PrefixedLinkVariables(kind, link.EnvPrefix, host, port, c), nil
}

// BackupCredentials returns the dump tool environment for the database in env.
func (m *Manager) BackupCredentials(ctx context.Context, os store.OrgStore, db *core.Service, envID string) (map[string]string, error) {
	if !IsDatabase(db) {
		return nil, ErrNotDatabase
	}
	resolved, _, err := m.Secrets.Resolve(ctx, os, envID, db.ID)
	if err != nil {
		return nil, err
	}
	c, ok := CredentialsFromEnv(db.Source.DatabaseKind, resolved)
	if !ok {
		return nil, errors.New("the database has no credentials in this environment")
	}
	if db.Source.DatabaseKind == "libsql" {
		return m.libsqlBackupEnv(ctx, os, db, envID, c)
	}
	return DumpEnv(db.Source.DatabaseKind, c), nil
}

// RestoreCredentials returns the restore client environment for the database in env.
// For libSQL it mints a short-lived "rw" JWT (unlike BackupCredentials which stays strictly "ro");
// for all other engines it delegates to BackupCredentials.
func (m *Manager) RestoreCredentials(ctx context.Context, os store.OrgStore, db *core.Service, envID string) (map[string]string, error) {
	if !IsDatabase(db) {
		return nil, ErrNotDatabase
	}
	if db.Source.DatabaseKind != "libsql" {
		return m.BackupCredentials(ctx, os, db, envID)
	}
	resolved, _, err := m.Secrets.Resolve(ctx, os, envID, db.ID)
	if err != nil {
		return nil, err
	}
	c, ok := CredentialsFromEnv(db.Source.DatabaseKind, resolved)
	if !ok {
		return nil, errors.New("the database has no credentials in this environment")
	}
	return m.libsqlRestoreEnv(ctx, os, db, envID, c)
}

// RestoreHint is the documented manual restore command per kind (restore is not automated).
func RestoreHint(kind string) string {
	switch kind {
	case "postgres":
		return "gunzip -c backup.sql.gz | docker exec -i -e PGPASSWORD <container> psql -U app -d app"
	case "mysql":
		return "gunzip -c backup.sql.gz | docker exec -i -e MYSQL_PWD <container> mysql -u root"
	case "redis":
		return "stop the service, gunzip the .rdb.gz into the data volume as dump.rdb (with appendonly off for the first start), then start it"
	case "mongodb":
		return "gunzip backup.archive.gz; docker cp backup.archive <container>:/tmp/; docker exec -it <container> mongorestore --archive=/tmp/backup.archive --drop -u root --authenticationDatabase admin (prompts for the password)"
	case "libsql":
		return `into an empty database: gunzip -c backup.sql.gz | jq -Rs '{requests: [{type: "sequence", sql: .}, {type: "close"}]}' | curl -fsS -H "Authorization: Bearer $LIBSQL_AUTH_TOKEN" --data-binary @- "$LIBSQL_URL/v2/pipeline"`
	}
	return ""
}

// PasswordPlaceholder stands for the password in URLTemplate; clients show it localized.
const PasswordPlaceholder = "<password>"

// Connection is how a client reaches the database, without the password: the user and
// database Berth generated (a user who changed POSTGRES_USER etc. sees the default here) and
// the variable of the database service that holds the password.
type Connection struct {
	User             string
	Database         string
	PasswordVariable string
}

// ConnectionOf returns the connection details of kind.
func ConnectionOf(kind string) Connection {
	switch kind {
	case "postgres":
		return Connection{User: dbUser, Database: dbName, PasswordVariable: "POSTGRES_PASSWORD"}
	case "mysql":
		return Connection{User: dbUser, Database: dbName, PasswordVariable: "MYSQL_PASSWORD"}
	case "redis":
		return Connection{User: "default", Database: "0", PasswordVariable: "REDIS_PASSWORD"}
	case "mongodb":
		return Connection{User: "root", Database: "admin", PasswordVariable: "MONGO_INITDB_ROOT_PASSWORD"}
	case "libsql":
		// No user or database: the token is the credential.
		return Connection{PasswordVariable: LibSQLTokenKey}
	}
	return Connection{}
}

// URLTemplate is URL for host:port with PasswordPlaceholder instead of the password, so it can
// be shown (rule 3: the API never decrypts a variable). libSQL's URL has no credentials at all.
func URLTemplate(kind, host string, port int) string { return URLTemplateIn(kind, host, port, "") }

// URLTemplateIn is URLTemplate for a MongoDB with an application database (database, from
// MongoDatabaseKey's marker): the URL names it. "" keeps the URL of every other database.
func URLTemplateIn(kind, host string, port int, database string) string {
	c := ConnectionOf(kind)
	hp := net.JoinHostPort(host, strconv.Itoa(port))
	u := url.User(c.User).String() + ":" + PasswordPlaceholder
	switch kind {
	case "libsql":
		return "http://" + hp
	case "postgres":
		return "postgres://" + u + "@" + hp + "/" + url.PathEscape(c.Database) + "?sslmode=disable"
	case "mysql":
		return "mysql://" + u + "@" + hp + "/" + url.PathEscape(c.Database)
	case "redis":
		return "redis://" + u + "@" + hp + "/0"
	case "mongodb":
		path := "/"
		if database == MongoDatabasePlaceholder {
			path += database
		} else if database != "" {
			path += url.PathEscape(database)
		}
		return "mongodb://" + u + "@" + hp + path + "?authSource=admin"
	}
	return ""
}

// ValidKind reports whether name is supported; used for friendly API errors.
func ValidKind(name string) bool { _, ok := kinds[strings.ToLower(name)]; return ok }
