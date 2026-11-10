package panelmove

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// The panel's image registry (internal/panel/registry) keeps its images in a Docker volume on
// the panel's machine, outside the data directory, so no snapshot carries them. A move copies
// them through the registry's own HTTP API: the old panel serves a read-only view of its
// registry under the move's bearer, the target pushes what its own registry lacks. Blobs are
// content addressed, so a copy that stopped is continued by running it again.

const registryFile = "panel-move.registry" // the old registry's address and credential; never in a backup

// RegistryPath is where the old panel serves its registry's API, read-only, to the target.
const RegistryPath = PathPrefix + "registry"

// RegistryInfo is the panel's own image registry: where it answers and its one credential.
type RegistryInfo struct {
	Addr     string `json:"addr"` // host:port, as the nodes pull from it
	Username string `json:"username"`
	Password string `json:"password"`
}

func writeRegistryInfo(dataDir string, info *RegistryInfo) error {
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dataDir, registryFile), b, 0o600)
}

// readRegistryInfo is the registry of the move in this data directory (nil: none).
func readRegistryInfo(dataDir string) *RegistryInfo {
	b, err := os.ReadFile(filepath.Join(dataDir, registryFile))
	if err != nil {
		return nil
	}
	var info RegistryInfo
	if json.Unmarshal(b, &info) != nil || info.Addr == "" {
		return nil
	}
	return &info
}

// registryProxy forwards a read of the registry API to the old panel's registry, adding its
// credential. The registry's certificate is from the panel CA in the data directory.
func registryProxy(dataDir string, info *RegistryInfo, rest string) (http.Handler, error) {
	if rest != "/v2/" && !strings.HasPrefix(rest, "/v2/") || strings.Contains(rest, "..") {
		return nil, errors.New("not a registry API path")
	}
	pem, err := os.ReadFile(filepath.Join(dataDir, "ca", "ca.crt"))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("panel CA certificate is unreadable")
	}
	target := &url.URL{Scheme: "https", Host: info.Addr}
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.URL.Path, r.Out.URL.RawPath = rest, ""
			r.Out.Host = info.Addr
			r.Out.Header.Del("Authorization")
			r.Out.SetBasicAuth(info.Username, info.Password)
		},
		Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, ResponseHeaderTimeout: time.Minute},
		// A blob is streamed as it arrives, never held.
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "the image registry is unreachable", http.StatusBadGateway)
		},
		ModifyResponse: func(resp *http.Response) error {
			// The registry's own challenge would make the target's client ask for a credential.
			resp.Header.Del("Www-Authenticate")
			return nil
		},
	}, nil
}

// serveRegistry answers a registry read for the target; the caller checked the bearer.
func serveRegistry(w http.ResponseWriter, r *http.Request, dataDir, rest string) {
	info := readRegistryInfo(dataDir)
	if info == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		http.NotFound(w, r)
		return
	}
	h, err := registryProxy(dataDir, info, rest)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h.ServeHTTP(w, r)
}

func bearerOK(r *http.Request, sc *sidecar) bool {
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return subtle.ConstantTimeCompare([]byte(hashHex(bearer)), []byte(sc.AuthHash)) == 1
}

// ---------- the copy ----------

// RegistryEndpoint is one side of a copy: the registry API's base URL (without /v2) and how a
// request to it is authorized.
type RegistryEndpoint struct {
	Base      string
	Client    *http.Client
	Authorize func(*http.Request)
}

// RegistryProgress is how far a copy is; the target reports it in its status.
type RegistryProgress struct {
	// State: "copying", "done", or "failed" (Error says why; the copy is tried again).
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	// Stage is "prep" (before the switch) or "final" (what was built since).
	Stage        string `json:"stage,omitempty"`
	Repositories int    `json:"repositories"`
	Tags         int    `json:"tags"`
	// Copied and Bytes count what this run sent; Skipped the tags the target already had.
	Copied  int   `json:"blobs_copied"`
	Bytes   int64 `json:"bytes_copied"`
	Skipped int   `json:"tags_skipped"`
	// Broken are the images the old registry itself cannot serve whole (a missing blob or
	// manifest, a digest that is not sha256), as "repo:tag: why". They are left behind and
	// the copy goes on: such an image cannot be pulled on the old panel either, and one of
	// them must not hold the move for ever. At most maxBrokenListed are named; BrokenCount
	// counts all.
	Broken      []string `json:"images_left_behind,omitempty"`
	BrokenCount int      `json:"images_left_behind_count,omitempty"`
}

