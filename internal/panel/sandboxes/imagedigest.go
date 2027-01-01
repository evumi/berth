package sandboxes

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Bosun machine images are rebuilt whenever Bosun or its agent CLI has a release, and a node that
// has a tag does not ask the registry for it again. Their sandboxes therefore store the digest the
// tag names when it is chosen: the image a machine runs changes only through PATCH, and the
// previous one can be named to go back. Other templates keep their tag, which the warm pool matches.

const (
	bosunImagePrefix   = "ghcr.io/evumi/berth-sandbox-bosun-"
	imageDigestTimeout = 10 * time.Second
	imageManifestKinds = "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, " +
		"application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"
)

var imageDigestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func pinsDigest(tpl core.SandboxTemplate) bool {
	return strings.HasPrefix(tpl.Image, bosunImagePrefix)
}

// isTemplateImage reports whether image is what sandboxes of the built-in template run.
func isTemplateImage(tpl core.SandboxTemplate, image string) bool {
	return image == tpl.Image ||
		pinsDigest(tpl) && strings.Contains(image, "@") && imageRepository(image) == imageRepository(tpl.Image)
}

// pinTemplateImage returns the reference a sandbox of tpl stores. current is the image the sandbox
// has, if any. When the registry does not answer, a sandbox of this template keeps its image and a
// new one gets the tag, which the node may have: neither creating nor waking depends on it.
func (m *Manager) pinTemplateImage(ctx context.Context, tpl core.SandboxTemplate, current string) string {
	if m.imageDigest == nil || !pinsDigest(tpl) {
		return tpl.Image
	}
	ctx, cancel := context.WithTimeout(ctx, imageDigestTimeout)
	defer cancel()
	digest, err := m.imageDigest(ctx, tpl.Image)
	if err == nil && !imageDigestRe.MatchString(digest) {
		err = fmt.Errorf("unexpected digest %q", digest)
	}
	if err == nil {
		return imageRepository(tpl.Image) + "@" + digest
	}
	m.log.Warn("sandbox template image not resolved", "template", tpl.Key, "err", err)
	if isTemplateImage(tpl, current) {
		return current
	}
	return tpl.Image
}

// GHCRImageDigest asks ghcr.io, without credentials, for the digest a tag of a public image names.
func GHCRImageDigest(client *http.Client) func(ctx context.Context, image string) (string, error) {
	return ghcrImageDigest(client, "https://ghcr.io")
}

func ghcrImageDigest(client *http.Client, base string) func(ctx context.Context, image string) (string, error) {
	return func(ctx context.Context, image string) (string, error) {
		name, ok := strings.CutPrefix(image, "ghcr.io/")
		repo, tag, tagged := strings.Cut(name, ":")
		if !ok || !tagged {
			return "", fmt.Errorf("not a ghcr.io tag: %s", image)
		}
		q := url.Values{"service": {"ghcr.io"}, "scope": {"repository:" + repo + ":pull"}}
		var auth struct {
			Token string `json:"token"`
		}
		resp, err := registryCall(ctx, client, http.MethodGet, base+"/token?"+q.Encode(), "")
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&auth); err != nil {
			return "", fmt.Errorf("read the ghcr.io token: %w", err)
		}
		head, err := registryCall(ctx, client, http.MethodHead, base+"/v2/"+repo+"/manifests/"+tag, auth.Token)
		if err != nil {
			return "", err
		}
		defer head.Body.Close()
		return head.Header.Get("Docker-Content-Digest"), nil
	}
}

func registryCall(ctx context.Context, client *http.Client, method, u, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", imageManifestKinds)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s %s: %s", method, req.URL.Path, resp.Status)
	}
	return resp, nil
}
