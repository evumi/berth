package templates

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing/fstest"
	"time"

	"github.com/evumi/berth/internal/panel/updates"
)

// A remote catalog is published as a content-addressed JSON file plus a small pointer to it:
// <base>/v1/latest.json -> <base>/v1/catalog/<sha256>.json. Every panel replica fetches it on
// its own; the same pointer always yields the same templates.
const (
	SourceBuiltin = "builtin"
	SourceRemote  = "remote"
	// SourceCustom marks a template installed from a document in the request (ParseCustom).
	SourceCustom = "custom"

	// DefaultRefresh is how often the pointer is re-read.
	DefaultRefresh = 10 * time.Minute

	pointerSuffix      = "v1/latest.json"
	maxPointerBytes    = 64 << 10
	maxCatalogBytes    = 8 << 20
	maxRemoteTemplates = 512
	pointerTimeout     = 10 * time.Second
	catalogTimeout     = 60 * time.Second
	maxRedirects       = 3
	cacheDirName       = "template-catalog"
)

// DefaultCatalogURL is the official catalog (evumi/berth-templates), published next to the
// releases (updates.DefaultReleaseURL). Override via -ldflags -X or --template-catalog-url.
var DefaultCatalogURL = "https://releases.evumi.dev/berth-templates/v1/latest.json"

var (
	sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)
	commitRe = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

	errCrossHost = errors.New("redirect to another host or scheme refused")

	// active is the remote catalog All and Get merge in (nil: built-in templates only).
	active atomic.Pointer[Remote]
)

// Remote keeps the last good remote catalog. Failures never replace it.
type Remote struct {
	pointerURL *url.URL
	baseURL    *url.URL // pointerURL without v1/latest.json and query
	display    string   // pointerURL without query, safe to log
	cacheDir   string
	client     *http.Client
	log        *slog.Logger
	interval   time.Duration
	publicKey  string
	requireSig bool

	cur atomic.Pointer[remoteSnapshot]
}

type remoteSnapshot struct {
	sha, commit string
	templates   []Template
}