const maxBrokenListed = 50

// errBrokenImage marks what is wrong with an image in the old registry itself. Anything else
// (the target's registry, the connection, the old registry answering 5xx) fails the copy,
// which is then tried again.
var errBrokenImage = errors.New("the image is incomplete in the old registry")

const (
	maxManifest  = 8 << 20
	manifestKind = "application/vnd.docker.distribution.manifest.v2+json, application/vnd.docker.distribution.manifest.list.v2+json, " +
		"application/vnd.oci.image.manifest.v1+json, application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.v1+prettyjws"
)

type registryCopy struct {
	src, dst RegistryEndpoint
	p        RegistryProgress
	report   func(RegistryProgress)
	// done are the manifests (repo@digest) this run already put: an index's children repeat.
	done map[string]bool
}

// SyncRegistry copies every tagged image of src that dst lacks: a tag whose manifest digest
// dst already answers is skipped, a blob dst has is not sent again. Blobs stream from one
// registry to the other, so memory use does not depend on their size. It is safe to run
// again after any failure, and running it again is how a copy is continued.
func SyncRegistry(ctx context.Context, src, dst RegistryEndpoint, report func(RegistryProgress)) (RegistryProgress, error) {
	c := &registryCopy{src: src, dst: dst, report: report, done: map[string]bool{}, p: RegistryProgress{State: "copying"}}
	if c.report == nil {
		c.report = func(RegistryProgress) {}
	}
	repos, err := c.list(ctx, "/v2/_catalog", "repositories")
	if err != nil {
		return c.p, fmt.Errorf("list the registry's repositories: %w", err)
	}
	for _, repo := range repos {
		tags, err := c.list(ctx, "/v2/"+repo+"/tags/list", "tags")
		if err != nil {
			return c.p, fmt.Errorf("list the tags of %s: %w", repo, err)
		}
		c.p.Repositories++
		for _, tag := range tags {
			if err := ctx.Err(); err != nil {
				return c.p, err
			}
			if err := c.tag(ctx, repo, tag); err != nil {
				if !errors.Is(err, errBrokenImage) || ctx.Err() != nil {
					return c.p, fmt.Errorf("copy %s:%s: %w", repo, tag, err)
				}
				c.p.BrokenCount++
				if len(c.p.Broken) < maxBrokenListed {
					c.p.Broken = append(c.p.Broken, repo+":"+tag+": "+err.Error())
				}
				c.report(c.p)
				continue
			}
			c.p.Tags++
			c.report(c.p)
		}
	}
	c.p.State = "done"
	c.report(c.p)
	return c.p, nil
}

