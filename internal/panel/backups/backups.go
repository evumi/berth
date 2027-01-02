// Package backups runs database backups: a per-org S3-compatible target (secret key sealed
// with the org DEK, write-only), schedules per database service (schedule.go), on-demand runs,
// and retention. The dump itself happens on the node that hosts the database instance (RunBackup,
// see internal/agent/backup); the panel only decrypts the credentials it sends over mTLS.
//
// Restore is manual; databases.RestoreHint documents the command per kind.
package backups

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// DefaultRetentionDays applies when the target sets none.
const DefaultRetentionDays = 14

// Agents sends commands to nodes (agentsrv.Registry).
type Agents interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

// ServiceLifecycle coordinates container quiescing and Blue-Green volume generation swaps
// with the deployment orchestrator.
type ServiceLifecycle interface {
	HoldQuiesce(ctx context.Context, orgID, serviceID, envID, reason string) (resume func(context.Context) error, err error)
	SwapVolumeGeneration(ctx context.Context, orgID, serviceID, envID string, newGen int, targetNodeID, by string) error
}

// ObjectStore is what retention needs from S3 (minio.Client in production).
type ObjectStore interface {
	List(ctx context.Context, bucket, prefix string) ([]Object, error)
	Remove(ctx context.Context, bucket, key string) error
}

// ShallowLister is optionally implemented by ObjectStore backends to list only direct
// children of prefix (Recursive: false), letting retain() skip scanning pitr/wal/ subtrees.
type ShallowLister interface {
	ListShallow(ctx context.Context, bucket, prefix string) ([]Object, error)
}

// Object is one stored backup.
type Object struct {
	Key          string
	LastModified time.Time
	Size         int64
}

// Config tunes the manager.
type Config struct {
	// AllowHTTP accepts http:// endpoints (development; credentials would cross the network
	// in clear text otherwise).
	AllowHTTP bool
	// AllowPrivate lets the endpoint resolve to loopback, private, mesh or panel-local
	// addresses (development, e.g. a MinIO next to the panel).
	AllowPrivate bool
	// LookupIP resolves endpoint hosts at save time (tests fake it). Default: the system
	// resolver.
	LookupIP func(ctx context.Context, host string) ([]netip.Addr, error)
	// LocalAddrs are the panel host's own addresses (tests fake it). Default: the interface
	// addresses.
	LocalAddrs func() []netip.Addr
	// Timeout of one backup (default 6 h).
	Timeout time.Duration
	Now     func() time.Time
	Log     *slog.Logger
	// S3 builds the retention client (tests fake it). Default: minio-go.
	S3 func(t *store.BackupTarget, secret string) (ObjectStore, error)

	// Point-in-time recovery (pitr.go).
	//
	// PitrMaxWindowDays caps a database's recoverable window (default 30).
	PitrMaxWindowDays int
	// PitrBaseEvery is the interval of base backups (default 24 h); PitrLagAlert how far the
	// archive may lag before it notifies (default 15 min); PitrPoll how often a restore looks
	// at its database (default 5 s).
	PitrBaseEvery time.Duration
	PitrLagAlert  time.Duration
	PitrPoll      time.Duration
	// VolumeName is the engine volume of a service's named volume (deploy.DockerVolumeName); a
	// restore builds the new database's volume under that name.
	VolumeName func(orgID, serviceID, envID, name string) string
	// VolumeNameGen returns the engine volume name for a given Blue-Green generation.
	VolumeNameGen func(orgID, serviceID, envID, name string, gen int) string
	// Lifecycle coordinates quiesced volume backups and Blue-Green volume generation swaps.
	Lifecycle ServiceLifecycle
	// Kick wakes the deployment orchestrator after a deployment was queued.
	Kick func()
	// Quota checks a new service against the organization's limits (nil: no check).
	Quota func(ctx context.Context, orgID string, svc *core.Service) error
	// DownloadMaxBytes caps panel-streamed decrypted downloads (default 4 GiB).
	DownloadMaxBytes int64
	// DownloadConcurrency caps simultaneous panel-streamed decrypted downloads (default 4).
	DownloadConcurrency int
}

// Manager runs and schedules backups.
type Manager struct {
	cfg    Config
	store  store.Store
	box    notify.Box
	dbs    *databases.Manager
	agents Agents
	notify func(notify.Event)

	mu             sync.Mutex
	running        map[string]bool // service|env
	pitrRetained   map[string]time.Time
	downloadTokens map[string]downloadToken
	downloadSem    chan struct{}
	wg             sync.WaitGroup
}

