// Package dbimport imports database dumps into database services (ARCHITECTURE "Database
// import"). A dump is staged on the panel's disk, from the browser in resumable chunks or by a
// server-side download of an http(s) URL that cannot reach internal addresses, then inspected
// (format, compression, source version) for the pre-flight. Starting the import optionally runs
// a backup first, then sends RunImport to the node of the database's primary; the agent pulls
// the staged bytes with FetchImport and applies them with the database container's own client.
// The client's redacted output and the transfer progress are kept in memory while it runs and
// the history row keeps the tail.
package dbimport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/dbdump"
	"github.com/evumi/berth/internal/panel/backups"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Defaults.
const (
	DefaultMaxBytes = 50 << 30
	// MaxChunk is the largest upload chunk one request may carry.
	MaxChunk = 16 << 20
	// logTail is how much client output the history keeps.
	logTail = 64 << 10
	// DefaultStaleAfter removes staged imports nobody started.
	DefaultStaleAfter = 24 * time.Hour
)

// Agents sends commands to nodes and relays their log chunks (agentsrv.Registry).
type Agents interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	Subscribe(streamID string) (<-chan *agentpb.LogChunk, func())
	SupportsDatabaseImport(nodeID string) bool
}

// Offer is a staged dump offered to one node's FetchImport.
type Offer struct {
	ID, Token string
	Delivered func() int64
	Release   func()
}

// Transfers offers staged dumps to agents (agentsrv.Server through a small adapter).
type Transfers interface {
	OfferImport(ctx context.Context, nodeID string, open func() (io.ReadCloser, error)) (Offer, error)
}

// Credentials returns the client credentials of a database (databases.Manager).
type Credentials interface {
	BackupCredentials(ctx context.Context, os store.OrgStore, db *core.Service, envID string) (map[string]string, error)
}

// Backups runs the optional backup before an import (backups.Manager).
type Backups interface {
	Run(ctx context.Context, orgID, serviceID string, opt backups.RunOptions) (*store.Backup, error)
}

// Config tunes the manager.
type Config struct {
	Dir      string // staging directory
	MaxBytes int64  // largest dump (default 50 GiB)
	// OrgMaxBytes caps the staged imports of one organization (default 100 GiB),
	// TotalMaxBytes those of the whole panel (default 200 GiB), and staging stops when the
	// disk would keep less than MinFreeBytes free (default 10 GiB).
	OrgMaxBytes   int64
	TotalMaxBytes int64
	MinFreeBytes  int64
	FreeBytes     func(dir string) (int64, error)
	// AllowPrivateURLs lets URL sources reach internal addresses (development and tests).
	AllowPrivateURLs bool
	LookupIP         func(ctx context.Context, host string) ([]netip.Addr, error)
	LocalAddrs       func() []netip.Addr
	StaleAfter       time.Duration
	// Timeout of one import, backup included (default 7 h).
	Timeout time.Duration
	// BackupPoll is how often the backup before an import is checked (default 2 s).
	BackupPoll time.Duration
	Now        func() time.Time
	Log        *slog.Logger
}

// InputError is a validation problem safe to show.
type InputError struct{ Field, Msg, Code string }

func (e *InputError) Error() string { return e.Msg }
func (e *InputError) Unwrap() error { return core.ErrInvalid }

// OffsetError answers an upload chunk at the wrong offset with the offset to resume at.
type OffsetError struct{ Expected int64 }

func (e *OffsetError) Error() string {
	return fmt.Sprintf("upload offset mismatch: resume at byte %d", e.Expected)
}
func (e *OffsetError) Unwrap() error { return core.ErrConflict }

// Manager stages and runs imports.
type Manager struct {
	cfg       Config
	store     store.Store
	creds     Credentials
	backups   Backups // nil: backup_first is refused
	agents    Agents
	transfers Transfers
	guard     guard

	// stageMu serializes creating imports (the one-pending check and the space checks) and
	// claiming a download's size.
	stageMu sync.Mutex

	mu      sync.Mutex
	live    map[string]*live // by import id
	running map[string]bool  // service|env with an import running
	claims  map[string]int64 // import id -> bytes it will occupy on disk
	wg      sync.WaitGroup
}

// live is the in-memory state of an import that is staging or running.
type live struct {
	// mu serializes chunk appends and the transitions out of staging (a download ending,
	// Cancel, Start), so Cancel never races a download that is recording its result.
	mu        sync.Mutex
	canceled  bool // under mu: Cancel ended the staging
	received  atomic.Int64
	phase     atomic.Value // string
	delivered atomic.Pointer[func() int64]
	total     atomic.Int64
	cancel    context.CancelFunc // ends a download; set before the live state is published
	ctl       runCtl
	logMu     sync.Mutex
	log       []byte
	dropped   bool
}

// runCtl is how Cancel reaches a running import. Before RunImport is sent, stopping cancels the
// run's context; after, a StopStream asks the agent to kill the client, and the run's end is
// recorded only when the agent answers (the database stays locked until then).
type runCtl struct {
	mu       sync.Mutex
	stop     func() // cancels the run before RunImport is sent (cause errCanceled)
	stopping bool
	nodeID   string
	reqID    string // RunImport's request id once sent
}

func (l *live) stopRequested() bool {
	l.ctl.mu.Lock()
	defer l.ctl.mu.Unlock()
	return l.ctl.stopping
}

func (l *live) appendLog(b []byte) {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	l.log = append(l.log, b...)
	if over := len(l.log) - logTail; over > 0 {
		l.log = append(l.log[:0], l.log[over:]...)
		l.dropped = true
	}
}

func (l *live) logText() string {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	if l.dropped {
		return "…\n" + string(l.log)
	}
	return string(l.log)
}

