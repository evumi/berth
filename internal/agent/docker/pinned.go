package docker

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/core"
)

// Berth's own pinned platform images (core.PlatformImage: the HAProxy, PgBouncer and ProxySQL
// proxies) are public and named by their content digest, so a copy already in the node's store
// is that image and the registry adds nothing. Asking it anyway (Docker resolves a digest
// reference against the registry even when the image is present) turned a node that cannot
// reach Docker Hub into a failed deployment although the image was there. Tenant images keep
// going to the registry (PullLedger).

// nodeArch is the node's architecture (the agent runs on the node it manages); a copy of a
// pinned image built for another one is never used (tests override it).
var nodeArch = runtime.GOARCH

// localImage is an image of the node's store as ImageList reports it.
type localImage struct {
	ID          string
	RepoDigests []string
}

// pinnedStore is what findPinned needs from the image store.
type pinnedStore interface {
	inspectImage(ctx context.Context, image string) (id string, labels map[string]string, found bool, err error)
	// imagePlatform is the OS and architecture of a local image (its config's).
	imagePlatform(ctx context.Context, image string) (os, arch string, found bool, err error)
	listImages(ctx context.Context) ([]localImage, error)
}

// findPinned looks for platform image in the node's store without the registry, built for the
// node's platform: under its own reference, under another name with the same repo digest
// (pulled through a mirror), or with the pinned index's id or one of the content ids of the
// node's platform (core.PinnedImageIDs: loaded with docker load, which keeps no repo digest).
// Only content that is provably the pinned digest counts: a tag, or a name without the digest,
// never does. ref is what a container is created from: image itself, or the local image id.
// found is false for any other image, and for a copy built for another platform (the registry
// then supplies the right one).
func findPinned(ctx context.Context, st pinnedStore, image string) (ref string, found bool, err error) {
	if !core.PlatformImage(image) {
		return "", false, nil
	}
	ok, err := nodePlatform(ctx, st, image)
	if err != nil || ok {
		return image, ok, err
	}
	n, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return "", false, err
	}
	c, isCanonical := n.(reference.Canonical)
	if !isCanonical {
		return "", false, nil
	}
	suffix := "@" + c.Digest().String()
	ids := append([]string{core.PinnedIndexID(image)}, core.PinnedImageIDs(image, nodeArch)...)
	imgs, err := st.listImages(ctx)
	if err != nil {
		return "", false, err
	}
	for _, im := range imgs {
		if !slices.Contains(ids, im.ID) && !slices.ContainsFunc(im.RepoDigests, func(d string) bool { return strings.HasSuffix(d, suffix) }) {
			continue
		}
		if ok, err := nodePlatform(ctx, st, im.ID); err == nil && ok {
			return im.ID, true, nil
		}
	}
	return "", false, nil
}

// nodePlatform reports whether the local image ref exists and is built for the node's platform.
func nodePlatform(ctx context.Context, st pinnedStore, ref string) (bool, error) {
	os, arch, found, err := st.imagePlatform(ctx, ref)
	if err != nil || !found {
		return false, err
	}
	return os == "linux" && arch == nodeArch, nil
}

// pinnedLocal reports whether a local image is a copy of one of the pinned platform images (any
// platform): node cleanup keeps it although no container uses it, since an offline node got it
// by docker load or a mirror and cannot get it back from the registry.
func pinnedLocal(im localImage) bool {
	for _, image := range core.PlatformImages {
		if im.ID == core.PinnedIndexID(image) || slices.Contains(core.PinnedImageIDs(image, ""), im.ID) {
			return true
		}
		suffix := "@" + core.PinnedIndexID(image)
		if slices.ContainsFunc(im.RepoDigests, func(d string) bool { return strings.HasSuffix(d, suffix) }) {
			return true
		}
	}
	return false
}

func (c cliImages) listImages(ctx context.Context) ([]localImage, error) {
	return listLocalImages(ctx, c.r.cli)
}

func (c cliImages) imagePlatform(ctx context.Context, image string) (string, string, bool, error) {
	return inspectPlatform(ctx, c.r.cli, image)
}

func listLocalImages(ctx context.Context, cli *client.Client) ([]localImage, error) {
	res, err := cli.ImageList(ctx, client.ImageListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list images: %w", err)
	}
	out := make([]localImage, 0, len(res.Items))
	for _, s := range res.Items {
		out = append(out, localImage{ID: s.ID, RepoDigests: s.RepoDigests})
	}
	return out, nil
}

func inspectPlatform(ctx context.Context, cli *client.Client, image string) (string, string, bool, error) {
	ins, err := cli.ImageInspect(ctx, image)
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return "", "", false, nil
		}
		return "", "", false, fmt.Errorf("inspect image: %w", err)
	}
	return ins.Os, ins.Architecture, true, nil
}

// clientImages adapts a bare moby client (eastwest's envproxies) to pinnedStore.
type clientImages struct{ cli *client.Client }

func (c clientImages) inspectImage(ctx context.Context, image string) (string, map[string]string, bool, error) {
	ins, err := c.cli.ImageInspect(ctx, image)
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return "", nil, false, nil
		}
		return "", nil, false, fmt.Errorf("inspect image: %w", err)
	}
	return ins.ID, nil, true, nil
}

func (c clientImages) imagePlatform(ctx context.Context, image string) (string, string, bool, error) {
	return inspectPlatform(ctx, c.cli, image)
}

func (c clientImages) listImages(ctx context.Context) ([]localImage, error) {
	return listLocalImages(ctx, c.cli)
}

// FindPinnedImage is findPinned for a bare client: the reference to create a container of the
// platform image from, if the node has it for its platform.
func FindPinnedImage(ctx context.Context, cli *client.Client, image string) (ref string, found bool, err error) {
	return findPinned(ctx, clientImages{cli}, image)
}