// New builds a manager. onFailure may be nil.
func New(cfg Config, st store.Store, box notify.Box, dbs *databases.Manager, agents Agents, onFailure func(notify.Event)) *Manager {
	if cfg.Timeout == 0 {
		cfg.Timeout = 6 * time.Hour
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.LookupIP == nil {
		cfg.LookupIP = defaultLookup
	}
	dlConc := cfg.DownloadConcurrency
	if dlConc <= 0 {
		dlConc = defaultDownloadConcurrency
	}
	m := &Manager{
		cfg:            cfg,
		store:          st,
		box:            box,
		dbs:            dbs,
		agents:         agents,
		notify:         onFailure,
		running:        map[string]bool{},
		pitrRetained:   map[string]time.Time{},
		downloadTokens: map[string]downloadToken{},
		downloadSem:    make(chan struct{}, dlConc),
	}
	if m.cfg.S3 == nil {
		m.cfg.S3 = m.minioStore
	}
	return m
}

// SetVolumeHooks wires generation-aware volume naming and lifecycle orchestration (quiesce/swap)
// constructed after the backup manager.
func (m *Manager) SetVolumeHooks(volumeNameGen func(orgID, serviceID, envID, name string, gen int) string, lifecycle ServiceLifecycle) {
	m.cfg.VolumeNameGen = volumeNameGen
	m.cfg.Lifecycle = lifecycle
}

// Wait blocks until running backups finish (tests, shutdown).
func (m *Manager) Wait() { m.wg.Wait() }

// InputError is a validation problem safe to show. Code, when set, replaces the generic
// "invalid" API code.
type InputError struct{ Field, Msg, Code string }

func (e *InputError) Error() string { return e.Msg }
func (e *InputError) Unwrap() error { return core.ErrInvalid }

// ErrNoTarget means the org has not configured a backup target.
var ErrNoTarget = &InputError{Field: "", Msg: "configure a backup target first (PUT /orgs/{org}/backup-target)"}

// TargetInput is the PUT body. SecretKey and EncryptionPassphrase are write-only: when omitted,
// the stored secret / encryption key is kept unchanged.
type TargetInput struct {
	Endpoint             string  `json:"endpoint"`
	Region               string  `json:"region"`
	Bucket               string  `json:"bucket"`
	Prefix               string  `json:"prefix"`
	AccessKey            string  `json:"access_key"`
	SecretKey            *string `json:"secret_key"`
	RetentionDays        int     `json:"retention_days"`
	EncryptionPassphrase *string `json:"encryption_passphrase,omitempty"`
}

var (
	bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	prefixRe = regexp.MustCompile(`^[A-Za-z0-9!_.*'()/-]{0,200}$`)
	regionRe = regexp.MustCompile(`^[a-z0-9-]{0,40}$`)
)

func (m *Manager) validEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Scheme == "https" || (m.cfg.AllowHTTP && u.Scheme == "http")
}

