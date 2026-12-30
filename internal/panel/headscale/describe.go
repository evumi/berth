package headscale

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/panelmove"
)

// Description is what root finds about the machine's Headscale. No secrets: of the private
// keys only the noise key's public half.
type Description struct {
	Container string `json:"container"`
	Found     bool   `json:"found"`
	Running   bool   `json:"running"`
	Image     string `json:"image"`
	// Version by the image's id; Known: Berth has verified that image.
	Version string `json:"version"`
	Known   bool   `json:"known"`
	// Fingerprint names how the container runs. Not its id: a panel move and an upgrade
	// recreate it. Before each operation the panel's record must still match.
	Fingerprint string `json:"fingerprint"`
	Labelled    bool   `json:"labelled"` // core.HeadscaleLabel is on it

	ServerURL string   `json:"server_url"`
	Endpoint  Endpoint `json:"endpoint"`
	PublicKey string   `json:"public_key"`
	// Problems are why Berth cannot manage it as it is.
	Problems []Reason `json:"problems"`

	CertDisk   *Certificate `json:"cert_disk"`   // the file (nil: no TLS, or Headscale gets its own)
	CertServed *Certificate `json:"cert_served"` // what the listener serves now
	// CertSingleFile: the certificate is mounted as single files, which cannot be replaced
	// atomically under a container.
	CertSingleFile bool `json:"cert_single_file"`

	DataBytes int64     `json:"data_bytes"`
	Previous  *Previous `json:"previous"` // the version an upgrade left for a rollback
	Operation *Journal  `json:"operation"`
}

// Previous is the stopped container of the version before an upgrade.
type Previous struct {
	Version string    `json:"version"`
	Until   time.Time `json:"until"`
}

// look is a container with everything the operations need to know about it.
type look struct {
	c        container.InspectResponse
	spec     panelmove.HeadscaleSpec
	cfg      settings
	ep       Endpoint
	version  string
	known    bool
	noise    string // host path
	pubKey   string
	size     int64
	problems []Reason
}

func (l *look) running() bool { return l.c.State != nil && l.c.State.Running }

func (l *look) host(p string) string {
	h, _, _ := hostPath(l.spec, p)
	return h
}

func (l *look) policy() container.RestartPolicy { return l.c.HostConfig.RestartPolicy }

