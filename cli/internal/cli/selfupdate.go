package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	minisign "github.com/jedisct1/go-minisign"
)

// currentVersion is the running CLI's release tag ("dev" for a local build); Run sets it.
var currentVersion = "dev"

// releasePublicKey verifies SHA256SUMS.minisig; it is the key the panel's updater trusts
// (internal/panel/updates.ReleasePublicKey). Both vars may be overridden via -ldflags -X.
var (
	releasePublicKey  = "RWSOvdkU1aPNoMMiHBmB3ukc7m7vwfpU3V0iROFdY+jbfq7Gzku/kbkK"
	defaultReleaseURL = "https://releases.evumi.dev/berth"
)

// Test seams.
var (
	updateTransport http.RoundTripper
	executablePath  = os.Executable
)

var releaseTag = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)(-[0-9A-Za-z.-]+)?$`)

type releaseManifest struct {
	Schema     int    `json:"schema"`
	Prerelease bool   `json:"prerelease"`
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Assets     []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

// releaseSource is the public release address and a client that never leaves its host.
func releaseSource() (*http.Client, string, error) {
	source := os.Getenv("BERTH_UPDATE_RELEASE_URL")
	if source == "" {
		source = defaultReleaseURL
	}
	u, urlErr := url.Parse(source)
	if urlErr != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, "", errors.New("public release source must be an HTTPS URL without credentials, query or fragment")
	}
	h := &http.Client{Transport: updateTransport, Timeout: 10 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || req.URL.Scheme != "https" || (req.URL.Host != u.Host || req.URL.User != nil) {
			return errors.New("refusing redirect")
		}
		req.Header.Del("Authorization")
		req.Header.Del("Cookie")
		return nil
	}}
	return h, source, nil
}

// pinnedCLI names the release a CI job downloads: the running version, or the latest for a
// development build. The checksums are verified against the release key here, so the job only
// has to compare them.
func pinnedCLI(ctx context.Context) (cliRelease, error) {
	h, source, err := releaseSource()
	if err != nil {
		return cliRelease{}, err
	}
	r := cliRelease{base: strings.TrimRight(source, "/"), tag: currentVersion}
	if !releaseTag.MatchString(r.tag) {
		b, err := publicGet(ctx, h, source, "latest.json", 1<<20)
		if err != nil {
			return cliRelease{}, err
		}
		var rel releaseManifest
		if json.Unmarshal(b, &rel) != nil || !releaseTag.MatchString(rel.TagName) {
			return cliRelease{}, errors.New("release source returned an unexpected release")
		}
		r.tag = rel.TagName
	}
	sums, err := publicGet(ctx, h, source, r.tag+"/SHA256SUMS", 1<<20)
	if err != nil {
		return cliRelease{}, err
	}
	sig, err := publicGet(ctx, h, source, r.tag+"/SHA256SUMS.minisig", 64<<10)
	if err != nil {
		return cliRelease{}, err
	}
	if err := verifySignature(releasePublicKey, r.tag, sums, sig); err != nil {
		return cliRelease{}, err
	}
	if r.amd64, err = sumFor(sums, "berth-linux-amd64"); err != nil {
		return cliRelease{}, err
	}
	r.arm64, err = sumFor(sums, "berth-linux-arm64")
	return r, err
}

// selfUpdate installs the latest (or the named) signed CLI release over the running binary:
// the release's SHA256SUMS must verify against the release public key and the downloaded
// binary must match its listed checksum, or nothing is installed. It is `berth self-update`;
// `berth update` is the panel and agent updater.
func selfUpdate(ctx context.Context, check bool, version string, out, errOut io.Writer) error {
	if version != "" && !releaseTag.MatchString(version) {
		return errors.New("--version must be a release tag such as v0.0.40")
	}
	h, source, err := releaseSource()
	if err != nil {
		return err
	}
	path := "latest.json"
	if version != "" {
		path = version + "/release.json"
	}
	var rel releaseManifest
	b, err := publicGet(ctx, h, source, path, 1<<20)
	if err != nil {
		return err
	}
	if json.Unmarshal(b, &rel) != nil || !releaseTag.MatchString(rel.TagName) || rel.Draft {
		return errors.New("release source returned an unexpected release")
	}
	if version != "" && rel.TagName != version || (rel.Schema != 1 || version == "" && (rel.Prerelease || strings.Contains(rel.TagName, "-"))) {
		return errors.New("release manifest version or channel mismatch")
	}
	newer := newerVersion(rel.TagName, currentVersion)
	if check {
		if newer {
			fmt.Fprintf(out, "%s is available (installed: %s). Run berth self-update.\n", rel.TagName, currentVersion)
		} else {
			fmt.Fprintf(out, "berth %s is up to date (release %s).\n", currentVersion, rel.TagName)
		}
		return nil
	}
	// An explicit --version may also go back to an older release.
	if rel.TagName == currentVersion || (version == "" && !newer) {
		fmt.Fprintf(out, "berth %s is up to date.\n", currentVersion)
		return nil
	}

	if exe, err := executablePath(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(real)), "INSTALL_RECEIPT.json")); err == nil {
				return errors.New("this CLI is managed by Homebrew; run brew upgrade evumi/berth/cli")
			}
		}
	}

	name := "berth-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	checkAsset := func(n string, limit int64) error {
		for _, a := range rel.Assets {
			if a.Name != n {
				continue
			}
			if a.Size > limit {
				return fmt.Errorf("release file %s is larger than expected", n)
			}
			if a.Size <= 0 {
				return errors.New("release asset has invalid size")
			}
			return nil
		}
		return fmt.Errorf("release %s has no %s", rel.TagName, n)
	}
	if err := checkAsset("SHA256SUMS", 1<<20); err != nil {
		return err
	}
	if err := checkAsset("SHA256SUMS.minisig", 64<<10); err != nil {
		return fmt.Errorf("%w; unsigned releases are not installed", err)
	}
	var (
		sums, sig     []byte
		sumsErr, sErr error
		wg            sync.WaitGroup
	)
	wg.Go(func() { sums, sumsErr = publicGet(ctx, h, source, rel.TagName+"/SHA256SUMS", 1<<20) })
	wg.Go(func() { sig, sErr = publicGet(ctx, h, source, rel.TagName+"/SHA256SUMS.minisig", 64<<10) })
	wg.Wait()
	if sumsErr != nil {
		return sumsErr
	}
	if sErr != nil {
		return fmt.Errorf("%w; unsigned releases are not installed", sErr)
	}
	if err := verifySignature(releasePublicKey, rel.TagName, sums, sig); err != nil {
		return err
	}
	want, err := sumFor(sums, name)
	if err != nil {
		return err
	}
	if err := checkAsset(name, 256<<20); err != nil {
		return err
	}
	fmt.Fprintf(errOut, "Downloading %s %s...\n", name, rel.TagName)
	if err := downloadAndReplaceExecutable(ctx, h, source, rel.TagName+"/"+name, 256<<20, want); err != nil {
		return err
	}
	fmt.Fprintf(out, "Updated berth %s -> %s\n", currentVersion, rel.TagName)
	return nil
}

// downloadAndReplaceExecutable streams the release binary directly into a temp file next to the
// running executable while hashing via io.TeeReader, keeping peak RAM bounded to ~128 KiB.
func downloadAndReplaceExecutable(ctx context.Context, h *http.Client, source, path string, limit int64, wantSHA string) error {
	exe, err := executablePath()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	tmp, err := os.CreateTemp(dir, ".berth-update-*")
	if err != nil {
		return fmt.Errorf("cannot write next to %s; reinstall it manually or run with permission to replace it", exe)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(source, "/")+"/"+path, nil)
	if err != nil {
		_ = tmp.Close()
		return errors.New("invalid public release URL")
	}
	req.Header.Set("User-Agent", "berth-cli")
	res, err := h.Do(req)
	if err != nil {
		_ = tmp.Close()
		return errors.New("could not reach public release source")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		_ = tmp.Close()
		return fmt.Errorf("public release source returned HTTP %d", res.StatusCode)
	}

	hasher := sha256.New()
	bw := bufio.NewWriterSize(tmp, 128<<10)
	n, err := io.Copy(bw, io.TeeReader(io.LimitReader(res.Body, limit+1), hasher))
	if err != nil {
		_ = tmp.Close()
		return errors.New("public release download interrupted")
	}
	if n > limit {
		_ = tmp.Close()
		return errors.New("release file is larger than expected")
	}
	if err := bw.Flush(); err != nil {
		_ = tmp.Close()
		return err
	}
	if hex.EncodeToString(hasher.Sum(nil)) != wantSHA {
		_ = tmp.Close()
		return errors.New("the downloaded binary does not match the signed checksum; nothing was installed")
	}
	if err := tmp.Chmod(0o755); err != nil && runtime.GOOS != "windows" {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		// A running .exe cannot be overwritten but can be renamed.
		old := exe + ".old"
		_ = os.Remove(old)
		if err := os.Rename(exe, old); err != nil {
			return err
		}
		if err := os.Rename(tmpName, exe); err != nil {
			_ = os.Rename(old, exe)
			return err
		}
		cleanup = false
		return nil
	}
	if err := os.Rename(tmpName, exe); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func publicGet(ctx context.Context, h *http.Client, source, path string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(source, "/")+"/"+path, nil)
	if err != nil {
		return nil, errors.New("invalid public release URL")
	}
	req.Header.Set("User-Agent", "berth-cli")
	res, err := h.Do(req)
	if err != nil {
		return nil, errors.New("could not reach public release source")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("public release source returned HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, errors.New("public release download interrupted")
	}
	if int64(len(b)) > limit {
		return nil, errors.New("release file is larger than expected")
	}
	return b, nil
}

func verifySignature(publicKey, tag string, data, sig []byte) error {
	pk, err := minisign.NewPublicKey(publicKey)
	if err != nil {
		return errors.New("release public key is invalid")
	}
	s, err := minisign.DecodeSignature(string(sig))
	if err != nil {
		return errors.New("release signature is malformed; nothing was installed")
	}
	if ok, err := pk.Verify(data, s); !ok || err != nil {
		return errors.New("release signature does not verify; nothing was installed")
	}
	wantComment := "berth " + tag + " SHA256SUMS"
	gotComment := strings.TrimPrefix(s.TrustedComment, "trusted comment: ")
	if tag == "" || gotComment != wantComment {
		return errors.New("release signature does not match the advertised version; nothing was installed")
	}
	return nil
}

var sumLine = regexp.MustCompile(`^([a-f0-9]{64}) [ *]([A-Za-z0-9._-]+)$`)

func sumFor(sums []byte, name string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		m := sumLine.FindStringSubmatch(strings.TrimRight(sc.Text(), "\r"))
		if m != nil && m[2] == name {
			return m[1], nil
		}
	}
	return "", fmt.Errorf("SHA256SUMS does not list %s", name)
}

// newerVersion reports whether tag is a later release than current. A development build
// ("dev" or anything that is not a tag) is always older.
func newerVersion(tag, current string) bool {
	t, c := releaseTag.FindStringSubmatch(tag), releaseTag.FindStringSubmatch(current)
	if t == nil {
		return false
	}
	if c == nil {
		return true
	}
	for i := 1; i <= 3; i++ {
		a, _ := strconv.Atoi(t[i])
		b, _ := strconv.Atoi(c[i])
		if a != b {
			return a > b
		}
	}
	// Same version: a release beats its own prerelease.
	return t[4] == "" && c[4] != ""
}
