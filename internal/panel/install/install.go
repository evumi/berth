// Package install serves the node installer: GET /install.sh (a POSIX sh script) and
// GET /downloads/berth-agent-linux-{amd64,arm64}[.sha256] (the agent binaries).
//
// The script is a client-side installer, so it is a shell script, but it never interpolates
// request input: only the panel's own configuration (validated here) is baked in, and every
// per-node value arrives as a flag that the script validates and quotes.
package install

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/evumi/berth/internal/core"
)

// DefaultTraefikImage is the pinned Traefik for ingress nodes (v3.8.3, manifest list digest).
const DefaultTraefikImage = core.TraefikImage

//go:embed install.sh.tmpl
var scriptTmpl string

// gvisorScript is the gVisor part of the node installer, also copied verbatim into the
// control-node installer (scripts/install.sh; a test keeps the copies identical). It has no
// template actions.
//
//go:embed gvisor.sh
var gvisorScript string

// Binaries served under /downloads/.
var binaries = []string{
	"berth-agent-linux-amd64",
	"berth-agent-linux-arm64",
	"berth-builder-linux-amd64",
	"berth-builder-linux-arm64",
}

// Config configures the handler.
type Config struct {
	// PanelURL is the public base URL the script downloads from (https in production).
	PanelURL string
	// PanelURLFunc, when set, is read for every request instead of PanelURL
	// (panelurl.Provider.URL), so the script follows a switch to the panel domain (and an
	// https domain lifts the "not https" refusal). A value that is not a plain http(s) URL is
	// ignored and PanelURL is used.
	PanelURLFunc func() string
	// BinDir holds berth-agent-linux-amd64 and berth-agent-linux-arm64. Empty: downloads 404.
	BinDir string
	// TraefikImage for ingress nodes (default DefaultTraefikImage).
	TraefikImage string
	// RegistryAddr returns the panel registry address (host:port) to trust, "" for none. It is
	// evaluated per request: in mesh mode it is known only once the control node joined.
	RegistryAddr func() string
	// Mesh makes the script require TUN and the tailscale client.
	Mesh bool
	// HeadscaleVersion returns the version of the mesh's Headscale as the panel last saw it, ""
	// for unknown (nil: always unknown). It is read for every request, so it must not block.
	// With it the script refuses a Tailscale client that this Headscale would cut off from the
	// older nodes, instead of only warning.
	HeadscaleVersion func() string
	// InsecureHTTP accepts an http:// PanelURL on a non-loopback host (panel flag
	// --insecure-http). The binary would then be downloaded in clear text, so the script
	// prints a loud warning.
	InsecureHTTP bool
}