func (e RegistryEndpoint) do(ctx context.Context, method, path string, body io.Reader, size int64, h map[string]string) (*http.Response, error) {
	u := path
	if !strings.HasPrefix(path, "http://") && !strings.HasPrefix(path, "https://") {
		u = strings.TrimRight(e.Base, "/") + path
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = size
	}
	for k, v := range h {
		req.Header.Set(k, v)
	}
	if e.Authorize != nil {
		e.Authorize(req)
	}
	cl := e.Client
	if cl == nil {
		cl = http.DefaultClient
	}
	return cl.Do(req)
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

// list reads a paginated listing of the source ("repositories" of the catalog, "tags" of a
// repository). A repository without tags answers 404 or null.
func (c *registryCopy) list(ctx context.Context, path, field string) ([]string, error) {
	var out []string
	last := ""
	for {
		q := path + "?n=200"
		if last != "" {
			q += "&last=" + url.QueryEscape(last)
		}
		resp, err := c.src.do(ctx, http.MethodGet, q, nil, 0, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusNotFound && field == "tags" {
			drain(resp)
			return out, nil
		}
		if resp.StatusCode != http.StatusOK {
			drain(resp)
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		var page map[string]json.RawMessage
		err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&page)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		var items []string
		if raw, ok := page[field]; ok {
			if err := json.Unmarshal(raw, &items); err != nil {
				return nil, err
			}
		}
		out = append(out, items...)
		// The registry names the next page in Link; without one this was the last.
		if len(items) == 0 || resp.Header.Get("Link") == "" {
			return out, nil
		}
		last = items[len(items)-1]
	}
}

// digestOf asks an endpoint which manifest a reference names ("" when it has none).
func digestOf(ctx context.Context, e RegistryEndpoint, repo, ref string) (string, error) {
	resp, err := e.do(ctx, http.MethodHead, "/v2/"+repo+"/manifests/"+ref, nil, 0, map[string]string{"Accept": manifestKind})
	if err != nil {
		return "", err
	}
	drain(resp)
	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Header.Get("Docker-Content-Digest"), nil
	case http.StatusNotFound:
		return "", nil
	}
	return "", fmt.Errorf("HTTP %d", resp.StatusCode)
}

func (c *registryCopy) tag(ctx context.Context, repo, tag string) error {
	want, err := digestOf(ctx, c.src, repo, tag)
	if err != nil {
		return err
	}
	if want == "" {
		return nil // a tag whose manifest was deleted: nothing can pull it on the old panel either
	}
	have, err := digestOf(ctx, c.dst, repo, tag)
	if err != nil {
		return fmt.Errorf("the target's registry: %w", err)
	}
	if have == want {
		c.p.Skipped++
		return nil
	}
	return c.manifest(ctx, repo, tag)
}

// manifest copies what a manifest names (an index's images, an image's config and layers),
// then the manifest itself under ref (a tag, or a digest for an index's child).
func (c *registryCopy) manifest(ctx context.Context, repo, ref string) error {
	resp, err := c.src.do(ctx, http.MethodGet, "/v2/"+repo+"/manifests/"+ref, nil, 0, map[string]string{"Accept": manifestKind})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		drain(resp)
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%w: manifest %s is missing", errBrokenImage, ref)
		}
		return fmt.Errorf("read the manifest: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifest+1))
	resp.Body.Close()
	if err != nil {
		return err
	}
	if len(body) > maxManifest {
		return fmt.Errorf("%w: the manifest is larger than 8 MiB", errBrokenImage)
	}
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if c.done[repo+"@"+digest] && strings.HasPrefix(ref, "sha256:") {
		return nil
	}
	var m struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Layers []struct {
			Digest string   `json:"digest"`
			URLs   []string `json:"urls"`
		} `json:"layers"`
		FSLayers []struct {
			BlobSum string `json:"blobSum"`
		} `json:"fsLayers"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return fmt.Errorf("%w: the manifest cannot be parsed: %v", errBrokenImage, err)
	}
	for _, child := range m.Manifests {
		if err := c.manifest(ctx, repo, child.Digest); err != nil {
			return err
		}
	}
	var blobs []string
	if m.Config.Digest != "" {
		blobs = append(blobs, m.Config.Digest)
	}
	for _, l := range m.Layers {
		if len(l.URLs) == 0 { // a foreign layer is not in any registry
			blobs = append(blobs, l.Digest)
		}
	}
	for _, l := range m.FSLayers {
		blobs = append(blobs, l.BlobSum)
	}
	for _, b := range blobs {
		if err := c.blob(ctx, repo, b); err != nil {
			return fmt.Errorf("blob %s: %w", b, err)
		}
	}
	put, err := c.dst.do(ctx, http.MethodPut, "/v2/"+repo+"/manifests/"+ref, bytes.NewReader(body), int64(len(body)),
		map[string]string{"Content-Type": resp.Header.Get("Content-Type")})
	if err != nil {
		return fmt.Errorf("the target's registry: %w", err)
	}
	drain(put)
	if put.StatusCode != http.StatusCreated && put.StatusCode != http.StatusOK {
		return fmt.Errorf("the target's registry refused the manifest: HTTP %d", put.StatusCode)
	}
	c.done[repo+"@"+digest] = true
	return nil
}

func validDigest(s string) bool {
	hexPart, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(hexPart) != 64 {
		return false
	}
	_, err := hex.DecodeString(hexPart)
	return err == nil
}

// blob sends one blob the target lacks, from the source's response body straight into the
// target's upload. The target's registry verifies the digest, so a blob cut short or altered
// on the way is refused there and sent again; three attempts, then the copy fails (and the
// next run starts at this blob: every earlier one is already there).
func (c *registryCopy) blob(ctx context.Context, repo, digest string) error {
	if !validDigest(digest) {
		return fmt.Errorf("%w: not a sha256 digest", errBrokenImage)
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		if err = c.blobOnce(ctx, repo, digest); err == nil || errors.Is(err, errBrokenImage) {
			return err
		}
	}
	return err
}

func (c *registryCopy) blobOnce(ctx context.Context, repo, digest string) error {
	head, err := c.dst.do(ctx, http.MethodHead, "/v2/"+repo+"/blobs/"+digest, nil, 0, nil)
	if err != nil {
		return fmt.Errorf("the target's registry: %w", err)
	}
	drain(head)
	if head.StatusCode == http.StatusOK {
		return nil
	}
	src, err := c.src.do(ctx, http.MethodGet, "/v2/"+repo+"/blobs/"+digest, nil, 0, nil)
	if err != nil {
		return err
	}
	defer src.Body.Close()
	if src.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: the blob is missing", errBrokenImage)
	}
	if src.StatusCode != http.StatusOK {
		return fmt.Errorf("read the blob: HTTP %d", src.StatusCode)
	}
	if src.ContentLength < 0 {
		return errors.New("the old registry did not say the blob's size")
	}
	start, err := c.dst.do(ctx, http.MethodPost, "/v2/"+repo+"/blobs/uploads/", nil, 0, nil)
	if err != nil {
		return fmt.Errorf("the target's registry: %w", err)
	}
	drain(start)
	loc := start.Header.Get("Location")
	if start.StatusCode != http.StatusAccepted || loc == "" {
		return fmt.Errorf("the target's registry did not open an upload: HTTP %d", start.StatusCode)
	}
	up, err := url.Parse(loc)
	if err != nil {
		return err
	}
	if !up.IsAbs() {
		base, err := url.Parse(strings.TrimRight(c.dst.Base, "/"))
		if err != nil {
			return err
		}
		up = base.ResolveReference(up)
	}
	q := up.Query()
	q.Set("digest", digest)
	up.RawQuery = q.Encode()
	put, err := c.dst.do(ctx, http.MethodPut, up.String(), src.Body, src.ContentLength,
		map[string]string{"Content-Type": "application/octet-stream", "Content-Length": strconv.FormatInt(src.ContentLength, 10)})
	if err != nil {
		return fmt.Errorf("send the blob: %w", err)
	}
	drain(put)
	if put.StatusCode != http.StatusCreated {
		return fmt.Errorf("the target's registry refused the blob: HTTP %d", put.StatusCode)
	}
	c.p.Copied++
	c.p.Bytes += src.ContentLength
	c.report(c.p)
	return nil
}

// ---------- the images' names ----------

// RewriteImages makes the deployments of a restored data directory name the new registry:
// every image the old panel built is recorded as <old registry address>/<org>/<service>:<id>,
// and the new panel only pulls with its registry credential what its own registry address
// names. It runs on the directory before a panel starts on it, like the restore's epoch, and
// changes nothing when run again. It returns how many deployments it renamed.
func RewriteImages(ctx context.Context, dataDir, oldAddr, newAddr string) (int64, error) {
	if oldAddr == "" || newAddr == "" || oldAddr == newAddr {
		return 0, nil
	}
	u := url.URL{Scheme: "file", Path: filepath.Join(dataDir, "berth.db")}
	u.RawQuery = url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(10000)"}}.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return 0, err
	}
	defer db.Close()
	old := oldAddr + "/"
	// substr, not LIKE: an address holds no pattern characters today, and must not become one.
	res, err := db.ExecContext(ctx, `UPDATE deployments SET image = ? || substr(image, ?) WHERE substr(image, 1, ?) = ?`,
		newAddr+"/", len(old)+1, len(old), old)
	if err != nil {
		return 0, fmt.Errorf("rename the deployments' images: %w", err)
	}
	return res.RowsAffected()
}