// PutTarget stores the org's target.
func (m *Manager) PutTarget(ctx context.Context, orgID, by string, in TargetInput) (*store.BackupTarget, error) {
	os := m.store.Org(orgID)
	in.Endpoint = strings.TrimRight(strings.TrimSpace(in.Endpoint), "/")
	in.Prefix = strings.Trim(strings.TrimSpace(in.Prefix), "/")
	switch {
	case !m.validEndpoint(in.Endpoint):
		msg := "endpoint must be an https URL such as https://s3.eu-central-1.amazonaws.com"
		if m.cfg.AllowHTTP {
			msg = "endpoint must be an http(s) URL without a path"
		}
		return nil, &InputError{Field: "endpoint", Msg: msg}
	case !bucketRe.MatchString(in.Bucket) || strings.Contains(in.Bucket, ".."):
		return nil, &InputError{Field: "bucket", Msg: "bucket must be a valid S3 bucket name"}
	case !prefixRe.MatchString(in.Prefix) || strings.Contains(in.Prefix, "..") || strings.Contains(in.Prefix, "//"):
		return nil, &InputError{Field: "prefix", Msg: "prefix may contain letters, digits and / . _ - only"}
	case !regionRe.MatchString(in.Region):
		return nil, &InputError{Field: "region", Msg: "region looks like us-east-1"}
	case in.AccessKey == "" || len(in.AccessKey) > 256 || strings.ContainsAny(in.AccessKey, " \r\n"):
		return nil, &InputError{Field: "access_key", Msg: "access_key is required"}
	case in.RetentionDays < 0 || in.RetentionDays > 3650:
		return nil, &InputError{Field: "retention_days", Msg: "retention_days must be between 1 and 3650 (0 = default 14)"}
	}
	if in.EncryptionPassphrase != nil {
		if err := backupcrypto.ValidatePassphrase(*in.EncryptionPassphrase); err != nil {
			return nil, &InputError{Field: "encryption_passphrase", Msg: err.Error()}
		}
	}
	if in.RetentionDays == 0 {
		in.RetentionDays = DefaultRetentionDays
	}
	if u, _ := url.Parse(in.Endpoint); u != nil {
		if err := m.checkHost(ctx, u.Hostname()); err != nil {
			m.cfg.Log.Info("backup target refused", "org", orgID, "endpoint", in.Endpoint, "err", err)
			return nil, ErrUnreachable
		}
	}
	t := &store.BackupTarget{Endpoint: in.Endpoint, Region: in.Region, Bucket: in.Bucket, Prefix: in.Prefix, AccessKey: in.AccessKey,
		RetentionDays: in.RetentionDays, UpdatedBy: by, UpdatedAt: m.cfg.Now().UTC()}
	if in.SecretKey != nil {
		if *in.SecretKey == "" || len(*in.SecretKey) > 1024 {
			return nil, &InputError{Field: "secret_key", Msg: "secret_key must not be empty"}
		}
		var err error
		t.SecretCipher, t.SecretNonce, _, err = notify.Seal(ctx, m.box, orgID, "backup-target", "s3", []byte(*in.SecretKey))
		if err != nil {
			return nil, err
		}
		t.SecretLast4 = tail(*in.SecretKey)
	} else {
		cur, err := os.BackupTarget(ctx)
		if errors.Is(err, core.ErrNotFound) {
			return nil, &InputError{Field: "secret_key", Msg: "secret_key is required"}
		}
		if err != nil {
			return nil, err
		}
		if !sameOrigin(cur.Endpoint, in.Endpoint) {
			return nil, &InputError{Field: "secret_key", Msg: "re-enter secret_key when changing the endpoint host"}
		}
		t.SecretCipher, t.SecretNonce, t.SecretLast4 = cur.SecretCipher, cur.SecretNonce, cur.SecretLast4
	}
	if err := os.PutBackupTarget(ctx, t); err != nil {
		return nil, err
	}
	if in.EncryptionPassphrase != nil {
		if _, err := m.SetEncryptionPassphrase(ctx, orgID, by, *in.EncryptionPassphrase); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func tail(s string) string { return secrets.Last4(s) }

func sameOrigin(a, b string) bool {
	ua, ea := url.Parse(a)
	ub, eb := url.Parse(b)
	if ea != nil || eb != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

func (m *Manager) target(ctx context.Context, orgID string) (*store.BackupTarget, string, error) {
	t, err := m.store.Org(orgID).BackupTarget(ctx)
	if errors.Is(err, core.ErrNotFound) {
		return nil, "", ErrNoTarget
	}
	if err != nil {
		return nil, "", err
	}
	pt, err := notify.Open(ctx, m.box, orgID, "backup-target", "s3", t.SecretCipher, t.SecretNonce)
	if err != nil {
		return nil, "", err
	}
	return t, string(pt), nil
}

// servicePrefix is [<prefix>/]<org>/<service>/.
func servicePrefix(t *store.BackupTarget, orgID, serviceID string) string {
	p := orgID + "/" + serviceID + "/"
	if t.Prefix != "" {
		p = t.Prefix + "/" + p
	}
	return p
}

// objectPrefix is [<prefix>/]<org>/<service>/<environment>/: each environment of a database
// has its own backups and retention.
func objectPrefix(t *store.BackupTarget, orgID, serviceID, envID string) string {
	return servicePrefix(t, orgID, serviceID) + envID + "/"
}

// RunOptions select what to back up.
type RunOptions struct {
	EnvironmentID string // empty: production
	Trigger       string // manual | scheduled
	By            string
}

// Run starts a backup of a database service or an ordinary service with named volumes and
// returns its record (status running). The backup runs in the background; the record is
// updated when it finishes.
func (m *Manager) Run(ctx context.Context, orgID, serviceID string, opt RunOptions) (*store.Backup, error) {
	os := m.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if IsVolumeBackupService(svc) {
		return m.runVolumeBackup(ctx, os, svc, opt)
	}
	if !databases.IsDatabase(svc) {
		return nil, &InputError{Field: "", Msg: "only database services or services with named volumes can be backed up"}
	}
	kind, _ := databases.Lookup(svc.Source.DatabaseKind)
	env, err := m.environment(ctx, os, svc, opt.EnvironmentID)
	if err != nil {
		return nil, err
	}
	t, secret, err := m.target(ctx, orgID)
	if err != nil {
		return nil, err
	}
	inst, err := liveInstance(ctx, os, svc, env.ID, func(n string) bool { return m.online(ctx, n) })
	if err != nil {
		return nil, err
	}
	dbEnv, err := m.dbs.BackupCredentials(ctx, os, svc, env.ID)
	if err != nil {
		return nil, &InputError{Field: "", Msg: "the database has no credentials in this environment"}
	}
	enc, err := m.encryptionForService(ctx, orgID, svc.ID)
	if err != nil {
		return nil, err
	}
	k := svc.ID + "|" + env.ID
	m.mu.Lock()
	if m.running[k] {
		m.mu.Unlock()
		clearEnc(enc)
		return nil, fmt.Errorf("a backup of this database is already running: %w", core.ErrConflict)
	}
	m.running[k] = true
	m.mu.Unlock()

	now := m.cfg.Now().UTC()
	trigger := opt.Trigger
	if trigger == "" {
		trigger = "manual"
	}
	objKey := objectPrefix(t, orgID, svc.ID, env.ID) + now.Format(time.RFC3339Nano) + "." + kind.Ext + ".gz"
	encAlg := ""
	keyVer := 0
	if enc != nil {
		objKey += ".enc"
		encAlg = backupcrypto.Algorithm
		keyVer = int(enc.GetKeyVersion())
	}
	b := &store.Backup{ID: ids.New("bak"), ServiceID: svc.ID, EnvironmentID: env.ID, BackupType: store.BackupTypeLogical, Status: store.BackupRunning, Trigger: trigger,
		ObjectKey: objKey, Encryption: encAlg, KeyVersion: keyVer, CreatedBy: opt.By, At: now}
	if err := os.CreateBackup(ctx, b); err != nil {
		m.done(k)
		clearEnc(enc)
		return nil, err
	}
	cmd := &agentpb.RunBackup{ContainerId: inst.ContainerID, Kind: kind.Name, DbEnv: dbEnv, ObjectKey: b.ObjectKey,
		Target:     &agentpb.S3Target{Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, AccessKey: t.AccessKey, SecretKey: secret},
		Encryption: enc}
	out := *b
	m.wg.Go(func() {
		defer m.done(k)
		defer clearEnc(enc)
		m.execute(orgID, svc, env, inst.NodeID, b, t, secret, cmd)
	})
	return &out, nil
}

func (m *Manager) done(k string) {
	m.mu.Lock()
	delete(m.running, k)
	m.mu.Unlock()
}

func (m *Manager) environment(ctx context.Context, os store.OrgStore, svc *core.Service, envID string) (*core.Environment, error) {
	if envID != "" {
		e, err := os.Environment(ctx, envID)
		if err != nil {
			return nil, err
		}
		if e.ProjectID != svc.ProjectID {
			return nil, fmt.Errorf("environment %s: %w", envID, core.ErrNotFound)
		}
		return e, nil
	}
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return nil, err
	}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction {
			return &envs[i], nil
		}
	}
	return nil, fmt.Errorf("production environment: %w", core.ErrNotFound)
}

// liveInstance is the container the dump runs in: a replica of a clustered database, so the
// dump's reads stay off the primary.
func liveInstance(ctx context.Context, os store.OrgStore, svc *core.Service, envID string, online func(string) bool) (*core.Instance, error) {
	if databases.Replicated(svc) {
		// Without a replica on a reachable node the primary takes the dump.
		inst, err := databases.MemberInstanceOn(ctx, os, svc, envID, core.DBReplica, online)
		if err == nil && inst == nil {
			err = &InputError{Field: "", Msg: "the database is not running in this environment; deploy it first"}
		}
		return inst, err
	}
	insts, err := os.ServiceInstances(ctx, svc.ID, envID)
	if err != nil {
		return nil, err
	}
	for i := range insts {
		if insts[i].State == core.InstanceHealthy && insts[i].ContainerID != "" && insts[i].NodeID != "" {
			return &insts[i], nil
		}
	}
	return nil, &InputError{Field: "", Msg: "the database is not running in this environment; deploy it first"}
}

func (m *Manager) execute(orgID string, svc *core.Service, env *core.Environment, nodeID string, b *store.Backup, t *store.BackupTarget, secret string, cmd *agentpb.RunBackup) {
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.Timeout+time.Minute)
	defer cancel()
	os := m.store.Org(orgID)
	res, err := m.agents.Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Backup{Backup: cmd}})
	switch {
	case err != nil:
	case !res.GetOk():
		err = errors.New(res.GetError())
	case res.GetBackup() == nil:
		err = errors.New("the agent returned no backup result")
	}
	b.FinishedAt = m.cfg.Now().UTC()
	if err != nil {
		b.Status, b.Error = store.BackupFailed, scrub(err.Error(), cmd)
		if storageTransportError(b.Error) {
			m.cfg.Log.Warn("backup storage unreachable", "org", orgID, "service", svc.ID, "backup", b.ID, "err", b.Error)
			b.Error = CodeUnreachable + ": " + ErrUnreachable.Msg
		}
	} else {
		br := res.GetBackup()
		b.Status, b.SizeBytes, b.ObjectKey, b.SHA256 = store.BackupSucceeded, br.GetSizeBytes(), br.GetObjectKey(), br.GetSha256()
		if br.GetEncryption() != "" {
			b.Encryption, b.KeyVersion = br.GetEncryption(), int(br.GetKeyVersion())
		}
	}
	if uerr := os.UpdateBackup(ctx, b); uerr != nil {
		m.cfg.Log.Error("record backup", "backup", b.ID, "err", uerr)
	}
	if err != nil {
		m.cfg.Log.Warn("backup failed", "org", orgID, "service", svc.ID, "backup", b.ID, "err", b.Error)
		if m.notify != nil {
			project := ""
			if p, perr := os.Project(ctx, svc.ProjectID); perr == nil {
				project = p.Name
			}
			m.notify(notify.Event{Kind: notify.BackupFailed, OrgID: orgID, Project: project, Service: svc.Name, ServiceID: svc.ID,
				Environment: env.Name, Detail: b.Error})
		}
		return
	}
	if rerr := m.retain(ctx, orgID, svc.ID, env, t, secret); rerr != nil {
		m.cfg.Log.Warn("backup retention", "org", orgID, "service", svc.ID, "err", rerr)
	}
}

