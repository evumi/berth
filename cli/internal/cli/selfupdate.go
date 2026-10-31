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
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	minisign "github.com/jedisct1/go-minisign"
)

// currentVersion is the running CLI's release tag ("dev" for a local build); Run sets it.
var currentVersion = "dev"

// releasePublicKey verifies SHA256SUMS.minisig; it is the key the panel's updater trusts
// (internal/panel/updates.ReleasePublicKey).
var releasePublicKey = "RWSOvdkU1aPNoMMiHBmB3ukc7m7vwfpU3V0iROFdY+jbfq7Gzku/kbkK"

// Test seams.
var (
	githubAPI      = "https://api.github.com"
	releaseRepo    = "evumi/berth"
	executablePath = os.Executable
)

var releaseTag = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)(-[0-9A-Za-z.-]+)?$`)

type ghRelease struct {
	TagName string `json:"tag_name"`
	Draft   bool   `json:"draft"`
	Assets  []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

// selfUpdate installs the latest (or the named) signed CLI release over the running binary:
// the release's SHA256SUMS must verify against the release public key and the downloaded
// binary must match its listed checksum, or nothing is installed. It is `berth self-update`;
// `berth update` is the panel and agent updater.
func selfUpdate(ctx context.Context, check bool, version string, out, errOut io.Writer) error {
	if version != "" && !releaseTag.MatchString(version) {
		return errors.New("--version must be a release tag such as v0.0.40")
	}
	// GitHub tokens come only from the environment (private repositories need one).
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		token = os.Getenv("GH_TOKEN")
	}
	gh := &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		// Asset downloads redirect to GitHub's storage; Go drops Authorization on the way.
		if len(via) >= 5 || req.URL.Scheme != "https" {
			return errors.New("refusing redirect")
		}
		return nil
	}}
	path := "/repos/" + releaseRepo + "/releases/latest"
	if version != "" {
		path = "/repos/" + releaseRepo + "/releases/tags/" + version
	}
	var rel ghRelease
	b, err := ghGet(ctx, gh, token, path, "application/vnd.github+json", 1<<20)
	if err != nil {
		return err
	}
	if json.Unmarshal(b, &rel) != nil || !releaseTag.MatchString(rel.TagName) || rel.Draft {
		return errors.New("GitHub returned an unexpected release")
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

	name := "berth-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	download := func(n string, limit int64) ([]byte, error) {
		for _, a := range rel.Assets {
			if a.Name != n {
				continue
			}
			if a.Size > limit {
				return nil, fmt.Errorf("release file %s is larger than expected", n)
			}
			return ghGet(ctx, gh, token, "/repos/"+releaseRepo+"/releases/assets/"+strconv.FormatInt(a.ID, 10), "application/octet-stream", limit)
		}
		return nil, fmt.Errorf("release %s has no %s", rel.TagName, n)
	}
	sums, err := download("SHA256SUMS", 1<<20)
	if err != nil {
		return err
	}
	sig, err := download("SHA256SUMS.minisig", 64<<10)
	if err != nil {
		return fmt.Errorf("%w; unsigned releases are not installed", err)
	}
	if err := verifySignature(releasePublicKey, sums, sig); err != nil {
		return err
	}
	want, err := sumFor(sums, name)
	if err != nil {
		return err
	}
	fmt.Fprintf(errOut, "Downloading %s %s...\n", name, rel.TagName)
	bin, err := download(name, 256<<20)
	if err != nil {
		return err
	}
	got := sha256.Sum256(bin)
	if hex.EncodeToString(got[:]) != want {
		return errors.New("the downloaded binary does not match the signed checksum; nothing was installed")
	}
	if err := replaceExecutable(bin); err != nil {
		return err
	}
	fmt.Fprintf(out, "Updated berth %s -> %s\n", currentVersion, rel.TagName)
	return nil
}

func ghGet(ctx context.Context, h *http.Client, token, path, accept string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", githubAPI+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "berth-cli")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := h.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not reach GitHub")
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == 404 && token == "":
		return nil, errors.New("GitHub returned 404; for a private repository set GITHUB_TOKEN to a token that can read its releases")
	case res.StatusCode == 401 || res.StatusCode == 403 || res.StatusCode == 404:
		return nil, fmt.Errorf("GitHub returned HTTP %d; check GITHUB_TOKEN and the release", res.StatusCode)
	case res.StatusCode != 200:
		return nil, fmt.Errorf("GitHub returned HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, errors.New("download interrupted")
	}
	if int64(len(b)) > limit {
		return nil, errors.New("release file is larger than expected")
	}
	return b, nil
}

func verifySignature(publicKey string, data, sig []byte) error {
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

// replaceExecutable swaps the running binary for bin atomically (rename within the directory).
func replaceExecutable(bin []byte) error {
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
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(bin); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil && runtime.GOOS != "windows" {
		tmp.Close()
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
		if err := os.Rename(tmp.Name(), exe); err != nil {
			_ = os.Rename(old, exe)
			return err
		}
		return nil
	}
	return os.Rename(tmp.Name(), exe)
}
