// Package traefik writes the dynamic configuration of the node's Traefik (file provider) and
// confirms through Traefik's API that it was loaded.
//
// Layout under Dir (the directory the file provider watches):
//
//	berth.yaml           the whole dynamic config from the panel
//	certs/<name>.crt     certificate chain, 0600
//	certs/<name>.key     private key, 0600
//
// The literal token ${BERTH_CERT_DIR} in the YAML is replaced with the absolute certs directory,
// so the panel can reference certificate files without knowing the agent's data dir.
package traefik

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/atomicfile"
	"github.com/evumi/berth/internal/agentpb"
)

// CertDirToken is replaced in the YAML with the absolute certificate directory.
const CertDirToken = "${BERTH_CERT_DIR}"

// EdgeURLToken is replaced with the URL of the node's edge proxy (internal/agent/edge).
const EdgeURLToken = "${BERTH_EDGE_URL}"

// EdgeClosedURL replaces EdgeURLToken on a node without an edge: nothing listens on port 1, so
// Traefik answers 502 and protected hostnames never reach their app.
const EdgeClosedURL = "http://127.0.0.1:1"

// PanelRelayURLToken is replaced with the URL of the node's panel relay (internal/agent/panelrelay).
const PanelRelayURLToken = "${BERTH_PANEL_RELAY_URL}"

const (
	configFile = "berth.yaml"
	certsDir   = "certs"
	// stagingDir holds the config's temp file. Traefik watches only the top of the dynamic dir;
	// a temp file there would hand it an unchanged config first, and its provider throttle
	// (providersThrottleDuration, 2 s by default) would then hold back the real one.
	stagingDir = ".staging"
)

var certNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Writer applies route documents. It is safe for concurrent use; applies are serialized.
type Writer struct {
	Dir            string // watched dynamic dir
	StateFile      string // last applied version; must be outside Dir
	APIURL         string // e.g. http://127.0.0.1:18082
	HTTP           *http.Client
	ConfirmTimeout time.Duration // default 15s
	PollInterval   time.Duration // default 250ms
	// EdgeURL is the local edge proxy (http://127.0.0.1:<port>); empty: no edge on this node.
	// A document that still routes to it (the panel has not learned yet that this node has no
	// edge) is applied with those routers pointing at EdgeClosedURL, so they fail closed (502)
	// while every other route applies.
	EdgeURL string
	// PanelRelayURL is the local panel relay (http://127.0.0.1:<port>); empty: no relay on this
	// node. A document that routes the panel hostnames to it is applied with those routers pointing
	// at EdgeClosedURL, with a warning, so they fail closed.
	PanelRelayURL string

	mu          sync.Mutex
	defaultHTTP *http.Client
	confirmed   bool // true only after the last Apply confirmed with Traefik
}

func (w *Writer) httpClient() *http.Client {
	if w.HTTP != nil {
		return w.HTTP
	}
	if w.defaultHTTP == nil {
		w.defaultHTTP = &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{
				Proxy:               nil,
				MaxIdleConns:        16,
				MaxIdleConnsPerHost: 4,
				IdleConnTimeout:     60 * time.Second,
			},
		}
	}
	return w.defaultHTTP
}

// Init creates the dynamic and certificate directories.
func (w *Writer) Init() error {
	for _, sub := range []string{certsDir, stagingDir} {
		if err := os.MkdirAll(filepath.Join(w.Dir, sub), 0o700); err != nil {
			return fmt.Errorf("create traefik dynamic dir: %w", err)
		}
	}
	// Traefik reads the directory; it runs as root on the host, so 0700 is enough.
	// Temp files of writes cut short by a crash or power loss are never renamed: drop them.
	if stale, err := filepath.Glob(filepath.Join(w.Dir, stagingDir, ".tmp-*")); err == nil {
		for _, f := range stale {
			_ = os.Remove(f)
		}
	}
	return nil
}

// Stale reports whether version is older than the applied one (the edge table travels with
// the routes and follows the same order).
func (w *Writer) Stale(version string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	last, err := w.lastVersion()
	return err == nil && last != "" && version != "" && versionLess(version, last)
}

// ErrStale is returned (wrapped in the warning) when the version is older than the applied one.
var ErrStale = errors.New("stale route version ignored")