type pointer struct {
	Schema      int    `json:"schema"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	Path        string `json:"path"`
	Commit      string `json:"commit"`
	PublishedAt string `json:"published_at"`
}

// RemoteConfig configures NewRemote.
type RemoteConfig struct {
	// URL is the full https URL of <base>/v1/latest.json.
	URL string
	// DataDir, when set, keeps the last good catalog across restarts.
	DataDir string
	// Client is the base HTTP client (nil: a default one). Its cookie jar and redirect policy
	// are replaced.
	Client   *http.Client
	Log      *slog.Logger
	Interval time.Duration
	// PublicKey verifies <URL>.minisig when present (and refuses unsigned catalogs when
	// RequireSignature is true). Empty disables signature verification.
	PublicKey        string
	RequireSignature bool
}

// NewRemote validates the pointer URL: https, no credentials, no fragment, ending in
// v1/latest.json.
func NewRemote(cfg RemoteConfig) (*Remote, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Opaque != "" || u.Fragment != "" ||
		!strings.HasSuffix(u.Path, "/"+pointerSuffix) {
		return nil, errors.New("template catalog URL must be an https URL of <base>/v1/latest.json without credentials")
	}
	base := *u
	base.Path = strings.TrimSuffix(u.Path, pointerSuffix)
	base.RawPath, base.RawQuery, base.ForceQuery = "", "", false
	shown := *u
	shown.RawQuery, shown.ForceQuery = "", false

	c := &http.Client{}
	if cfg.Client != nil {
		c.Transport = cfg.Client.Transport
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return errors.New("too many redirects")
		}
		if req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host {
			return errCrossHost
		}
		return nil
	}
	if cfg.PublicKey != "" {
		if err := updates.CheckPublicKey(cfg.PublicKey); err != nil {
			return nil, fmt.Errorf("template catalog public key: %w", err)
		}
	}
	r := &Remote{pointerURL: u, baseURL: &base, display: shown.String(), client: c, log: cfg.Log, interval: cfg.Interval,
		publicKey: cfg.PublicKey, requireSig: cfg.RequireSignature}
	if cfg.DataDir != "" {
		r.cacheDir = filepath.Join(cfg.DataDir, cacheDirName)
	}
	if r.log == nil {
		r.log = slog.Default()
	}
	if r.interval <= 0 {
		r.interval = DefaultRefresh
	}
	return r, nil
}

// Run makes r the catalog All and Get merge in, loads the cached catalog, then refreshes until
// ctx ends. It never returns an error: the built-in templates do not depend on it.
func (r *Remote) Run(ctx context.Context) {
	active.Store(r)
	r.loadCache()
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := r.Refresh(ctx); err != nil && ctx.Err() == nil {
			r.log.Warn("template catalog refresh failed; keeping the last good catalog", "url", r.display, "err", err)
		}
		t.Reset(r.interval)
	}
}

// Templates returns the remote templates currently in use (built-in ids already dropped).
func (r *Remote) Templates() []Template {
	if s := r.cur.Load(); s != nil {
		return s.templates
	}
	return nil
}

// SnapshotKey returns a fingerprint of the active template catalog (empty for built-in only,
// or the active remote catalog's content SHA-256). Callers use it to memoize serialized views.
func SnapshotKey() string {
	if r := active.Load(); r != nil {
		if s := r.cur.Load(); s != nil {
			return s.sha
		}
	}
	return ""
}

// Refresh reads the pointer and, when it moved, the catalog it names. On any error the
// previous catalog stays.
func (r *Remote) Refresh(ctx context.Context) error {
	raw, err := r.get(ctx, r.pointerURL, maxPointerBytes, pointerTimeout)
	if err != nil {
		return fmt.Errorf("pointer: %w", err)
	}
	if r.publicKey != "" {
		sigURL := *r.pointerURL
		sigURL.Path += ".minisig"
		sig, found, err := r.getOptional(ctx, &sigURL, maxPointerBytes, pointerTimeout)
		if err != nil {
			return fmt.Errorf("pointer signature: %w", err)
		}
		if found {
			if err := updates.VerifySignature(r.publicKey, raw, sig); err != nil {
				return fmt.Errorf("pointer signature: %w", err)
			}
		} else if r.requireSig {
			return errors.New("pointer signature: required minisign signature is missing")
		}
	}
	p, err := parsePointer(raw)
	if err != nil {
		return fmt.Errorf("pointer: %w", err)
	}
	if s := r.cur.Load(); s != nil && s.sha == p.SHA256 {
		return nil
	}
	cu := *r.baseURL
	cu.Path += p.Path
	body, err := r.get(ctx, &cu, p.Size, catalogTimeout)
	if err != nil {
		return fmt.Errorf("catalog %s: %w", p.SHA256, err)
	}
	snap, err := r.parseCatalog(p, body)
	if err != nil {
		return fmt.Errorf("catalog %s: %w", p.SHA256, err)
	}
	r.cur.Store(snap)
	r.log.Info("template catalog updated", "sha256", p.SHA256, "commit", p.Commit, "templates", len(snap.templates))
	if err := r.saveCache(raw, body); err != nil {
		r.log.Warn("template catalog cache not written", "err", err)
	}
	return nil
}

// get fetches u without credentials or cookies; at most limit bytes are accepted. Errors carry
// no URL, so query parameters never reach the logs.
func (r *Remote) get(ctx context.Context, u *url.URL, limit int64, timeout time.Duration) ([]byte, error) {
	b, _, err := r.fetch(ctx, u, limit, timeout, false)
	return b, err
}

func (r *Remote) getOptional(ctx context.Context, u *url.URL, limit int64, timeout time.Duration) ([]byte, bool, error) {
	return r.fetch(ctx, u, limit, timeout, true)
}

func (r *Remote) fetch(ctx context.Context, u *url.URL, limit int64, timeout time.Duration, allowNotFound bool) ([]byte, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, false, errors.New("invalid request")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		if ue, ok := errors.AsType[*url.Error](err); ok {
			return nil, false, fmt.Errorf("%s: %w", ue.Op, ue.Err)
		}
		return nil, false, err
	}
	defer resp.Body.Close()
	if allowNotFound && resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, false, fmt.Errorf("larger than %d bytes", limit)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, false, fmt.Errorf("read: %w", err)
	}
	if int64(len(b)) > limit {
		return nil, false, fmt.Errorf("larger than %d bytes", limit)
	}
	return b, true, nil
}

func parsePointer(raw []byte) (*pointer, error) {
	var p pointer
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	switch {
	case p.Schema != 1:
		return nil, fmt.Errorf("unsupported schema %d", p.Schema)
	case !sha256Re.MatchString(p.SHA256):
		return nil, errors.New("sha256 must be 64 lowercase hex digits")
	case p.Path != "v1/catalog/"+p.SHA256+".json":
		return nil, errors.New("path must be v1/catalog/<sha256>.json")
	case p.Size <= 0 || p.Size > maxCatalogBytes:
		return nil, fmt.Errorf("size must be between 1 and %d bytes", maxCatalogBytes)
	case p.Commit != "" && !commitRe.MatchString(p.Commit):
		return nil, errors.New("commit must be a hex object id")
	}
	return &p, nil
}

// parseCatalog verifies body against the pointer and loads every entry with the built-in
// catalog's own rules. Any invalid entry rejects the whole catalog; a built-in id wins over a
// remote one.
func (r *Remote) parseCatalog(p *pointer, body []byte) (*remoteSnapshot, error) {
	if int64(len(body)) != p.Size {
		return nil, fmt.Errorf("size %d does not match pointer size %d", len(body), p.Size)
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != p.SHA256 {
		return nil, errors.New("sha256 mismatch")
	}
	var doc struct {
		Schema    int               `json:"schema"`
		Templates []json.RawMessage `json:"templates"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if doc.Schema != 1 {
		return nil, fmt.Errorf("unsupported schema %d", doc.Schema)
	}
	if len(doc.Templates) > maxRemoteTemplates {
		return nil, fmt.Errorf("more than %d templates", maxRemoteTemplates)
	}
	// JSON is YAML, so each entry goes through load exactly like a catalog/*.yaml file.
	fsys := fstest.MapFS{}
	for i, raw := range doc.Templates {
		fsys[fmt.Sprintf("catalog/%04d.yaml", i)] = &fstest.MapFile{Data: raw}
	}
	// Lenient on fields this version does not know: the published catalog is validated by the
	// catalog repository's CI with the strict loader, and its integrity is already pinned by
	// the pointer (signed when required) and the catalog's sha256 above. A new field then
	// reaches old panels as an ignored one instead of rejecting the whole catalog.
	loaded, err := loadWith(fsys, false)
	if err != nil {
		return nil, err
	}
	builtin := map[string]bool{}
	for _, t := range builtinTemplates() {
		builtin[t.ID] = true
	}
	kept := make([]Template, 0, len(loaded))
	for _, t := range loaded {
		if builtin[t.ID] {
			r.log.Warn("remote template ignored: its id belongs to a built-in template", "id", t.ID, "sha256", p.SHA256)
			continue
		}
		t.Source, t.Commit = SourceRemote, p.Commit
		kept = append(kept, t)
	}
	return &remoteSnapshot{sha: p.SHA256, commit: p.Commit, templates: kept}, nil
}