var (
	urlRE      = regexp.MustCompile(`^https?://[A-Za-z0-9.:\[\]-]+(/[A-Za-z0-9._~/-]*)?$`)
	imageRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9./:@_-]*$`)
	registryRE = regexp.MustCompile(`^[A-Za-z0-9.:\[\]-]+:[0-9]{1,5}$`)
	sumRE      = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Handler serves the installer and the downloads.
type Handler struct {
	cfg  Config
	tmpl *template.Template

	disabled string // why /install.sh is refused ("" = served)
	insecure bool   // http on a non-loopback host, allowed by InsecureHTTP

	mu   sync.Mutex
	sums map[string]sumEntry
}

type sumEntry struct {
	size  int64
	mtime time.Time
	sum   string
}

// New validates the configuration that ends up inside the script.
func New(cfg Config) (*Handler, error) {
	cfg.PanelURL = strings.TrimRight(cfg.PanelURL, "/")
	disabled, insecure, err := checkURL(cfg.PanelURL, cfg.InsecureHTTP)
	if err != nil {
		return nil, err
	}
	if cfg.TraefikImage == "" {
		cfg.TraefikImage = DefaultTraefikImage
	}
	if !imageRE.MatchString(cfg.TraefikImage) {
		return nil, fmt.Errorf("install: invalid Traefik image %q", cfg.TraefikImage)
	}
	t, err := template.New("install.sh").Delims("[[", "]]").Option("missingkey=error").Parse(scriptTmpl)
	if err != nil {
		return nil, err
	}
	if _, err := t.New("gvisor.sh").Parse(gvisorScript); err != nil {
		return nil, err
	}
	return &Handler{cfg: cfg, tmpl: t, sums: map[string]sumEntry{}, disabled: disabled, insecure: insecure}, nil
}

// checkURL validates a panel URL for the script: an error when it is not a plain http(s) URL;
// disabled says why the installer refuses it (http on a non-loopback host without
// --insecure-http); insecure is http on a non-loopback host that is allowed.
func checkURL(panelURL string, allowHTTP bool) (disabled string, insecure bool, err error) {
	if !urlRE.MatchString(panelURL) {
		return "", false, fmt.Errorf("install: panel URL %q is not a plain http(s) URL", panelURL)
	}
	u, err := url.Parse(panelURL)
	if err != nil {
		return "", false, fmt.Errorf("install: panel URL %q: %w", panelURL, err)
	}
	plain := u.Scheme == "http" && !loopbackHost(u.Hostname())
	if plain && !allowHTTP {
		// The panel still starts (LAN setups without --panel-url end up here); only the
		// installer refuses to serve.
		return fmt.Sprintf("the panel URL %s is not https, so nodes would download the agent in clear text; "+
			"set --panel-url to an https URL (or bind a panel domain in Settings), or start the panel with --insecure-http", panelURL), false, nil
	}
	return "", plain, nil
}

// current is the panel URL for this request and what checkURL says about it.
func (h *Handler) current() (panelURL, disabled string, insecure bool) {
	if h.cfg.PanelURLFunc != nil {
		u := strings.TrimRight(h.cfg.PanelURLFunc(), "/")
		if d, ins, err := checkURL(u, h.cfg.InsecureHTTP); err == nil {
			return u, d, ins
		}
	}
	return h.cfg.PanelURL, h.disabled, h.insecure
}

// loopbackHost reports whether host is localhost or a loopback IP (local development, where
// clear-text http never leaves the machine).
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// SetPanelURLFunc sets Config.PanelURLFunc. Call it before serving.
func (h *Handler) SetPanelURLFunc(f func() string) { h.cfg.PanelURLFunc = f }

// Disabled explains why /install.sh is refused, or is "" when it is served.
func (h *Handler) Disabled() string {
	_, d, _ := h.current()
	return d
}

// ErrNoBinary means the agent binary for an architecture is not on disk, so the script has
// no checksum to verify it against.
var ErrNoBinary = errors.New("install: agent binary not available")

// Script renders install.sh. The agents' SHA-256 sums are computed from the binaries on disk
// and baked in, so a tampered download cannot come with a matching checksum from the same
// origin.
func (h *Handler) Script() ([]byte, error) {
	panelURL, disabled, insecureHTTP := h.current()
	if disabled != "" {
		return nil, errors.New("install: " + disabled)
	}
	reg := ""
	if h.cfg.RegistryAddr != nil {
		reg = h.cfg.RegistryAddr()
	}
	if reg != "" && !registryRE.MatchString(reg) {
		return nil, errors.New("install: invalid registry address")
	}
	mesh := "0"
	if h.cfg.Mesh {
		mesh = "1"
	}
	insecure := "0"
	if insecureHTTP {
		insecure = "1"
	}
	sums := map[string]string{}
	builderSums := map[string]string{}
	for _, arch := range []string{"amd64", "arm64"} {
		s, err := h.binarySum("berth-agent-linux-" + arch)
		switch {
		case errors.Is(err, ErrNoBinary):
			s = "" // the script refuses this architecture
		case err != nil:
			return nil, err
		case !sumRE.MatchString(s):
			return nil, errors.New("install: malformed checksum")
		}
		sums[arch] = s

		bs, err := h.binarySum("berth-builder-linux-" + arch)
		switch {
		case errors.Is(err, ErrNoBinary):
			bs = ""
		case err != nil:
			return nil, err
		case !sumRE.MatchString(bs):
			return nil, errors.New("install: malformed builder checksum")
		}
		builderSums[arch] = bs
	}
	headscale := ""
	if h.cfg.HeadscaleVersion != nil {
		headscale = plainVersion(h.cfg.HeadscaleVersion())
	}
	var b bytes.Buffer
	err := h.tmpl.Execute(&b, map[string]string{
		"PanelURL": panelURL, "TraefikImage": h.cfg.TraefikImage, "RegistryAddr": reg, "Mesh": mesh,
		"Insecure": insecure, "SHA256Amd64": sums["amd64"], "SHA256Arm64": sums["arm64"],
		"BuilderSHA256Amd64": builderSums["amd64"], "BuilderSHA256Arm64": builderSums["arm64"],
		"TailscaleVersion": core.TailscaleVersion, "TailscaleNewHandshake": core.TailscaleNewHandshake,
		"HeadscaleVersion": headscale, "HeadscaleFirstMixed": core.HeadscaleFirstMixed,
	})
	return b.Bytes(), err
}

// plainVersion is a version as digits and dots only, "" when it cannot be read: Headscale
// reports it, so it never reaches the script as it came.
func plainVersion(v string) string {
	n, ok := core.ReleaseNumbers(v)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", n[0], n[1], n[2])
}

// binarySum returns the SHA-256 of a served binary, or ErrNoBinary.
func (h *Handler) binarySum(name string) (string, error) {
	if h.cfg.BinDir == "" {
		return "", ErrNoBinary
	}
	f, err := os.Open(filepath.Join(h.cfg.BinDir, name))
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNoBinary
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", ErrNoBinary
	}
	return h.sum(f, st)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch {
	case r.URL.Path == "/install.sh":
		s, err := h.Script()
		if disabled := h.Disabled(); disabled != "" {
			// Plain text, not a script: `curl -f | sh` fails on the status and shows nothing.
			http.Error(w, "installer disabled: "+disabled, http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			http.Error(w, "installer unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(s)
	case strings.HasPrefix(r.URL.Path, "/downloads/"):
		h.download(w, r, strings.TrimPrefix(r.URL.Path, "/downloads/"))
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) download(w http.ResponseWriter, r *http.Request, name string) {
	base, isSum := strings.CutSuffix(name, ".sha256")
	known := false
	for _, b := range binaries {
		known = known || b == base
	}
	if !known || h.cfg.BinDir == "" {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(h.cfg.BinDir, base)
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	if isSum {
		sum, err := h.sum(f, st)
		if err != nil {
			http.Error(w, "checksum unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = fmt.Fprintf(w, "%s  %s\n", sum, base)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+base+`"`)
	http.ServeContent(w, r, base, st.ModTime(), f)
}

// sum caches the SHA-256 by size and mtime: binaries are replaced on upgrade, not edited.
func (h *Handler) sum(f *os.File, st os.FileInfo) (string, error) {
	h.mu.Lock()
	e, ok := h.sums[st.Name()]
	h.mu.Unlock()
	if ok && e.size == st.Size() && e.mtime.Equal(st.ModTime()) {
		return e.sum, nil
	}
	d := sha256.New()
	if _, err := io.Copy(d, f); err != nil {
		return "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(d.Sum(nil))
	h.mu.Lock()
	h.sums[st.Name()] = sumEntry{size: st.Size(), mtime: st.ModTime(), sum: sum}
	h.mu.Unlock()
	return sum, nil
}
