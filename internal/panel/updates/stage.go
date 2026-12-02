package updates

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/selfupdate"
)

// Release asset names (.github/workflows/release.yml).
const (
	SumsAsset = "SHA256SUMS"
	SigAsset  = "SHA256SUMS.minisig"
)

// Archs are the architectures a release ships agents for.
var Archs = []string{"amd64", "arm64"}

// TarballName is the control-node archive of a release for one architecture.
func TarballName(tag, arch string) string { return "berth_" + tag + "_linux_" + arch + ".tar.gz" }

// AgentBinary is an agent binary's name, in the release and under /downloads/.
func AgentBinary(arch string) string { return "berth-agent-linux-" + arch }

// BuilderBinary is the on-demand berth-builder binary's name, in the release and under /downloads/.
func BuilderBinary(arch string) string { return "berth-builder-linux-" + arch }

// PluginBinary is the WAF plugin a release archive bundles under plugins/, for an architecture.
func PluginBinary(arch string) string { return "berth-waf-linux-" + arch }

// BundledPluginDir is where a panel keeps the plugins that shipped with the version tag: the
// directory per version means a rollback finds the plugin of the version it runs again.
func BundledPluginDir(dataDir, tag string) string {
	return filepath.Join(dataDir, "plugins", "bundled", tag)
}

const (
	maxTarball = 1 << 30   // the whole archive
	maxBinary  = 512 << 20 // one file inside it
	maxSums    = 1 << 20
)

// Staged is a downloaded, verified and extracted release.
type Staged struct {
	Tag    string
	Dir    string            // <data dir>/updates/<tag>
	Panel    string            // the new berth-panel
	Agents   map[string]string // arch → agent binary
	Builders map[string]string // arch → berth-builder binary (optional for pre-split archives)
	// Plugins: arch → WAF plugin bundled in the archive. Empty for an archive that has none
	// (older releases); the panel then falls back to the signed release download.
	Plugins map[string]string
	Signed  bool
}

// missingAssets lists what the release lacks for a control node of arch.
func missingAssets(r *Release, arch string) []string {
	var out []string
	for _, n := range []string{TarballName(r.Tag, arch), SumsAsset} {
		if _, ok := r.Assets[n]; !ok {
			out = append(out, n)
		}
	}
	return out
}

// downloader is what staging needs from Client.
type downloader interface {
	Download(ctx context.Context, a Asset, w io.Writer, max int64) error
}

type stageOptions struct {
	Release       *Release
	Arch          string
	DataDir       string
	PublicKey     string
	AllowUnsigned bool
	// Step reports progress ("downloading", "verifying").
	Step     func(string)
	Progress func(DownloadProgress)
	// Version runs `<panel> --version` (selfupdate.BinaryVersion).
	Version func(ctx context.Context, bin string) (string, error)
}

// ErrUnsigned means the release has no SHA256SUMS.minisig and the admin did not accept that.
var ErrUnsigned = errors.New("the release is not signed")