// Apply writes certs and config. ok=false (err != nil) only when the files could not be
// written. A config Traefik did not pick up in time yields confirmed=false and a warning.
func (w *Writer) Apply(ctx context.Context, req *agentpb.ApplyRoutes) (res *agentpb.ApplyRoutesResult, warning string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if req.GetVersion() == "" {
		return nil, "", errors.New("route version is required")
	}
	last, err := w.lastVersion()
	if err != nil {
		return nil, "", err
	}
	if last != "" && versionLess(req.GetVersion(), last) {
		return &agentpb.ApplyRoutesResult{Version: last}, fmt.Sprintf("%v: %s < applied %s", ErrStale, req.GetVersion(), last), nil
	}
	for _, c := range req.GetCerts() {
		if !certNameRE.MatchString(c.GetName()) || strings.Contains(c.GetName(), "..") {
			return nil, "", fmt.Errorf("invalid certificate name %q", c.GetName())
		}
		if len(c.GetCertPem()) == 0 || len(c.GetKeyPem()) == 0 {
			return nil, "", fmt.Errorf("certificate %q: empty cert or key", c.GetName())
		}
	}
	if err := w.Init(); err != nil {
		return nil, "", err
	}
	certDir := filepath.Join(w.Dir, certsDir)
	keep := map[string]bool{}
	certsChanged := false
	for _, c := range req.GetCerts() {
		crt, key := c.GetName()+".crt", c.GetName()+".key"
		changed, err := writeFileIfChanged(filepath.Join(certDir, crt), c.GetCertPem(), 0o600)
		if err != nil {
			return nil, "", err
		}
		if changed {
			certsChanged = true
			w.confirmed = false
		}
		changed, err = writeFileIfChanged(filepath.Join(certDir, key), c.GetKeyPem(), 0o600)
		if err != nil {
			return nil, "", err
		}
		if changed {
			certsChanged = true
			w.confirmed = false
		}
		keep[crt], keep[key] = true, true
	}
	absCertDir, err := filepath.Abs(certDir)
	if err != nil {
		return nil, "", err
	}
	doc := bytes.ReplaceAll(req.GetTraefikYaml(), []byte(CertDirToken), []byte(absCertDir))
	if bytes.Contains(doc, []byte(EdgeURLToken)) {
		edge := w.EdgeURL
		if edge == "" {
			edge = EdgeClosedURL
		}
		doc = bytes.ReplaceAll(doc, []byte(EdgeURLToken), []byte(edge))
	}
	var relayWarn string
	if bytes.Contains(doc, []byte(PanelRelayURLToken)) {
		relay := w.PanelRelayURL
		if relay == "" {
			relay = EdgeClosedURL
			relayWarn = "panel relay is not running on this node; panel requests on it fail closed (502)"
		}
		doc = bytes.ReplaceAll(doc, []byte(PanelRelayURLToken), []byte(relay))
	}
	stagePath := filepath.Join(w.Dir, stagingDir)
	configPath := filepath.Join(w.Dir, configFile)
	// Force a rename when any cert/key file changed under the same path (Traefik only watches
	// top-level config files, not certs/) or when the previous apply was not confirmed (or this
	// Writer has not yet confirmed an apply).
	forceReload := certsChanged || !w.confirmed
	wrote, err := writeViaIfChanged(stagePath, configPath, doc, 0o600, forceReload)
	if err != nil {
		w.confirmed = false
		return nil, "", err
	}
	if wrote {
		w.confirmed = false
	}
	if err := w.saveVersion(req.GetVersion()); err != nil {
		return nil, "", err
	}
	// Stale certs go only after the config no longer references them.
	if entries, err := os.ReadDir(certDir); err == nil {
		for _, e := range entries {
			n := e.Name()
			if keep[n] || e.IsDir() {
				continue
			}
			if strings.HasSuffix(n, ".crt") || strings.HasSuffix(n, ".key") || strings.HasPrefix(n, ".tmp-") {
				_ = os.Remove(filepath.Join(certDir, n))
			}
		}
	}

	res = &agentpb.ApplyRoutesResult{Version: req.GetVersion()}
	var reload func() error
	if !wrote {
		// Even when files match a previously confirmed apply, if Traefik no longer reports the
		// expected services (e.g. after a Traefik restart), trigger one atomic rename so its
		// file provider reloads before polling continues.
		reload = func() error {
			w.confirmed = false
			return atomicfile.WriteVia(stagePath, configPath, doc, 0o600)
		}
	}
	missing, confirmErr, writeErr := w.confirm(ctx, req.GetExpectServices(), reload)
	if writeErr != nil {
		return nil, "", writeErr
	}
	if confirmErr != nil {
		w.confirmed = false
		return res, joinWarnings(relayWarn, "routes written but not confirmed: "+confirmErr.Error()), nil
	}
	if len(missing) > 0 {
		w.confirmed = false
		return res, joinWarnings(relayWarn, "routes written but Traefik does not show services: "+strings.Join(missing, ", ")), nil
	}
	// Without expected services nothing shows that Traefik loaded the document (older panels):
	// keep the next apply writing it.
	if len(req.GetExpectServices()) > 0 {
		w.confirmed = true
	}
	res.Confirmed = true
	return res, relayWarn, nil
}

