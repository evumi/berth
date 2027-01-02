// Package dbimport applies a database dump to a managed database container (RunImport). The
// dump arrives from the panel over FetchImport and goes, decompressed, to the stdin of the
// database container's own client (psql, pg_restore, mysql, mongorestore), so the client
// version always matches the server and nothing is installed on the node. The client runs
// through the Docker exec API with an argv slice; credentials go in through the exec
// environment (or a 0600 file copied into the container for mongorestore), never argv.
//
// Engines plug in through Importer; Register adds one.
package dbimport

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/dbdump"
)

// MaxDuration bounds one import (also inside the container, through timeout(1)).
const MaxDuration = 6 * time.Hour

// identRe matches database, schema and user names the panel may send. It excludes '=', ':'
// and '/', so a name can never turn into a libpq connection string or URI.
var identRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}$`)

// Plan is what runs in the container.
type Plan struct {
	Argv []string
	Env  map[string]string // exec environment (secrets go here)
	// File, when set, is copied to Path (0600) before the client starts and removed after.
	File []byte
	Path string
	// Prefix is written to stdin before the dump; Suffix only after every byte of the dump
	// arrived and its checksum matched, so a cut stream never commits (Postgres plain SQL).
	Prefix, Suffix []byte
	// Secrets are redacted from the client's output and errors.
	Secrets []string
}

// Importer builds the client command of one database kind.
type Importer interface {
	Plan(req *agentpb.RunImport) (*Plan, error)
}

var (
	mu        sync.RWMutex
	importers = map[string]Importer{"postgres": Postgres{}, "mysql": MySQL{}, "mongodb": Mongo{}}
)

// Register adds or replaces the importer of a kind (extension point for more engines).
func Register(kind string, im Importer) {
	mu.Lock()
	defer mu.Unlock()
	importers[kind] = im
}

// Lookup returns the importer of a kind.
func Lookup(kind string) (Importer, bool) {
	mu.RLock()
	defer mu.RUnlock()
	im, ok := importers[kind]
	return im, ok
}

// BuildPlan validates req and returns its plan with the in-container timeout applied.
func BuildPlan(req *agentpb.RunImport) (*Plan, error) {
	f := dbdump.Format(req.GetFormat())
	if !dbdump.Importable(req.GetKind(), f) {
		return nil, fmt.Errorf("a %s database cannot import %q dumps", req.GetKind(), req.GetFormat())
	}
	switch dbdump.Compression(req.GetCompression()) {
	case dbdump.None, dbdump.Gzip, dbdump.Zstd, "":
	default:
		return nil, fmt.Errorf("unsupported compression %q", req.GetCompression())
	}
	im, ok := Lookup(req.GetKind())
	if !ok {
		return nil, fmt.Errorf("unsupported database kind %q", req.GetKind())
	}
	p, err := im.Plan(req)
	if err != nil {
		return nil, err
	}
	for _, v := range req.GetDbEnv() {
		if v != "" {
			p.Secrets = append(p.Secrets, v)
		}
	}
	secs := int(req.GetTimeoutSeconds())
	if secs <= 0 || secs > int(MaxDuration.Seconds()) {
		secs = int(MaxDuration.Seconds())
	}
	// timeout(1) bounds the client even if the agent goes away (Docker does not end exec
	// processes on disconnect); busybox and coreutils both take this form.
	p.Argv = append([]string{"timeout", "-s", "KILL", strconv.Itoa(secs)}, p.Argv...)
	return p, nil
}

// Postgres: plain SQL through psql in one transaction, custom and tar archives through
// pg_restore --single-transaction.
type Postgres struct{}

func (Postgres) Plan(req *agentpb.RunImport) (*Plan, error) {
	env, o := req.GetDbEnv(), req.GetOptions()
	db := o.GetDatabase()
	if db == "" {
		db = env["PGDATABASE"]
	}
	if !identRe.MatchString(db) {
		return nil, errors.New("postgres import: invalid database name")
	}
	p := &Plan{Env: map[string]string{}}
	for _, k := range []string{"PGUSER", "PGPASSWORD"} {
		if v := env[k]; v != "" {
			p.Env[k] = v
		}
	}
	p.Env["PGDATABASE"] = db
	switch dbdump.Format(req.GetFormat()) {
	case dbdump.PGPlain:
		if o.GetClean() || o.GetNoOwner() || o.GetNoPrivileges() || o.GetSchema() != "" {
			return nil, errors.New("postgres import: clean, no-owner, no-privileges and schema apply to custom and tar archives only")
		}
		p.Argv = []string{"psql", "--no-password", "--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--dbname=" + db}
		// The transaction is ours rather than --single-transaction: psql commits that one at
		// end of input, and a stream cut short also ends the input.
		p.Prefix = []byte("BEGIN;\n")
		p.Suffix = []byte("\nCOMMIT;\n")
	case dbdump.PGCustom, dbdump.PGTar:
		format := "custom"
		if dbdump.Format(req.GetFormat()) == dbdump.PGTar {
			format = "tar"
		}
		// No file argument: pg_restore reads the archive from stdin.
		p.Argv = []string{"pg_restore", "--no-password", "--single-transaction", "--exit-on-error", "--verbose", "--format=" + format, "--dbname=" + db}
		if o.GetClean() {
			p.Argv = append(p.Argv, "--clean", "--if-exists")
		}
		if o.GetNoOwner() {
			p.Argv = append(p.Argv, "--no-owner")
		}
		if o.GetNoPrivileges() {
			p.Argv = append(p.Argv, "--no-privileges")
		}
		if s := o.GetSchema(); s != "" {
			if !identRe.MatchString(s) {
				return nil, errors.New("postgres import: invalid schema name")
			}
			p.Argv = append(p.Argv, "--schema="+s)
		}
	default:
		return nil, fmt.Errorf("postgres import: unsupported format %q", req.GetFormat())
	}
	return p, nil
}

// MySQL (and MariaDB images that ship the mysql client): the dump goes to mysql's stdin.
// Statements autocommit; a failed import can leave part of the dump applied, which is why the
// panel offers a backup first.
type MySQL struct{}

func (MySQL) Plan(req *agentpb.RunImport) (*Plan, error) {
	env, o := req.GetDbEnv(), req.GetOptions()
	if o.GetClean() || o.GetNoOwner() || o.GetNoPrivileges() || o.GetSchema() != "" {
		return nil, errors.New("mysql import: only the target database and foreign key checks can be set")
	}
	user, db := env["BERTH_DB_USER"], o.GetDatabase()
	if user == "" {
		user = "root"
	}
	if db == "" {
		db = env["BERTH_DB_NAME"]
	}
	if !identRe.MatchString(user) || !identRe.MatchString(db) {
		return nil, errors.New("mysql import: invalid user or database name")
	}
	p := &Plan{Env: map[string]string{"MYSQL_PWD": env["MYSQL_PWD"]}}
	p.Argv = []string{"mysql", "--user=" + user, "--default-character-set=utf8mb4", "--show-warnings"}
	if o.GetDisableForeignKeys() {
		p.Argv = append(p.Argv, "--init-command=SET FOREIGN_KEY_CHECKS=0")
	}
	p.Argv = append(p.Argv, "--", db)
	return p, nil
}

// Mongo restores a mongodump --archive stream with mongorestore. The password goes in a
// config file (mongorestore has no environment variable for it).
type Mongo struct{}

func (Mongo) Plan(req *agentpb.RunImport) (*Plan, error) {
	env, o := req.GetDbEnv(), req.GetOptions()
	if o.GetNoOwner() || o.GetNoPrivileges() || o.GetSchema() != "" || o.GetDatabase() != "" || o.GetDisableForeignKeys() {
		return nil, errors.New("mongodb import: only clean (--drop) can be set")
	}
	user := env["BERTH_DB_USER"]
	if user == "" {
		user = "root"
	}
	if !identRe.MatchString(user) {
		return nil, errors.New("mongodb import: invalid user name")
	}
	suffix := make([]byte, 8)
	_, _ = rand.Read(suffix)
	p := &Plan{Env: map[string]string{}, Path: "/tmp/berth-import-" + hex.EncodeToString(suffix) + ".yaml"}
	pw := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(env["BERTH_DB_PASSWORD"])
	p.File = []byte("password: \"" + pw + "\"\n")
	p.Argv = []string{"mongorestore", "--archive", "--authenticationDatabase=admin", "--username=" + user, "--config=" + p.Path}
	if o.GetClean() {
		// --drop would also replace this database's logins with those of the dump, and the password
		// the panel holds would stop working.
		p.Argv = append(p.Argv, "--drop", "--nsExclude=admin.system.*")
	}
	return p, nil
}