// scrub removes every credential the command carried (the agent already redacts; this is a
// second line in case a transport error echoes the request).
func scrub(msg string, cmd *agentpb.RunBackup) string {
	vals := []string{cmd.GetTarget().GetSecretKey()}
	for _, v := range cmd.GetDbEnv() {
		vals = append(vals, v)
	}
	for _, v := range vals {
		if len(v) >= 4 {
			msg = strings.ReplaceAll(msg, v, "***")
		}
	}
	if len(msg) > 1000 {
		msg = msg[:1000] + "…"
	}
	return msg
}

// storageTransportError reports whether an agent error is a connect/DNS/TLS failure talking
// to the backup storage. Those details (addresses, ports, certificate names) would turn the
// backup target into a network probe, so users get CodeUnreachable instead. S3 API errors
// such as AccessDenied stay visible.
func storageTransportError(msg string) bool {
	if !strings.HasPrefix(msg, "upload to ") {
		return false
	}
	for _, s := range []string{"dial ", "connect:", "connection refused", "connection reset", "no such host", "i/o timeout",
		"x509:", "tls:", "certificate", "network is unreachable", "no route to host", "EOF", "context deadline exceeded",
		"server gave HTTP response", "lookup "} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// retain deletes objects of one service environment beyond the retention and marks their
// records expired. The schedule's retention (keep the newest N, or N days/weeks/months)
// applies when set, else the target's retention_days. Keys written before the environment
// was part of the key (<service>/<time>.gz) belong to production.
func (m *Manager) retain(ctx context.Context, orgID, serviceID string, env *core.Environment, t *store.BackupTarget, secret string) error {
	var keep Retention
	if sc, err := m.store.Org(orgID).BackupScheduleOf(ctx, serviceID); err == nil {
		keep = Decode(sc.Hour, sc.Spec).Retention
	} else if !errors.Is(err, core.ErrNotFound) {
		return err
	}
	if keep.KeepLast == 0 && keep.KeepFor == 0 {
		days := t.RetentionDays
		if days <= 0 {
			days = DefaultRetentionDays
		}
		keep = Retention{KeepFor: days, Unit: UnitDays}
	}
	s3, err := m.cfg.S3(t, secret)
	if err != nil {
		return err
	}
	cutoff := keep.Cutoff(m.cfg.Now())
	svcPrefix := servicePrefix(t, orgID, serviceID)
	prefix := objectPrefix(t, orgID, serviceID, env.ID)
	volRoot := prefix + "volumes/"
	legacy := env.Kind == core.EnvProduction
	var objs []Object
	if sl, ok := s3.(ShallowLister); ok {
		// Use non-recursive listing for logical backups and narrow recursive listing to volumes/
		// so retention never scans thousands of pitr/wal/ segments.
		direct, err := sl.ListShallow(ctx, t.Bucket, prefix)
		if err != nil {
			return err
		}
		objs = append(objs, direct...)
		if legacy {
			legObjs, err := sl.ListShallow(ctx, t.Bucket, svcPrefix)
			if err != nil {
				return err
			}
			objs = append(objs, legObjs...)
		}
		volObjs, err := s3.List(ctx, t.Bucket, volRoot)
		if err != nil {
			return err
		}
		objs = append(objs, volObjs...)
	} else {
		listPrefix := prefix
		if legacy {
			listPrefix = svcPrefix
		}
		var err error
		objs, err = s3.List(ctx, t.Bucket, listPrefix)
		if err != nil {
			return err
		}
	}
	ours := func(key string) bool {
		if rest, ok := strings.CutPrefix(key, prefix); ok {
			return !strings.Contains(rest, "/")
		}
		rest, ok := strings.CutPrefix(key, svcPrefix)
		return legacy && ok && !strings.Contains(rest, "/")
	}
	isBackupObject := func(key string) bool {
		return strings.HasSuffix(key, ".gz") || strings.HasSuffix(key, ".gz.enc")
	}
	// Logical backups: direct children of prefix (or legacy svcPrefix for production).
	var logical []Object
	// Volume backups: grouped by <prefix>volumes/<backup_id>/<vol>.tar.gz[.enc].
	type volGroup struct {
		prefix  string
		backup  string
		newest  time.Time
		objects []Object
	}
	volGroups := map[string]*volGroup{}
	for _, o := range objs {
		if ours(o.Key) && isBackupObject(o.Key) {
			logical = append(logical, o)
			continue
		}
		if rest, ok := strings.CutPrefix(o.Key, volRoot); ok {
			bakID, file, hasSlash := strings.Cut(rest, "/")
			if hasSlash && bakID != "" && !strings.Contains(file, "/") && isBackupObject(file) {
				g := volGroups[bakID]
				if g == nil {
					g = &volGroup{prefix: volRoot + bakID + "/", backup: bakID, newest: o.LastModified}
					volGroups[bakID] = g
				}
				if o.LastModified.After(g.newest) {
					g.newest = o.LastModified
				}
				g.objects = append(g.objects, o)
			}
		}
	}

	// A record that did not succeed cannot be restored, even when its object is complete (the
	// panel restarted, or lost the agent's answer), so it takes none of the keep_last places.
	// Failed backup artifacts are always cleaned up rather than leaking inside the keep_last
	// window; running backups are left alone until they finish.
	failedObjs := map[string]bool{}
	runningObjs := map[string]bool{}
	list, err := m.store.Org(orgID).Backups(ctx, serviceID, 1000)
	if err != nil {
		return err
	}
	for _, b := range list {
		switch b.Status {
		case store.BackupFailed:
			if b.ObjectKey != "" {
				failedObjs[b.ObjectKey] = true
			}
			if b.ID != "" {
				failedObjs[b.ID] = true
			}
		case store.BackupRunning:
			if b.ObjectKey != "" {
				runningObjs[b.ObjectKey] = true
			}
			if b.ID != "" {
				runningObjs[b.ID] = true
			}
		}
	}

	slices.SortFunc(logical, func(a, b Object) int { return b.LastModified.Compare(a.LastModified) })
	expired := map[string]bool{}
	expiredIDs := map[string]bool{}
	var errs []error
	kept := 0
	for _, o := range logical {
		if !failedObjs[o.Key] && (runningObjs[o.Key] || keep.KeepLast > 0 && kept < keep.KeepLast || keep.KeepLast == 0 && !o.LastModified.Before(cutoff)) {
			if !runningObjs[o.Key] {
				kept++
			}
			continue
		}
		if err := s3.Remove(ctx, t.Bucket, o.Key); err != nil {
			errs = append(errs, err)
			continue
		}
		expired[o.Key] = true
	}

	groups := make([]*volGroup, 0, len(volGroups))
	for _, g := range volGroups {
		groups = append(groups, g)
	}
	slices.SortFunc(groups, func(a, b *volGroup) int { return b.newest.Compare(a.newest) })
	kept = 0
	for _, g := range groups {
		if !failedObjs[g.backup] && (runningObjs[g.backup] || keep.KeepLast > 0 && kept < keep.KeepLast || keep.KeepLast == 0 && !g.newest.Before(cutoff)) {
			if !runningObjs[g.backup] {
				kept++
			}
			continue
		}
		failed := false
		for _, o := range g.objects {
			if err := s3.Remove(ctx, t.Bucket, o.Key); err != nil {
				errs = append(errs, err)
				failed = true
			}
		}
		if !failed {
			expired[g.prefix] = true
			expiredIDs[g.backup] = true
		}
	}

	if len(expired) > 0 || len(expiredIDs) > 0 {
		os := m.store.Org(orgID)
		list, err := os.Backups(ctx, serviceID, 1000)
		if err == nil {
			for i := range list {
				if (expired[list[i].ObjectKey] || expiredIDs[list[i].ID]) && list[i].Status == store.BackupSucceeded {
					list[i].Status = store.BackupExpired
					_ = os.UpdateBackup(ctx, &list[i])
				}
			}
		}
	}
	return errors.Join(errs...)
}

// ---------- schedule ----------

// Schedule checks schedules every minute until ctx ends.
func (m *Manager) Schedule(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	m.recoverInterrupted(ctx)
	m.resumeRestores(ctx)
	for {
		m.Tick(ctx)
		m.PitrTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick starts the scheduled backups that are due: the latest run time of the schedule today
// (in its timezone) has come and no scheduled backup of the service started since then, or the
// ones that did failed and scheduleAttempts allows another (a Docker upgrade or a restart of the
// database in the middle of a dump would otherwise cost the day's backup).
func (m *Manager) Tick(ctx context.Context) {
	scheds, err := m.store.System().BackupSchedules(ctx)
	if err != nil {
		m.cfg.Log.Warn("backup schedules", "err", err)
		return
	}
	now := m.cfg.Now()
	for _, s := range scheds {
		plan, err := Compile(Decode(s.Hour, s.Spec))
		if err != nil {
			m.cfg.Log.Warn("backup schedule", "org", s.OrgID, "service", s.ServiceID, "err", err)
			continue
		}
		slot := plan.Due(now)
		if slot.IsZero() {
			continue
		}
		os := m.store.Org(s.OrgID)
		recent, err := os.Backups(ctx, s.ServiceID, 50)
		if err != nil {
			continue
		}
		if !scheduledDue(recent, slot, now) {
			continue
		}
		if _, err := m.Run(ctx, s.OrgID, s.ServiceID, RunOptions{Trigger: "scheduled"}); err != nil {
			var ie *InputError
			if errors.As(err, &ie) || errors.Is(err, core.ErrConflict) {
				// Not configured or not running: record nothing, try again next tick.
				continue
			}
			m.cfg.Log.Warn("scheduled backup", "org", s.OrgID, "service", s.ServiceID, "err", err)
		}
	}
}

const (
	// scheduleAttempts is how often one scheduled run is tried in all, scheduleRetry apart.
	scheduleAttempts = 3
	scheduleRetry    = 10 * time.Minute
)

// scheduledDue reports whether the run of slot still has to start, or start again.
func scheduledDue(recent []store.Backup, slot, now time.Time) bool {
	tries := 0
	for _, b := range recent {
		if b.Trigger != "scheduled" || b.At.Before(slot) {
			continue
		}
		if b.Status != store.BackupFailed || now.Sub(b.FinishedAt) < scheduleRetry {
			return false
		}
		tries++
	}
	return tries < scheduleAttempts
}

// recoverInterrupted marks backups and restores still "running" from a previous panel process
// as failed (covers both manual and scheduled backups).
func (m *Manager) recoverInterrupted(ctx context.Context) {
	now := m.cfg.Now().UTC()
	if list, err := m.store.System().BackupsRunning(ctx); err == nil {
		for i := range list {
			b := &list[i]
			k := b.ServiceID + "|" + b.EnvironmentID
			m.mu.Lock()
			active := m.running[k]
			m.mu.Unlock()
			if active {
				continue
			}
			b.Status, b.Error, b.FinishedAt = store.BackupFailed, "interrupted: the panel restarted during the backup", now
			_ = m.store.Org(b.OrgID).UpdateBackup(ctx, b)
		}
	}
	if rs, err := m.store.System().BackupRestoresRunning(ctx); err == nil {
		for i := range rs {
			r := rs[i]
			r.Status = store.BackupRestoreFailed
			r.Error = "interrupted: the panel restarted during the restore"
			r.FinishedAt = now
			_ = m.store.Org(r.OrgID).UpdateBackupRestore(ctx, &r)
		}
	}
}

// ---------- S3 ----------

type minioObjects struct{ c *minio.Client }

func (m *Manager) minioStore(t *store.BackupTarget, secret string) (ObjectStore, error) {
	u, err := url.Parse(t.Endpoint)
	if err != nil || u.Host == "" {
		return nil, errors.New("invalid endpoint")
	}
	c, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(t.AccessKey, secret, ""), Secure: u.Scheme == "https", Region: t.Region,
		Transport: m.transport()})
	if err != nil {
		return nil, err
	}
	return minioObjects{c}, nil
}

func (o minioObjects) List(ctx context.Context, bucket, prefix string) ([]Object, error) {
	var out []Object
	for obj := range o.c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			return out, obj.Err
		}
		out = append(out, Object{Key: obj.Key, LastModified: obj.LastModified, Size: obj.Size})
	}
	return out, nil
}