// New builds a manager. backupsMgr may be nil.
func New(cfg Config, st store.Store, creds Credentials, backupsMgr Backups, agents Agents, transfers Transfers) *Manager {
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultMaxBytes
	}
	if cfg.OrgMaxBytes <= 0 {
		cfg.OrgMaxBytes = DefaultOrgMaxBytes
	}
	if cfg.TotalMaxBytes <= 0 {
		cfg.TotalMaxBytes = DefaultTotalMaxBytes
	}
	if cfg.MinFreeBytes <= 0 {
		cfg.MinFreeBytes = DefaultMinFreeBytes
	}
	if cfg.FreeBytes == nil {
		cfg.FreeBytes = diskFree
	}
	if cfg.StaleAfter <= 0 {
		cfg.StaleAfter = DefaultStaleAfter
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 7 * time.Hour
	}
	if cfg.BackupPoll <= 0 {
		cfg.BackupPoll = 2 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.LookupIP == nil {
		cfg.LookupIP = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	m := &Manager{cfg: cfg, store: st, creds: creds, backups: backupsMgr, agents: agents, transfers: transfers,
		live: map[string]*live{}, running: map[string]bool{}, claims: map[string]int64{}}
	m.guard = guard{allowPrivate: cfg.AllowPrivateURLs, local: cfg.LocalAddrs}
	return m
}

// Wait blocks until background work ends (tests, shutdown).
func (m *Manager) Wait() { m.wg.Wait() }

// Progress is the live state of a staging or running import.
type Progress struct {
	Phase          string `json:"phase"` // upload | download | backup | import
	ReceivedBytes  int64  `json:"received_bytes"`
	DeliveredBytes int64  `json:"delivered_bytes"` // bytes sent to the node
	TotalBytes     int64  `json:"total_bytes"`
}

// View is the API shape of an import.
type View struct {
	store.DatabaseImport
	// Formats lists the formats this database can import (for the manual override).
	Formats  []string  `json:"formats"`
	Progress *Progress `json:"progress,omitempty"`
}

func (m *Manager) view(im *store.DatabaseImport, kind string) View {
	v := View{DatabaseImport: *im, Formats: []string{}}
	for _, f := range dbdump.Formats[kind] {
		v.Formats = append(v.Formats, string(f))
	}
	m.mu.Lock()
	l := m.live[im.ID]
	m.mu.Unlock()
	if l == nil && im.Status == store.ImportUploading {
		// After a panel restart: the staged file says where the upload resumes.
		if p, err := m.stagePath(im.OrgID, im.ID); err == nil {
			if n, err := fileSize(p); err == nil {
				v.Progress = &Progress{Phase: "upload", ReceivedBytes: n, TotalBytes: im.SizeBytes}
			}
		}
	}
	if l != nil && !im.Status.Finished() {
		p := &Progress{ReceivedBytes: l.received.Load(), TotalBytes: l.total.Load()}
		if ph, _ := l.phase.Load().(string); ph != "" {
			p.Phase = ph
		}
		if d := l.delivered.Load(); d != nil {
			p.DeliveredBytes = (*d)()
		}
		v.Progress = p
		if im.Status == store.ImportRunning {
			v.Log = l.logText()
		}
	}
	return v
}

// ---------- create ----------

// CreateInput starts staging. HeaderValue is a secret: it lives in memory for the download
// only and is never stored, logged or returned.
type CreateInput struct {
	EnvironmentID string `json:"environment_id"`
	Source        string `json:"source"` // upload | url
	Filename      string `json:"filename"`
	SizeBytes     int64  `json:"size_bytes"`
	URL           string `json:"url"`
	HeaderName    string `json:"header_name"`
	HeaderValue   string `json:"header_value"`
}

// database loads a database service of the org that can import, and its environment.
func (m *Manager) database(ctx context.Context, os store.OrgStore, serviceID, envID string) (*core.Service, *core.Environment, error) {
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, nil, err
	}
	if !databases.IsDatabase(svc) {
		return nil, nil, &InputError{Msg: "only database services can import dumps"}
	}
	if _, ok := dbdump.Formats[svc.Source.DatabaseKind]; !ok {
		return nil, nil, &InputError{Msg: "imports support PostgreSQL, MySQL and MongoDB databases", Code: "kind_unsupported"}
	}
	env, err := environment(ctx, os, svc, envID)
	if err != nil {
		return nil, nil, err
	}
	return svc, env, nil
}

