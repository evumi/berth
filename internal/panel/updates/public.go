package updates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/evumi/berth/internal/selfupdate"
)

// DefaultReleaseURL is the default HTTPS release mirror root; override via -ldflags -X or
// --update-release-url / BERTH_UPDATE_RELEASE_URL.
var DefaultReleaseURL = "https://releases.evumi.dev/berth"

// Public manifests contain names, never download URLs. All bytes come from the
// operator-selected origin; GitHub credentials are never consulted or forwarded.
type publicManifest struct {
	Schema      int       `json:"schema"`
	Tag         string    `json:"tag_name"`
	PublishedAt time.Time `json:"published_at"`
	Prerelease  bool      `json:"prerelease"`
	Body        string    `json:"body"`
	HTMLURL     string    `json:"html_url"`
	Assets      []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

func (c *Client) publicRequest(ctx context.Context, path string, headers http.Header) (*http.Response, error) {
	u, err := url.Parse(c.ReleaseURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, &CheckError{Code: CodeNetwork, Msg: "release source must be an HTTPS URL without credentials, query or fragment"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.ReleaseURL, "/")+"/"+path, nil)
	if err != nil {
		return nil, safeRequestError("release source", err)
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	for k, v := range headers {
		req.Header[k] = append([]string(nil), v...)
	}
	client := *c.HTTP
	client.Jar = nil
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || req.URL.Scheme != "https" || req.URL.Host != u.Host || req.URL.User != nil {
			return errors.New("release redirect outside configured HTTPS origin")
		}
		req.Header.Del("Authorization")
		req.Header.Del("Cookie")
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, safeRequestError("release source", err)
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent && headers.Get("Range") != "" {
		return resp, nil
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound
	}
	return nil, &CheckError{Code: CodeNetwork, Msg: fmt.Sprintf("release source: HTTP %d", resp.StatusCode)}
}

func (c *Client) publicManifest(ctx context.Context, path, tag string) (*Release, error) {
	resp, err := c.publicRequest(ctx, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var doc publicManifest
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMeta+1))
	if err != nil {
		return nil, safeRequestError("release source", err)
	}
	if len(data) > maxMeta || json.Unmarshal(data, &doc) != nil {
		return nil, &CheckError{Code: CodeInvalidManifest, Msg: "release source: malformed manifest"}
	}
	v, ok := selfupdate.Parse(doc.Tag)
	if doc.Schema != 1 || !ok || v.String() != doc.Tag || tag != "" && doc.Tag != tag || doc.Prerelease != v.Prerelease() {
		return nil, &CheckError{Code: CodeInvalidManifest, Msg: "release source: invalid version manifest"}
	}
	r := &Release{Tag: doc.Tag, Prerelease: doc.Prerelease, PublishedAt: doc.PublishedAt, Body: doc.Body, Assets: map[string]Asset{}}
	// This is a display link only; artifact URLs always come from the configured source.
	if u, err := url.Parse(doc.HTMLURL); err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil {
		r.HTMLURL = doc.HTMLURL
	}
	for _, a := range doc.Assets {
		if !publicAssetName(doc.Tag, a.Name) || a.Size <= 0 || a.Size > maxTarball {
			return nil, &CheckError{Code: CodeInvalidManifest, Msg: "release source: invalid asset"}
		}
		if _, exists := r.Assets[a.Name]; exists {
			return nil, &CheckError{Code: CodeInvalidManifest, Msg: "release source: duplicate asset"}
		}
		r.Assets[a.Name] = Asset{Name: a.Name, Size: a.Size, PublicTag: doc.Tag}
	}
	return r, nil
}

func publicAssetName(tag, name string) bool {
	if name == SumsAsset || name == SigAsset || name == "install.sh" {
		return true
	}
	for _, arch := range Archs {
		if name == TarballName(tag, arch) || name == AgentBinary(arch) || name == BuilderBinary(arch) || name == "berth-panel-linux-"+arch || name == "berth-waf-linux-"+arch || name == "berth-moe-linux-"+arch || name == "berth-otel-linux-"+arch {
			return true
		}
	}
	for _, os := range []string{"linux", "darwin", "windows"} {
		for _, arch := range Archs {
			n := "berth-" + os + "-" + arch
			if os == "windows" {
				n += ".exe"
			}
			if name == n {
				return true
			}
		}
	}
	return false
}

func (c *Client) publicLatest(ctx context.Context, prerelease bool) (*Release, error) {
	stable, err := c.publicManifest(ctx, "latest.json", "")
	if err != nil && !errors.Is(err, errNotFound) {
		return nil, err
	}
	if stable != nil && stable.Prerelease {
		return nil, &CheckError{Code: CodeInvalidManifest, Msg: "release source: stable channel contains a prerelease"}
	}
	if prerelease {
		next, err := c.publicManifest(ctx, "next.json", "")
		if err != nil && !errors.Is(err, errNotFound) {
			return nil, err
		}
		if next != nil && (stable == nil || selfupdate.Newer(next.Tag, stable.Tag)) {
			stable = next
		}
	}
	if stable == nil {
		return nil, &CheckError{Code: CodeNotFound, Msg: "release source: no published version"}
	}
	return stable, nil
}