// fingerprint covers what decides which Headscale this is and how it runs. The image counts
// by its verified version: the same image has another id on a machine with another image
// store, and a panel move must not look like a change.
func (l *look) fingerprint() string {
	img := l.spec.ImageID
	if l.known {
		img = "headscale " + l.version
	}
	b, _ := json.Marshal(struct {
		Image                string
		Entrypoint, Cmd, Env []string
		Mounts               []panelmove.HeadscaleMount
		Ports                []panelmove.HeadscalePort
		Network              string
	}{img, l.spec.Entrypoint, l.spec.Cmd, slices.Sorted(slices.Values(l.spec.Env)), l.spec.Mounts, l.spec.Ports, l.spec.Network})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// look reads the container ref. Its problems are complete enough to decide whether Berth can
// manage it; the error is only for a container that could not be read at all.
func (h *Helper) look(ctx context.Context, ref string) (*look, error) {
	c, err := h.Docker.Inspect(ctx, ref)
	if err != nil {
		return nil, err
	}
	l := &look{c: *c}
	spec, no := SpecOf(*c)
	l.spec = spec
	more, size := SpecProblems(spec)
	l.size = size
	for _, why := range append(no, more...) {
		l.problems = append(l.problems, reason("unsupported_container", "The container cannot be recreated as it is: "+why+".", "detail", why))
	}
	if l.version, l.known = core.KnownHeadscale(c.Image); !l.known {
		l.problems = append(l.problems, reason("unknown_image", "Its image "+spec.Image+" is not one Berth has verified ("+core.HeadscaleVersion+" is the newest that is).", "image", spec.Image))
	}
	if len(no)+len(more) > 0 {
		return l, nil // its files cannot be judged
	}
	for _, p := range spec.Ports {
		if a, err := netip.ParseAddr(p.HostIP); err == nil && meshAddr(a) {
			l.problems = append(l.problems, reason("mesh_address_port", "Port "+p.Container+" is published on the mesh address "+p.HostIP+": Headscale would wait for the network it provides itself after a reboot. Publish it on 127.0.0.1.", "address", p.HostIP))
		}
	}
	if serveArg(slices.Concat(spec.Entrypoint, spec.Cmd)) < 0 {
		l.problems = append(l.problems, reason("unsupported_container", "The container cannot be recreated as it is: its command is not \"serve\".", "detail", `its command is not "serve"`))
	}
	if l.cfg, err = readSettings(spec); err != nil {
		l.problems = append(l.problems, reason("check_failed", "The check failed: "+err.Error()+".", "detail", err.Error()))
		return l, nil
	}
	if l.ep, err = endpointOf(spec, l.cfg); err != nil {
		l.problems = append(l.problems, reason("unsupported_container", "The container cannot be recreated as it is: "+err.Error()+".", "detail", err.Error()))
	}
	if l.cfg.Database != "sqlite" {
		l.problems = append(l.problems, reason("not_sqlite", "Its database is not SQLite."))
	}
	if l.cfg.PolicyMode != "database" {
		l.problems = append(l.problems, reason("policy_not_database", "Its policy is kept in a file (policy.mode is not \"database\"), so the panel cannot maintain it."))
	}
	files := map[string]string{"noise.private_key_path": l.cfg.NoiseKey}
	if l.cfg.Database == "sqlite" {
		files["database.sqlite.path"] = l.cfg.DBPath
	}
	if l.cfg.DERPKey != "" {
		files["derp.server.private_key_path"] = l.cfg.DERPKey
	}
	for _, key := range slices.Sorted(mapKeys(files)) {
		host, _, ok := hostPath(spec, files[key])
		if files[key] == "" || !ok {
			l.problems = append(l.problems, reason("paths_outside_mounts", "Its "+key+" is not in a mounted host directory.", "setting", key))
			continue
		}
		// A missing key is not an error to Headscale: it makes a new one, and every node
		// would have to join again.
		if st, err := os.Lstat(host); err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			l.problems = append(l.problems, reason("key_missing", "The file of "+key+" is missing on the host.", "setting", key))
		}
	}
	if raw, err := readMounted(spec, l.cfg.NoiseKey); err == nil {
		l.noise = l.host(l.cfg.NoiseKey)
		if l.pubKey, err = noisePublicKey(raw); err != nil {
			l.problems = append(l.problems, reason("check_failed", "The check failed: "+err.Error()+".", "detail", err.Error()))
		}
	}
	return l, nil
}

func mapKeys(m map[string]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func serveArg(argv []string) int { return slices.Index(argv, "serve") }

// Describe changes nothing.
func (h *Helper) Describe(ctx context.Context) (*Description, error) {
	if err := h.defaults(); err != nil {
		return nil, err
	}
	d := &Description{Container: h.Container, Problems: []Reason{}, Operation: h.status()}
	l, err := h.look(ctx, h.Container)
	if errors.Is(err, ErrNoContainer) {
		return d, nil
	}
	if err != nil {
		return nil, err
	}
	d.Found, d.Running, d.Image, d.Version, d.Known = true, l.running(), l.spec.Image, l.version, l.known
	d.Fingerprint, d.Labelled, d.ServerURL, d.Endpoint, d.PublicKey, d.DataBytes = l.fingerprint(), l.spec.Managed, l.cfg.ServerURL, l.ep, l.pubKey, l.size
	d.Problems = append(d.Problems, l.problems...)
	if l.cfg.TLSCert != "" {
		_, single, _ := hostPath(l.spec, l.cfg.TLSCert)
		_, singleKey, _ := hostPath(l.spec, l.cfg.TLSKey)
		d.CertSingleFile = single || singleKey
		if raw, err := readMounted(l.spec, l.cfg.TLSCert); err == nil {
			if leaf, err := parseLeaf(raw); err == nil {
				d.CertDisk = certInfo(leaf)
			}
		}
	}
	if d.Running && l.ep.Addr != "" {
		if a, _ := h.Probe(ctx, l.ep); a.Leaf != nil {
			d.CertServed = certInfo(a.Leaf)
		}
	}
	d.Previous = h.previous(ctx)
	return d, nil
}

// previous is the container kept for a rollback (nil: none, or its time is over).
func (h *Helper) previous(ctx context.Context) *Previous {
	c, err := h.Docker.Inspect(ctx, PreviousName(h.Container))
	if err != nil || c.State == nil {
		return nil
	}
	v, known := core.KnownHeadscale(c.Image)
	at, err := time.Parse(time.RFC3339Nano, c.State.FinishedAt)
	if !known || err != nil {
		return nil
	}
	return &Previous{Version: strings.TrimPrefix(v, "v"), Until: at.Add(KeepPrevious).UTC()}
}