// The cache holds the pointer and catalog bytes exactly as fetched, so loading it repeats the
// same checks as a fetch.
func (r *Remote) saveCache(ptr, body []byte) error {
	if r.cacheDir == "" {
		return nil
	}
	if err := os.MkdirAll(r.cacheDir, 0o700); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(r.cacheDir, "catalog.json"), body); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(r.cacheDir, "latest.json"), ptr)
}

func (r *Remote) loadCache() {
	if r.cacheDir == "" || r.cur.Load() != nil {
		return
	}
	ptr, err := readLimited(filepath.Join(r.cacheDir, "latest.json"), maxPointerBytes)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var snap *remoteSnapshot
	if err == nil {
		var p *pointer
		if p, err = parsePointer(ptr); err == nil {
			var body []byte
			if body, err = readLimited(filepath.Join(r.cacheDir, "catalog.json"), p.Size); err == nil {
				snap, err = r.parseCatalog(p, body)
			}
		}
	}
	if err != nil {
		r.log.Warn("cached template catalog ignored", "err", err)
		return
	}
	r.cur.CompareAndSwap(nil, snap)
}

func readLimited(name string, limit int64) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Base(name), limit)
	}
	return b, nil
}

func writeAtomic(name string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(name), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := io.Copy(f, bytes.NewReader(data)); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), name)
}