// writeFileIfChanged skips rewriting a cert or key whose bytes and permissions already match,
// avoiding unnecessary fsyncs and Traefik TLS reloads when routes change without rotating certs.
// It reports whether the file was written.
func writeFileIfChanged(path string, content []byte, mode os.FileMode) (bool, error) {
	if fileMatches(path, content, mode) {
		return false, nil
	}
	if err := atomicfile.Write(path, content, mode); err != nil {
		return false, err
	}
	return true, nil
}

// writeViaIfChanged skips rewriting berth.yaml when rendered bytes and permissions already match
// and force is false, avoiding redundant fsyncs and Traefik file-provider reloads.
// It reports whether the file was written.
func writeViaIfChanged(stageDir, path string, content []byte, mode os.FileMode, force bool) (bool, error) {
	if !force && fileMatches(path, content, mode) {
		return false, nil
	}
	if err := atomicfile.WriteVia(stageDir, path, content, mode); err != nil {
		return false, err
	}
	return true, nil
}

func fileMatches(path string, content []byte, mode os.FileMode) bool {
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm() == mode && info.Size() == int64(len(content)) {
		if existing, rerr := os.ReadFile(path); rerr == nil && bytes.Equal(existing, content) {
			return true
		}
	}
	return false
}

func joinWarnings(ws ...string) string {
	var out []string
	for _, w := range ws {
		if w != "" {
			out = append(out, w)
		}
	}
	return strings.Join(out, "; ")
}

func (w *Writer) confirm(ctx context.Context, expect []string, reload func() error) (missing []string, confirmErr, writeErr error) {
	if len(expect) == 0 {
		return nil, nil, nil
	}
	timeout := w.ConfirmTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	maxPoll := w.PollInterval
	if maxPoll <= 0 {
		maxPoll = 250 * time.Millisecond
	}
	wait := min(25*time.Millisecond, maxPoll)
	client := w.httpClient()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	want := make([]string, 0, len(expect))
	for _, s := range expect {
		if !strings.Contains(s, "@") {
			s += "@file"
		}
		want = append(want, s)
	}
	baseURL := strings.TrimRight(w.APIURL, "/") + "/api/http/services"
	// Prefer direct /api/http/services/<name> lookups when confirming a small set (including the
	// berth-config-<hash>@file marker) to avoid fetching and decoding the full service list on
	// every poll. Fall back cleanly to listServices when the server doesn't implement the single
	// service endpoint or when checking many services.
	useSingle := len(want) <= 8
	// known: a poll succeeded, so missing is real. A poll cut short by the deadline must not
	// replace that answer with a transport error.
	known := false
	var probeBuf []string
	for {
		m, lerr := probeServices(ctx, client, baseURL, want, &useSingle, probeBuf[:0])
		if lerr == nil {
			probeBuf = m
			known = true
			missing = append(missing[:0], m...)
			if len(missing) == 0 {
				return nil, nil, nil
			}
		}
		if reload != nil && ctx.Err() == nil {
			fn := reload
			reload = nil
			if werr := fn(); werr != nil {
				return nil, nil, werr
			}
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			if known {
				return missing, nil, nil
			}
			return nil, lerr, nil
		case <-t.C:
		}
		wait = min(wait*2, maxPoll)
	}
}

