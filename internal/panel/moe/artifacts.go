package moe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/evumi/berth/internal/panel/updates"
	"github.com/evumi/berth/internal/selfupdate"
)

func (m *Manager) stage(ctx context.Context, version, arch string) (string, error) {
	name := "berth-moe-linux-" + arch
	dir := filepath.Join(m.c.DataDir, "plugins", "moe", version)
	path := filepath.Join(dir, name)
	client := &updates.Client{ReleaseURL: m.c.ReleaseURL, HTTP: m.c.HTTP}
	rel, err := client.Release(ctx, version)
	if err != nil {
		return "", errors.New("JavaScript release metadata unavailable")
	}
	read := func(name string) ([]byte, error) {
		a, ok := rel.Assets[name]
		if !ok {
			return nil, errors.New("JavaScript signed artifact missing from release")
		}
		var b bytes.Buffer
		if err := client.Download(ctx, a, &b, 1<<20); err != nil {
			return nil, errors.New("JavaScript release verification files unavailable")
		}
		return b.Bytes(), nil
	}
	sums, err := read(updates.SumsAsset)
	if err != nil {
		return "", err
	}
	sig, err := read(updates.SigAsset)
	if err != nil {
		return "", err
	}
	if updates.VerifySignature(m.c.PublicKey, sums, sig) != nil {
		return "", errors.New("JavaScript release signature invalid")
	}
	hashes, err := updates.ParseSums(sums)
	if err != nil || len(hashes[name]) != 64 {
		return "", errors.New("JavaScript checksum absent from signed manifest")
	}
	sum := hashes[name]
	if f, e := os.Open(path); e == nil {
		h := sha256.New()
		_, e = io.Copy(h, io.LimitReader(f, 64<<20+1))
		f.Close()
		if e == nil && hex.EncodeToString(h.Sum(nil)) == sum {
			return sum, nil
		}
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	a, ok := rel.Assets[name]
	if !ok {
		return "", errors.New("this release has no JavaScript plugin")
	}
	f, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = client.Download(ctx, a, f, 64<<20); err != nil {
		return "", errors.New("JavaScript download failed")
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	tmp, err := selfupdate.WriteFileSync(dir, ".verified-*", f, 0600, 64<<20, sum)
	if err != nil {
		return "", errors.New("JavaScript artifact checksum failed")
	}
	if err = os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return sum, nil
}
func (m *Manager) Download(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "HEAD" {
		w.WriteHeader(405)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/downloads/moe/"), "/")
	if len(parts) != 2 || !selfupdate.IsRelease(parts[0]) || (parts[1] != "berth-moe-linux-amd64" && parts[1] != "berth-moe-linux-arm64") {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(m.c.DataDir, "plugins", "moe", parts[0], parts[1]))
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
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, parts[1], st.ModTime(), f)
}