func environment(ctx context.Context, os store.OrgStore, svc *core.Service, envID string) (*core.Environment, error) {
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

// Create records a new import and starts staging it: an upload waits for chunks, a URL is
// downloaded in the background.
func (m *Manager) Create(ctx context.Context, orgID, serviceID, by string, in CreateInput) (*View, error) {
	os := m.store.Org(orgID)
	svc, env, err := m.database(ctx, os, serviceID, in.EnvironmentID)
	if err != nil {
		return nil, err
	}
	im := &store.DatabaseImport{ID: ids.New("imp"), ServiceID: svc.ID, EnvironmentID: env.ID, Source: in.Source, CreatedBy: by,
		CreatedAt: m.cfg.Now().UTC()}
	var u *urlSource
	switch in.Source {
	case "upload":
		if in.SizeBytes <= 0 || in.SizeBytes > m.cfg.MaxBytes {
			return nil, &InputError{Field: "size_bytes", Msg: fmt.Sprintf("size_bytes must be between 1 and %d", m.cfg.MaxBytes), Code: "too_large"}
		}
		im.Status, im.Filename, im.SizeBytes = store.ImportUploading, cleanName(in.Filename), in.SizeBytes
	case "url":
		parsed, safe, err := validateURL(in.URL)
		if err != nil {
			return nil, err
		}
		if err := validateHeader(in.HeaderName, in.HeaderValue); err != nil {
			return nil, err
		}
		if err := m.guard.checkHost(ctx, m.cfg.LookupIP, parsed); err != nil {
			return nil, err
		}
		name := in.HeaderName
		if name == "" && in.HeaderValue != "" {
			name = "Authorization"
		}
		u = &urlSource{url: parsed, headerName: name, headerValue: in.HeaderValue}
		im.Status, im.Filename, im.SourceURL = store.ImportDownloading, fileNameOf(parsed), safe
		if in.Filename != "" {
			im.Filename = cleanName(in.Filename)
		}
	default:
		return nil, &InputError{Field: "source", Msg: "source must be upload or url"}
	}
	if err := m.stage(ctx, os, svc.ID, im); err != nil {
		return nil, err
	}
	l := &live{}
	l.total.Store(im.SizeBytes)
	var dctx context.Context
	if u != nil {
		l.phase.Store("download")
		dctx, l.cancel = context.WithCancel(context.WithoutCancel(ctx))
	} else {
		l.phase.Store("upload")
	}
	m.mu.Lock()
	m.live[im.ID] = l
	m.mu.Unlock()
	if u != nil {
		own := *im
		m.wg.Go(func() { m.download(dctx, orgID, svc, &own, u, l) })
	}
	v := m.view(im, svc.Source.DatabaseKind)
	return &v, nil
}

// stage checks the limits, creates the staged file and records the import. stageMu makes the
// one-pending-import check and the space checks hold against concurrent creates (the store's
// unique index is the backstop).
func (m *Manager) stage(ctx context.Context, os store.OrgStore, serviceID string, im *store.DatabaseImport) error {
	m.stageMu.Lock()
	defer m.stageMu.Unlock()
	if err := m.reserve(ctx, os, serviceID); err != nil {
		return err
	}
	if err := m.checkSpace(os.OrgID(), im.ID, im.SizeBytes, im.SizeBytes); err != nil {
		return err
	}
	if err := m.createStage(os.OrgID(), im.ID); err != nil {
		return fmt.Errorf("stage import: %w", err)
	}
	if err := os.CreateDatabaseImport(ctx, im); err != nil {
		m.removeStage(os.OrgID(), im.ID)
		if errors.Is(err, core.ErrConflict) {
			return errPending
		}
		return err
	}
	m.setClaim(im.ID, im.SizeBytes)
	return nil
}

var errPending = fmt.Errorf("finish or discard the pending import first: %w", core.ErrConflict)

// reserve refuses a second unfinished import of a service (one staged dump per database
// bounds the panel's disk use).
func (m *Manager) reserve(ctx context.Context, os store.OrgStore, serviceID string) error {
	list, err := os.DatabaseImports(ctx, serviceID, 20)
	if err != nil {
		return err
	}
	for _, im := range list {
		if !im.Status.Finished() {
			return errPending
		}
	}
	return nil
}

// ---------- upload ----------

// Append writes one upload chunk at offset. A chunk at another offset is refused with the
// offset to resume at, so an interrupted upload continues where the panel's copy ends. The
// last chunk triggers the inspection.
func (m *Manager) Append(ctx context.Context, orgID, serviceID, id string, offset int64, body io.Reader) (*View, error) {
	os := m.store.Org(orgID)
	im, svc, err := m.load(ctx, os, serviceID, id)
	if err != nil {
		return nil, err
	}
	if im.Status != store.ImportUploading {
		return nil, fmt.Errorf("the import is not waiting for an upload: %w", core.ErrConflict)
	}
	m.mu.Lock()
	l := m.live[id]
	if l == nil {
		// Resumed after a panel restart.
		l = &live{}
		l.phase.Store("upload")
		l.total.Store(im.SizeBytes)
		m.live[id] = l
		m.claims[id] = im.SizeBytes
	}
	m.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.canceled {
		return nil, fmt.Errorf("the import was canceled: %w", core.ErrConflict)
	}
	// The declared size was claimed at create; this keeps the floor if the disk filled since.
	if err := m.checkFree(min(MaxChunk, im.SizeBytes-offset)); err != nil {
		return nil, err
	}
	p, err := m.stagePath(orgID, id)
	if err != nil {
		return nil, err
	}
	f, err := openAppend(p)
	if err != nil {
		return nil, fmt.Errorf("staged import: %w", core.ErrNotFound)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() != offset {
		return nil, &OffsetError{Expected: st.Size()}
	}
	room := im.SizeBytes - offset
	n, err := io.Copy(f, io.LimitReader(body, room+1))
	if n > room {
		_ = f.Truncate(offset)
		return nil, &InputError{Field: "", Msg: "the upload is larger than size_bytes"}
	}
	if err != nil {
		// Keep what arrived; the client resumes from the size it reads back.
		l.received.Store(offset + n)
		return nil, fmt.Errorf("upload interrupted after %d bytes: %w", offset+n, err)
	}
	if err := f.Sync(); err != nil {
		return nil, err
	}
	l.received.Store(offset + n)
	if offset+n == im.SizeBytes {
		_ = f.Close()
		// The client sends nothing more once every byte is here, even if it left just now.
		m.staged(context.WithoutCancel(ctx), os, svc, im)
	}
	v := m.view(im, svc.Source.DatabaseKind)
	return &v, nil
}

// load returns an import of the org's service.
func (m *Manager) load(ctx context.Context, os store.OrgStore, serviceID, id string) (*store.DatabaseImport, *core.Service, error) {
	im, err := os.DatabaseImport(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if im.ServiceID != serviceID {
		return nil, nil, fmt.Errorf("database import %s: %w", id, core.ErrNotFound)
	}
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, nil, err
	}
	return im, svc, nil
}

// staged inspects a fully staged file and marks the import ready (or failed).
func (m *Manager) staged(ctx context.Context, os store.OrgStore, svc *core.Service, im *store.DatabaseImport) {
	p, err := m.stagePath(os.OrgID(), im.ID)
	if err == nil {
		var size int64
		if size, err = fileSize(p); err == nil {
			im.SizeBytes = size
		}
	}
	if err == nil {
		_, err = inspect(p, im, svc.Source.DatabaseKind, serverVersion(svc), defaultDatabase(ctx, m, os, svc, im.EnvironmentID))
	}
	if err != nil {
		var ie *InputError
		msg := "the staged file cannot be read"
		if errors.As(err, &ie) {
			msg = ie.Msg
		} else {
			m.cfg.Log.Warn("inspect staged import", "import", im.ID, "err", err)
		}
		m.finish(ctx, os, im, store.ImportFailed, msg)
		return
	}
	im.Status = store.ImportReady
	if err := os.UpdateDatabaseImport(ctx, im); err != nil {
		m.cfg.Log.Error("record staged import", "import", im.ID, "err", err)
	}
	if l := m.liveOf(im.ID); l != nil {
		l.phase.Store("")
	}
}

func (m *Manager) liveOf(id string) *live {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.live[id]
}

// serverVersion is the version the database runs: the catalog version id ("17", "8.4"), or the
// tag of a custom image when it starts like a version.
func serverVersion(svc *core.Service) string {
	if v := svc.Source.DatabaseVersion; v != "" && dbdump.Major(svc.Source.DatabaseKind, v) != "" {
		return v
	}
	img := svc.Source.Image
	if i := strings.LastIndexByte(img, ':'); i >= 0 && !strings.Contains(img[i:], "/") {
		tag := img[i+1:]
		if m := versionTagRe.FindString(tag); m != "" {
			return m
		}
	}
	return ""
}

var versionTagRe = regexp.MustCompile(`^\d+(\.\d+){0,2}`)

// defaultDatabase is the database the import goes to without an override.
func defaultDatabase(ctx context.Context, m *Manager, os store.OrgStore, svc *core.Service, envID string) string {
	if m.creds == nil || svc.Source.DatabaseKind == "mongodb" {
		return ""
	}
	env, err := m.creds.BackupCredentials(ctx, os, svc, envID)
	if err != nil {
		return ""
	}
	if v := env["PGDATABASE"]; v != "" {
		return v
	}
	return env["BERTH_DB_NAME"]
}

// ---------- download ----------

type urlSource struct {
	url         *url.URL
	headerName  string
	headerValue string
}

func (m *Manager) download(ctx context.Context, orgID string, svc *core.Service, im *store.DatabaseImport, u *urlSource, l *live) {
	os := m.store.Org(orgID)
	err := m.fetch(ctx, orgID, im, u, l)
	bg := context.WithoutCancel(ctx)
	// Cancel takes l.mu too: whichever comes first records the end, the other sees it.
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.canceled {
		return
	}
	if err != nil {
		if ctx.Err() != nil {
			return // only Cancel ends ctx, and it records the end
		}
		msg := err.Error()
		if u.headerValue != "" {
			msg = strings.ReplaceAll(msg, u.headerValue, "***")
		}
		m.finish(bg, os, im, store.ImportFailed, msg)
		return
	}
	im.SizeBytes = l.received.Load()
	m.staged(bg, os, svc, im)
}

func (m *Manager) fetch(ctx context.Context, orgID string, im *store.DatabaseImport, u *urlSource, l *live) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.url.String(), nil)
	if err != nil {
		return &InputError{Field: "url", Msg: "url must be an http(s) URL"}
	}
	req.Header.Set("User-Agent", "berth-import")
	req.Header.Set("Accept-Encoding", "identity")
	if u.headerValue != "" {
		req.Header.Set(u.headerName, u.headerValue)
	}
	res, err := m.guard.newClient(m.cfg.LookupIP, u.headerName).Do(req)
	if err != nil {
		return fetchError(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the server answered HTTP %d", res.StatusCode)
	}
	if res.ContentLength > m.cfg.MaxBytes {
		return &InputError{Msg: fmt.Sprintf("the file is larger than the %d byte limit", m.cfg.MaxBytes), Code: "too_large"}
	}
	if res.ContentLength > 0 {
		l.total.Store(res.ContentLength)
		m.stageMu.Lock()
		err := m.checkSpace(orgID, im.ID, res.ContentLength, res.ContentLength)
		if err == nil {
			m.setClaim(im.ID, res.ContentLength)
		}
		m.stageMu.Unlock()
		if err != nil {
			return err
		}
	} else if err := m.checkSpace(orgID, im.ID, 0, 0); err != nil {
		return err
	}
	p, err := m.stagePath(orgID, im.ID)
	if err != nil {
		return err
	}
	f, err := openAppend(p)
	if err != nil {
		return err
	}
	defer f.Close()
	// A download that stops moving ends; a large one may take hours otherwise.
	stall := time.AfterFunc(stallLimit, func() { cancel(errors.New("the download stalled")) })
	defer stall.Stop()
	// Without an announced length the limits are re-checked as the file grows.
	var unchecked int64
	w := &progressWriter{w: f, onWrite: func(n int64) {
		got := l.received.Add(n)
		stall.Reset(stallLimit)
		if unchecked += n; unchecked >= spaceCheckEvery {
			unchecked = 0
			size := max(got, res.ContentLength)
			m.stageMu.Lock()
			err := m.checkSpace(orgID, im.ID, size, size-got)
			m.stageMu.Unlock()
			if err != nil {
				cancel(err)
			}
		}
	}}
	n, err := io.Copy(w, io.LimitReader(res.Body, m.cfg.MaxBytes+1))
	if err != nil {
		if c := context.Cause(ctx); c != nil && !errors.Is(c, context.Canceled) {
			return c
		}
		return fetchError(err)
	}
	if n > m.cfg.MaxBytes {
		return &InputError{Msg: fmt.Sprintf("the file is larger than the %d byte limit", m.cfg.MaxBytes), Code: "too_large"}
	}
	// A limit hit on the last write cancels after the body was already read.
	if c := context.Cause(ctx); c != nil {
		return c
	}
	if res.ContentLength > 0 && n != res.ContentLength {
		return errors.New("the download ended early")
	}
	if n == 0 {
		return errors.New("the URL returned an empty file")
	}
	return f.Sync()
}

type progressWriter struct {
	w       io.Writer
	onWrite func(int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.onWrite(int64(n))
	return n, err
}

// ---------- start ----------

// StartInput chooses the format (empty: the detected one) and the options.
type StartInput struct {
	Format  string              `json:"format"`
	Options store.ImportOptions `json:"options"`
}

var identRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}$`)

// validateOptions mirrors the agent's rules (dbimport.BuildPlan) for clear field errors.
func validateOptions(kind string, f dbdump.Format, o store.ImportOptions) error {
	restore := f == dbdump.PGCustom || f == dbdump.PGTar
	switch {
	case (o.Clean && kind != "mongodb" && !restore) || o.NoOwner && !restore || o.NoPrivileges && !restore:
		return &InputError{Field: "options", Msg: "clean, no_owner and no_privileges apply to PostgreSQL custom and tar archives (and clean to MongoDB)"}
	case o.Schema != "" && !restore:
		return &InputError{Field: "options.schema", Msg: "schema applies to PostgreSQL custom and tar archives"}
	case o.Schema != "" && !identRe.MatchString(o.Schema):
		return &InputError{Field: "options.schema", Msg: "schema must be a plain name"}
	case o.DisableForeignKeys && kind != "mysql":
		return &InputError{Field: "options.disable_foreign_keys", Msg: "disable_foreign_keys applies to MySQL"}
	case o.Database != "" && kind == "mongodb":
		return &InputError{Field: "options.database", Msg: "MongoDB archives restore into the databases they name"}
	case o.Database != "" && !identRe.MatchString(o.Database):
		return &InputError{Field: "options.database", Msg: "database must be a plain name"}
	}
	return nil
}

// Start runs a ready import in the background.
func (m *Manager) Start(ctx context.Context, orgID, serviceID, id, by string, in StartInput) (*View, error) {
	os := m.store.Org(orgID)
	if _, _, err := m.load(ctx, os, serviceID, id); err != nil {
		return nil, err
	}
	// Serialize with Cancel and with a download recording its end; re-read under the lock.
	m.mu.Lock()
	l := m.live[id]
	if l == nil {
		l = &live{} // ready before a panel restart
		m.live[id] = l
	}
	m.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	im, svc, err := m.load(ctx, os, serviceID, id)
	if err != nil {
		return nil, err
	}
	if im.Status != store.ImportReady || l.canceled {
		return nil, fmt.Errorf("the import is not ready to start: %w", core.ErrConflict)
	}
	kind := svc.Source.DatabaseKind
	f := dbdump.Format(im.Format)
	if in.Format != "" {
		var ok bool
		if f, ok = dbdump.ParseFormat(in.Format); !ok {
			return nil, &InputError{Field: "format", Msg: "unknown format"}
		}
	}
	if !dbdump.Importable(kind, f) {
		return nil, &InputError{Field: "format", Msg: "choose the dump format: it was not recognized as one this database imports"}
	}
	if err := validateOptions(kind, f, in.Options); err != nil {
		return nil, err
	}
	if in.Options.BackupFirst && m.backups == nil {
		return nil, &InputError{Field: "options.backup_first", Msg: "backups are not available on this panel"}
	}
	env, err := environment(ctx, os, svc, im.EnvironmentID)
	if err != nil {
		return nil, err
	}
	inst, err := databases.MemberInstance(ctx, os, svc, env.ID, core.DBPrimary)
	if err != nil {
		return nil, err
	}
	if inst == nil {
		return nil, &InputError{Msg: "the database is not running in this environment; deploy it first", Code: "not_running"}
	}
	if !m.agents.SupportsDatabaseImport(inst.NodeID) {
		return nil, &InputError{Msg: "the agent on the database's node cannot import dumps; update the node agent first", Code: "agent_outdated"}
	}
	dbEnv, err := m.creds.BackupCredentials(ctx, os, svc, env.ID)
	if err != nil {
		return nil, &InputError{Msg: "the database has no credentials in this environment"}
	}
	p, err := m.stagePath(orgID, im.ID)
	if err != nil {
		return nil, err
	}
	src, err := inspect(p, im, kind, serverVersion(svc), im.Preflight.Database)
	if err != nil {
		return nil, err
	}
	k := svc.ID + "|" + env.ID
	m.mu.Lock()
	if m.running[k] {
		m.mu.Unlock()
		return nil, fmt.Errorf("an import into this database is already running: %w", core.ErrConflict)
	}
	m.running[k] = true
	m.mu.Unlock()
	release := func() { m.mu.Lock(); delete(m.running, k); m.mu.Unlock() }

	var bak *store.Backup
	if in.Options.BackupFirst {
		bak, err = m.backups.Run(ctx, orgID, svc.ID, backups.RunOptions{EnvironmentID: env.ID, Trigger: "import", By: by})
		if err != nil {
			release()
			if be, ok := errors.AsType[*backups.InputError](err); ok {
				return nil, &InputError{Field: "options.backup_first", Msg: be.Msg, Code: be.Code}
			}
			if errors.Is(err, core.ErrConflict) {
				return nil, fmt.Errorf("a backup of this database is running; try again when it ends: %w", core.ErrConflict)
			}
			return nil, err
		}
		im.BackupID = bak.ID
	}
	// Cancel must find a way to stop the run as soon as the row says running.
	cctx, stop := context.WithCancelCause(context.WithoutCancel(ctx))
	rctx, cancel := context.WithTimeout(cctx, m.cfg.Timeout)
	l.ctl.mu.Lock()
	l.ctl.stop, l.ctl.stopping, l.ctl.nodeID, l.ctl.reqID = func() { stop(errCanceled) }, false, "", ""
	l.ctl.mu.Unlock()
	im.Format, im.Options, im.Status, im.StartedBy, im.StartedAt = string(f), in.Options, store.ImportRunning, by, m.cfg.Now().UTC()
	im.Error, im.Log = "", ""
	if err := os.UpdateDatabaseImport(ctx, im); err != nil {
		cancel()
		release()
		return nil, err
	}
	l.total.Store(src.sendSize)
	l.received.Store(src.sendSize)
	if bak != nil {
		l.phase.Store("backup")
	} else {
		l.phase.Store("import")
	}
	cmd := &agentpb.RunImport{ContainerId: inst.ContainerID, Kind: kind, DbEnv: dbEnv, Format: string(f), Compression: string(src.wire()),
		SizeBytes: src.sendSize, TimeoutSeconds: agentTimeout(m.cfg.Timeout), Options: &agentpb.ImportOptions{Clean: in.Options.Clean,
			NoOwner: in.Options.NoOwner, NoPrivileges: in.Options.NoPrivileges, Schema: in.Options.Schema, Database: in.Options.Database,
			DisableForeignKeys: in.Options.DisableForeignKeys}}
	out := *im
	run := *im
	m.wg.Go(func() {
		defer release()
		defer cancel()
		m.execute(rctx, orgID, inst.NodeID, &run, bak, src, cmd, l)
	})
	v := m.view(&out, kind)
	return &v, nil
}

// agentTimeout bounds the client inside the container below the panel's wait, so the agent
// answers (and the database is unlocked) before the panel gives up on it.
func agentTimeout(panel time.Duration) int32 {
	d := min(panel-5*time.Minute, 6*time.Hour)
	if d < time.Minute {
		d = time.Minute
	}
	return int32(d / time.Second)
}

func (m *Manager) execute(ctx context.Context, orgID, nodeID string, im *store.DatabaseImport, bak *store.Backup, src *staged, cmd *agentpb.RunImport, l *live) {
	os := m.store.Org(orgID)
	bg := context.WithoutCancel(ctx)
	if bak != nil {
		if msg := m.awaitBackup(ctx, os, bak.ID); msg != "" {
			if l.stopRequested() {
				m.finish(bg, os, im, store.ImportCanceled, "")
				return
			}
			m.finish(bg, os, im, store.ImportFailed, msg)
			return
		}
		l.phase.Store("import")
	}
	offer, err := m.transfers.OfferImport(ctx, nodeID, src.open)
	if err != nil {
		if l.stopRequested() {
			m.finish(bg, os, im, store.ImportCanceled, "")
			return
		}
		m.finish(bg, os, im, store.ImportFailed, "the dump could not be offered to the node")
		return
	}
	defer offer.Release()
	l.delivered.Store(&offer.Delivered)
	cmd.TransferId, cmd.Token = offer.ID, offer.Token
	reqID := ids.New("rq")
	// From here on Cancel sends a StopStream instead of cancelling ctx: the run ends only when
	// the agent says how the client ended.
	l.ctl.mu.Lock()
	if l.ctl.stopping {
		l.ctl.mu.Unlock()
		m.finish(bg, os, im, store.ImportCanceled, "")
		return
	}
	l.ctl.nodeID, l.ctl.reqID = nodeID, reqID
	l.ctl.mu.Unlock()
	logs, unsub := m.agents.Subscribe(reqID)
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		for {
			select {
			case c := <-logs:
				l.appendLog([]byte(scrub(string(c.GetData()), cmd)))
				if c.GetEof() {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	res, err := m.agents.Send(ctx, nodeID, &agentpb.PanelMessage{RequestId: reqID, Cmd: &agentpb.PanelMessage_RunImport{RunImport: cmd}})
	select {
	case <-logDone:
	case <-time.After(2 * time.Second):
	}
	unsub()
	stopping := l.stopRequested()
	delivered := offer.Delivered()
	if stopping && err == nil && res.GetOk() {
		l.appendLog([]byte("[berth] the import finished before the stop reached it\n"))
	}
	im.Log = l.logText()
	switch {
	case err == nil && res.GetImport().GetCanceled():
		msg := ""
		if cmd.GetKind() != "postgres" && res.GetImport().GetAppliedBytes() > 0 {
			msg = "stopped: the part of the dump applied before the stop was kept (MySQL and MongoDB imports are not transactional)"
		}
		m.finish(bg, os, im, store.ImportCanceled, msg)
	case err == nil && res.GetOk() && res.GetImport() != nil:
		im.AppliedBytes = res.GetImport().GetAppliedBytes()
		m.finish(bg, os, im, store.ImportSucceeded, "")
	case err == nil && res.GetOk():
		m.finish(bg, os, im, store.ImportFailed, "the agent returned no import result")
	case err == nil:
		m.finish(bg, os, im, store.ImportFailed, scrub(res.GetError(), cmd))
	case delivered == 0:
		// The agent never read the dump; a lost session also stopped it on the node.
		if stopping {
			m.finish(bg, os, im, store.ImportCanceled, "")
		} else {
			m.finish(bg, os, im, store.ImportFailed, scrub(err.Error(), cmd))
		}
	default:
		m.finish(bg, os, im, store.ImportFailed, "the outcome of the import is unknown ("+scrub(err.Error(), cmd)+
			"); check the database before importing again")
	}
}

var errCanceled = errors.New("import canceled")

// awaitBackup waits for the backup before the import; "" when it succeeded.
func (m *Manager) awaitBackup(ctx context.Context, os store.OrgStore, id string) string {
	t := time.NewTicker(m.cfg.BackupPoll)
	defer t.Stop()
	for {
		b, err := os.Backup(ctx, id)
		if err == nil {
			switch b.Status {
			case store.BackupSucceeded:
				return ""
			case store.BackupFailed, store.BackupExpired:
				return "the backup before the import failed: " + b.Error
			}
		}
		select {
		case <-ctx.Done():
			if errors.Is(context.Cause(ctx), errCanceled) {
				return "canceled"
			}
			return "the backup before the import did not finish in time"
		case <-t.C:
		}
	}
}

// scrub removes every credential the command carried (the agent already redacts).
func scrub(msg string, cmd *agentpb.RunImport) string {
	vals := []string{cmd.GetToken()}
	for _, v := range cmd.GetDbEnv() {
		vals = append(vals, v)
	}
	for _, v := range vals {
		if len(v) >= 4 {
			msg = strings.ReplaceAll(msg, v, "***")
		}
	}
	return msg
}

// finish records the end of an import and drops its staged file and live state. The staged
// bytes and the size claim go first: the moment the end is visible, a retry must find the
// org's quota free again, not refused by the import that just ended.
func (m *Manager) finish(ctx context.Context, os store.OrgStore, im *store.DatabaseImport, st store.ImportStatus, msg string) {
	m.removeStage(os.OrgID(), im.ID)
	m.mu.Lock()
	delete(m.claims, im.ID)
	m.mu.Unlock()
	im.Status, im.FinishedAt = st, m.cfg.Now().UTC()
	if len(msg) > 2000 {
		msg = msg[:2000] + "…"
	}
	im.Error = msg
	if err := os.UpdateDatabaseImport(ctx, im); err != nil {
		m.cfg.Log.Error("record database import", "import", im.ID, "err", err)
	}
	if st == store.ImportFailed {
		m.cfg.Log.Warn("database import failed", "org", os.OrgID(), "service", im.ServiceID, "import", im.ID, "err", im.Error)
	}
	m.mu.Lock()
	delete(m.live, im.ID)
	m.mu.Unlock()
}

// ---------- read, cancel ----------

// Get returns one import with its live progress.
func (m *Manager) Get(ctx context.Context, orgID, serviceID, id string) (*View, error) {
	im, svc, err := m.load(ctx, m.store.Org(orgID), serviceID, id)
	if err != nil {
		return nil, err
	}
	v := m.view(im, svc.Source.DatabaseKind)
	return &v, nil
}

// List returns a service's imports, newest first.
func (m *Manager) List(ctx context.Context, orgID, serviceID string, limit int) ([]View, error) {
	os := m.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	list, err := os.DatabaseImports(ctx, svc.ID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]View, 0, len(list))
	for i := range list {
		out = append(out, m.view(&list[i], svc.Source.DatabaseKind))
	}
	return out, nil
}

// Cancel discards a staged import or stops a running one. A running import is stopped on the
// node (the agent kills the client) and stays "running" until the agent confirms how the
// client ended; a MySQL or MongoDB import may have applied part of the dump by then.
func (m *Manager) Cancel(ctx context.Context, orgID, serviceID, id string) (*View, error) {
	os := m.store.Org(orgID)
	im, svc, err := m.load(ctx, os, serviceID, id)
	if err != nil {
		return nil, err
	}
	if im.Status.Finished() {
		return nil, fmt.Errorf("the import already ended: %w", core.ErrConflict)
	}
	l := m.liveOf(id)
	if im.Status == store.ImportRunning {
		if !l.runs() {
			return m.discardLost(ctx, os, svc, id)
		}
		if err := m.stopRun(ctx, l); err != nil {
			return nil, err
		}
		v := m.view(im, svc.Source.DatabaseKind)
		return &v, nil
	}
	if l != nil {
		if l.cancel != nil {
			l.cancel() // a download in flight; it records nothing once it sees l.canceled
		}
		l.mu.Lock() // wait for a chunk being written, a download recording its end, or Start
		defer l.mu.Unlock()
		if l.canceled {
			return nil, fmt.Errorf("the import already ended: %w", core.ErrConflict)
		}
		if im, err = os.DatabaseImport(ctx, id); err != nil {
			return nil, err
		}
		if im.Status == store.ImportRunning { // Start won the lock
			if err := m.stopRun(ctx, l); err != nil {
				return nil, err
			}
			v := m.view(im, svc.Source.DatabaseKind)
			return &v, nil
		}
		if im.Status.Finished() {
			return nil, fmt.Errorf("the import already ended: %w", core.ErrConflict)
		}
		l.canceled = true
	}
	m.finish(ctx, os, im, store.ImportCanceled, "")
	v := m.view(im, svc.Source.DatabaseKind)
	return &v, nil
}

// runs reports whether this process has a run for the import.
func (l *live) runs() bool {
	if l == nil {
		return false
	}
	l.ctl.mu.Lock()
	defer l.ctl.mu.Unlock()
	return l.ctl.stop != nil
}

// discardLost closes a row that says running although no run of this process exists: the panel
// was restored or moved without the staged file, or recording the end failed. Nothing else
// would end it, and it would refuse every later import of the database.
func (m *Manager) discardLost(ctx context.Context, os store.OrgStore, svc *core.Service, id string) (*View, error) {
	// Read again: a run records its end before it drops its live state.
	im, err := os.DatabaseImport(ctx, id)
	if err != nil {
		return nil, err
	}
	if im.Status != store.ImportRunning {
		return nil, fmt.Errorf("the import already ended: %w", core.ErrConflict)
	}
	m.finish(ctx, os, im, store.ImportFailed, "the outcome of the import is unknown: the panel no longer tracks it; check the database before importing again")
	v := m.view(im, svc.Source.DatabaseKind)
	return &v, nil
}

// stopRun stops a running import: before RunImport is sent by cancelling its context, after by
// asking the node to kill the client. The import's end is recorded by execute.
func (m *Manager) stopRun(ctx context.Context, l *live) error {
	if l == nil {
		return fmt.Errorf("the import is not running on this panel: %w", core.ErrConflict)
	}
	l.ctl.mu.Lock()
	if l.ctl.stop == nil {
		l.ctl.mu.Unlock()
		return fmt.Errorf("the import is not running on this panel: %w", core.ErrConflict)
	}
	l.ctl.stopping = true
	node, req := l.ctl.nodeID, l.ctl.reqID
	if req == "" {
		l.ctl.stop()
	}
	l.ctl.mu.Unlock()
	l.phase.Store("canceling")
	if req == "" {
		return nil
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	res, err := m.agents.Send(sctx, node, &agentpb.PanelMessage{RequestId: ids.New("rq"),
		Cmd: &agentpb.PanelMessage_StopStream{StopStream: &agentpb.StopStream{StreamId: req}}})
	if err == nil && !res.GetOk() {
		err = errors.New(res.GetError())
	}
	if err != nil {
		m.cfg.Log.Warn("stop database import", "node", node, "request_id", req, "err", err)
		return &InputError{Code: "node_unreachable", Msg: "the stop could not reach the database's node; try again"}
	}
	return nil
}

// ---------- janitor ----------

// Run recovers imports a previous panel process left behind, then removes stale staged files
// until ctx ends.
func (m *Manager) Run(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = 10 * time.Minute
	}
	m.sweep(ctx, true)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.sweep(ctx, false)
		}
	}
}

// sweep walks the staged files. At start-up an import that was downloading or running cannot
// continue (its goroutine is gone); an upload can, as the browser resumes it. Unstarted
// imports older than StaleAfter are discarded.
func (m *Manager) sweep(ctx context.Context, startup bool) {
	orgs, err := readDir(m.cfg.Dir)
	if err != nil {
		return
	}
	now := m.cfg.Now()
	for _, o := range orgs {
		if !o.IsDir() || !safeSegment(o.Name()) {
			continue
		}
		files, err := readDir(filepath.Join(m.cfg.Dir, o.Name()))
		if err != nil {
			continue
		}
		ostore := m.store.Org(o.Name())
		for _, f := range files {
			id, ok := strings.CutSuffix(f.Name(), ".dump")
			if !ok || !ids.Valid("imp", id) {
				continue
			}
			im, err := ostore.DatabaseImport(ctx, id)
			if errors.Is(err, core.ErrNotFound) {
				_ = removeFile(filepath.Join(m.cfg.Dir, o.Name(), f.Name()))
				continue
			}
			if err != nil {
				continue
			}
			switch {
			case im.Status.Finished():
				m.removeStage(o.Name(), id)
			case startup && (im.Status == store.ImportDownloading || im.Status == store.ImportRunning):
				m.finish(ctx, ostore, im, store.ImportFailed, "interrupted: the panel restarted during the import")
			case startup && im.Status == store.ImportUploading:
				// The panel stopped before it recorded the last byte; no client will send it again.
				m.sweepUploaded(ctx, ostore, o.Name(), im)
			case (im.Status == store.ImportUploading || im.Status == store.ImportReady) && now.Sub(im.CreatedAt) > m.cfg.StaleAfter:
				m.sweepStale(ctx, ostore, o.Name(), im, now)
			}
		}
	}
}

// tryLockLive acquires and holds l.mu without blocking if another request owns it. When no live
// entry exists yet (e.g. after a restart), it creates and locks one before publishing it in
// m.live so Append, Start or Cancel cannot race the caller.
func (m *Manager) tryLockLive(orgID string, im *store.DatabaseImport) (*live, bool) {
	m.mu.Lock()
	l := m.live[im.ID]
	if l == nil {
		l = &live{}
		l.total.Store(im.SizeBytes)
		if im.Status == store.ImportUploading {
			l.phase.Store("upload")
			if p, err := m.stagePath(orgID, im.ID); err == nil {
				if sz, err := fileSize(p); err == nil {
					l.received.Store(sz)
				}
			}
			m.claims[im.ID] = im.SizeBytes
		}
		l.mu.Lock()
		m.live[im.ID] = l
		m.mu.Unlock()
		return l, true
	}
	ok := l.mu.TryLock()
	m.mu.Unlock()
	if !ok {
		return nil, false
	}
	return l, true
}

// sweepUploaded inspects a fully staged upload at start-up while holding l.mu so concurrent
// Append or Cancel calls cannot race the transition.
func (m *Manager) sweepUploaded(ctx context.Context, ostore store.OrgStore, orgID string, im *store.DatabaseImport) {
	p, err := m.stagePath(orgID, im.ID)
	if err != nil {
		return
	}
	n, err := fileSize(p)
	if err != nil || n != im.SizeBytes {
		return
	}
	l, ok := m.tryLockLive(orgID, im)
	if !ok {
		return
	}
	defer l.mu.Unlock()
	if l.canceled || l.runs() {
		return
	}
	cur, err := ostore.DatabaseImport(ctx, im.ID)
	if err != nil || cur.Status != store.ImportUploading {
		return
	}
	if n, err = fileSize(p); err != nil || n != cur.SizeBytes {
		return
	}
	if svc, err := ostore.Service(ctx, cur.ServiceID); err == nil {
		m.staged(ctx, ostore, svc, cur)
	}
}

// sweepStale cancels a stale unstarted import while holding l.mu across the re-read, cancel
// mark and stage removal, preventing TOCTOU races with Append, Start or Cancel.
func (m *Manager) sweepStale(ctx context.Context, ostore store.OrgStore, orgID string, im *store.DatabaseImport, now time.Time) {
	l, ok := m.tryLockLive(orgID, im)
	if !ok {
		return
	}
	defer l.mu.Unlock()
	if l.canceled || l.runs() {
		return
	}
	cur, err := ostore.DatabaseImport(ctx, im.ID)
	if err != nil {
		return
	}
	if (cur.Status != store.ImportUploading && cur.Status != store.ImportReady) || now.Sub(cur.CreatedAt) <= m.cfg.StaleAfter {
		return
	}
	l.canceled = true
	m.finish(ctx, ostore, cur, store.ImportCanceled, "")
}