// probeServices runs one Traefik API check for want. It clears *useSingle and falls back to
// listServices in the same call when the server does not implement single-service lookups.
func probeServices(ctx context.Context, client *http.Client, baseURL string, want []string, useSingle *bool, missing []string) ([]string, error) {
	if *useSingle {
		var supported bool
		var err error
		missing, supported, err = checkServicesSingle(ctx, client, baseURL, want, missing[:0])
		if err != nil {
			return nil, err
		}
		if supported {
			return missing, nil
		}
		*useSingle = false
	}
	have, err := listServices(ctx, client, baseURL)
	if err != nil {
		return nil, err
	}
	missing = missing[:0]
	for _, s := range want {
		if !have[s] {
			missing = append(missing, s)
		}
	}
	return missing, nil
}

// checkServicesSingle queries GET /api/http/services/<name> for each wanted service.
// supported is false when the server returns a bare 404 (not Traefik's "service not found"
// response) or unexpected status indicating the single-service route isn't implemented.
func checkServicesSingle(ctx context.Context, client *http.Client, baseURL string, want, missing []string) ([]string, bool, error) {
	for _, s := range want {
		found, supported, err := getService(ctx, client, baseURL, s)
		if err != nil {
			return nil, true, err
		}
		if !supported {
			return nil, false, nil
		}
		if !found {
			missing = append(missing, s)
		}
	}
	return missing, true, nil
}

func getService(ctx context.Context, client *http.Client, baseURL, name string) (found, supported bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/"+url.PathEscape(name), nil)
	if err != nil {
		return false, true, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, true, fmt.Errorf("traefik api: %w", err)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if err != nil {
		return false, true, fmt.Errorf("traefik api: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var item struct {
			Name string `json:"name"`
		}
		if jerr := json.Unmarshal(body, &item); jerr != nil {
			return false, false, nil
		}
		if item.Name != "" && item.Name != name {
			return false, true, nil
		}
		return true, true, nil
	case http.StatusNotFound:
		// Real Traefik replies "service not found: <name>". A bare 404 or generic page means the
		// endpoint isn't served here, so let the caller fall back to listServices.
		if bytes.Contains(bytes.ToLower(body), []byte("service not found")) {
			return false, true, nil
		}
		return false, false, nil
	default:
		return false, true, fmt.Errorf("traefik api: status %d", resp.StatusCode)
	}
}

func listServices(ctx context.Context, client *http.Client, url string) (map[string]bool, error) {
	have := map[string]bool{}
	// Traefik paginates with per_page/page and an X-Next-Page header.
	for page := 1; page > 0; {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"?per_page=1000&page="+strconv.Itoa(page), nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("traefik api: %w", err)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("traefik api: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("traefik api: status %d", resp.StatusCode)
		}
		var items []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(body, &items); err != nil {
			return nil, fmt.Errorf("traefik api: %w", err)
		}
		for _, it := range items {
			have[it.Name] = true
		}
		next, _ := strconv.Atoi(resp.Header.Get("X-Next-Page"))
		if next <= page {
			break
		}
		page = next
	}
	return have, nil
}

// versionLess compares numerically when both versions are integers, else lexically.
func versionLess(a, b string) bool {
	ai, aerr := strconv.ParseUint(a, 10, 64)
	bi, berr := strconv.ParseUint(b, 10, 64)
	if aerr == nil && berr == nil {
		return ai < bi
	}
	return a < b
}

type state struct {
	Version string `json:"version"`
}

func (w *Writer) lastVersion() (string, error) {
	if w.StateFile == "" {
		return "", nil
	}
	b, err := os.ReadFile(w.StateFile)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read route state: %w", err)
	}
	var s state
	if err := json.Unmarshal(b, &s); err != nil {
		return "", nil // corrupt state: accept the next version rather than wedge routing
	}
	return s.Version, nil
}

func (w *Writer) saveVersion(v string) error {
	if w.StateFile == "" {
		return nil
	}
	b, _ := json.Marshal(state{Version: v})
	dir := filepath.Dir(w.StateFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_, err := writeFileIfChanged(w.StateFile, b, 0o600)
	return err
}