func (o minioObjects) ListShallow(ctx context.Context, bucket, prefix string) ([]Object, error) {
	var out []Object
	for obj := range o.c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: false}) {
		if obj.Err != nil {
			return out, obj.Err
		}
		// Skip virtual directory prefixes returned by non-recursive listing.
		if strings.HasSuffix(obj.Key, "/") && obj.Size == 0 {
			continue
		}
		out = append(out, Object{Key: obj.Key, LastModified: obj.LastModified, Size: obj.Size})
	}
	return out, nil
}

func (o minioObjects) Remove(ctx context.Context, bucket, key string) error {
	return o.c.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{})
}

// View is the API shape of a target: the secret key appears as last4 only; encryption
// passphrase is write-only and never returned.
type View struct {
	Endpoint               string     `json:"endpoint"`
	Region                 string     `json:"region"`
	Bucket                 string     `json:"bucket"`
	Prefix                 string     `json:"prefix"`
	AccessKey              string     `json:"access_key"`
	SecretKeyLast4         string     `json:"secret_key_last4"`
	RetentionDays          int        `json:"retention_days"`
	UpdatedAt              time.Time  `json:"updated_at"`
	EncryptionEnabled      bool       `json:"encryption_enabled"`
	EncryptionKeyVersion   int        `json:"encryption_key_version,omitempty"`
	EncryptionKeyUpdatedAt *time.Time `json:"encryption_key_updated_at,omitempty"`
}

// ViewOf converts a stored target.
func ViewOf(t *store.BackupTarget) View {
	return View{Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, Prefix: t.Prefix, AccessKey: t.AccessKey,
		SecretKeyLast4: t.SecretLast4, RetentionDays: t.RetentionDays, UpdatedAt: t.UpdatedAt}
}

// online reports whether a node is connected enough to run a dump: a replica on a node that
// went away would fail the backup while another member could take it.
func (m *Manager) online(ctx context.Context, nodeID string) bool {
	n, err := m.store.System().Node(ctx, nodeID)
	return err == nil && n.Status == core.NodeOnline
}