// stage downloads the archive and SHA256SUMS, checks the signature and every checksum, and
// extracts the binaries to <data dir>/updates/<tag>/.
func stage(ctx context.Context, dl downloader, o stageOptions) (*Staged, error) {
	if o.Progress != nil {
		ctx = context.WithValue(ctx, downloadProgressKey{}, o.Progress)
	}
	r := o.Release
	if miss := missingAssets(r, o.Arch); len(miss) > 0 {
		return nil, fmt.Errorf("%w: missing %s", ErrPublishing, strings.Join(miss, ", "))
	}
	_, signed := r.Assets[SigAsset]
	if !signed && !o.AllowUnsigned {
		return nil, ErrUnsigned
	}
	dir := filepath.Join(updatesDir(o.DataDir), r.Tag)
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	o.Step("downloading")
	var sums, sig strings.Builder
	if err := dl.Download(ctx, r.Assets[SumsAsset], &sums, maxSums); err != nil {
		return nil, err
	}
	if signed {
		if err := dl.Download(ctx, r.Assets[SigAsset], &sig, maxSums); err != nil {
			return nil, err
		}
	}
	tarName := TarballName(r.Tag, o.Arch)
	tarPath := filepath.Join(dir, tarName)
	f, err := os.OpenFile(tarPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	err = dl.Download(ctx, r.Assets[tarName], f, maxTarball)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	defer os.Remove(tarPath)

	o.Step("verifying")
	// The signature covers SHA256SUMS and binds its trusted comment to r.Tag.
	if signed {
		if err := VerifyReleaseSignature(o.PublicKey, r.Tag, []byte(sums.String()), []byte(sig.String())); err != nil {
			return nil, err
		}
	}
	list, err := ParseSums([]byte(sums.String()))
	if err != nil {
		return nil, err
	}
	if err := checkSum(list, tarName, tarPath); err != nil {
		return nil, err
	}
	st := &Staged{Tag: r.Tag, Dir: dir, Signed: signed, Agents: map[string]string{}, Builders: map[string]string{}, Plugins: map[string]string{}}
	if err := extract(tarPath, dir, r.Tag, o.Arch); err != nil {
		return nil, err
	}
	st.Panel = filepath.Join(dir, "berth-panel")
	// The archive holds the same bytes as the single binaries SHA256SUMS lists.
	if err := checkSum(list, "berth-panel-linux-"+o.Arch, st.Panel); err != nil {
		return nil, err
	}
	for _, a := range Archs {
		p := filepath.Join(dir, "agent-binaries", AgentBinary(a))
		if err := checkSum(list, AgentBinary(a), p); err != nil {
			return nil, err
		}
		st.Agents[a] = p
	}
	for _, a := range Archs {
		p := filepath.Join(dir, "agent-binaries", BuilderBinary(a))
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if err := checkSum(list, BuilderBinary(a), p); err != nil {
			return nil, err
		}
		st.Builders[a] = p
	}
	for _, a := range Archs {
		p := filepath.Join(dir, "plugins", PluginBinary(a))
		if _, err := os.Stat(p); err != nil {
			continue
		}
		// Same rule as the agents: what is in the archive must be what the manifest lists.
		if err := checkSum(list, PluginBinary(a), p); err != nil {
			return nil, err
		}
		st.Plugins[a] = p
	}
	vctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	got, err := o.Version(vctx, st.Panel)
	if err != nil {
		return nil, fmt.Errorf("the new panel binary does not start: %w", err)
	}
	if got != r.Tag {
		return nil, fmt.Errorf("the new panel binary reports version %q, want %q", got, r.Tag)
	}
	return st, nil
}

func checkSum(list map[string]string, name, file string) error {
	want, ok := list[name]
	if !ok {
		return fmt.Errorf("SHA256SUMS does not list %s", name)
	}
	got, err := selfupdate.FileSHA256(file)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("checksum mismatch for %s", name)
	}
	return nil
}

// extract writes the archive's panel and agent binaries into dir. Only those exact entries are
// taken (regular files, size-capped); anything else in the archive is ignored.
func extract(tarPath, dir, tag, arch string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("archive: %w", err)
	}
	defer gz.Close()
	root := "berth_" + tag + "_linux_" + arch
	want := map[string]string{
		root + "/berth-panel": "berth-panel",
		root + "/berth-agent": "berth-agent",
	}
	for _, a := range Archs {
		want[root+"/agent-binaries/"+AgentBinary(a)] = filepath.Join("agent-binaries", AgentBinary(a))
	}
	// Optional: archives from before berth-builder or the WAF plugin were bundled have none.
	optional := map[string]bool{}
	for _, a := range Archs {
		bn := root + "/agent-binaries/" + BuilderBinary(a)
		want[bn] = filepath.Join("agent-binaries", BuilderBinary(a))
		optional[bn] = true
		n := root + "/plugins/" + PluginBinary(a)
		want[n] = filepath.Join("plugins", PluginBinary(a))
		optional[n] = true
	}
	for _, d := range []string{"agent-binaries", "plugins"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return err
		}
	}
	tr := tar.NewReader(gz)
	got := map[string]bool{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("archive: %w", err)
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		dst, ok := want[name]
		if !ok {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("archive: %s is not a regular file", name)
		}
		if h.Size > maxBinary {
			return fmt.Errorf("archive: %s is too large", name)
		}
		tmp, err := selfupdate.WriteFileSync(filepath.Join(dir, filepath.Dir(dst)), ".x-*", tr, 0o755, maxBinary, "")
		if err != nil {
			return fmt.Errorf("archive: %s: %w", name, err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, dst)); err != nil {
			os.Remove(tmp)
			return err
		}
		got[name] = true
	}
	var missing []string
	for n := range want {
		if !got[n] && !optional[n] {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("archive: missing %s", strings.Join(missing, ", "))
	}
	return nil
}
