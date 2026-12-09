package core

import (
	"regexp"
	"strings"
)

// Public images Berth pins by digest and runs as its own proxies (ARCHITECTURE §11, §16b). The
// panel and the agent share these so an agent can recognise them in the node's image store.
const (
	// HAProxyImage is the replicated Redis proxy and the agent's east-west envproxy.
	HAProxyImage = "haproxy:3.4.7-alpine@sha256:2caaf8b1a1ef67f3f1ea9b721f2821675d3ba4500fb518e23884fecb93e8dbaa"
	// PgBouncerImage is the replicated PostgreSQL proxy.
	PgBouncerImage = "edoburu/pgbouncer:v1.26.1-p0@sha256:488422e38cff912895d0d65d8963fcd306e6ac589a724398b6eb8e294e94d624"
	// ProxySQLImage is the replicated MySQL proxy.
	ProxySQLImage = "proxysql/proxysql:3.0.11@sha256:a504b3624312497f493a37426329af8efa044373906b8f9733c111b510285844"
)

// pinnedPlatform is one platform of a pinned index: the content digests a copy of it carries in
// a node's store when it has no repo digest (docker load of a docker save): its platform
// manifest (the image id with the containerd image store) and its image config (the id with the
// classic store). Both are content addresses reachable from the pinned index (each manifest
// hashes to its digest and names that config), so an image with one of these ids is that
// platform's image and no other.
type pinnedPlatform struct {
	arch, manifest, config string
}

// pinnedContent lists the linux/amd64 and linux/arm64 platforms of each pinned index.
var pinnedContent = map[string][]pinnedPlatform{
	HAProxyImage: {
		{"amd64", "sha256:891ff5605861609a37f95f6c28f67bc0cb3d87f2e282d7b008ac7fbc5297bc86", "sha256:6b236cb24314721386ff14142fd328cc49be455d61af87e61905543be78dd7d7"},
		{"arm64", "sha256:eb1ee22f6d77d31700bf3b4989e0bb3b1e0a1ef864102529554838aa9c0a7aa0", "sha256:f554e797d4d19f47977ce2a6561d377af645cc0a5e9dddb55e6fe6f1617d1ca6"},
	},
	PgBouncerImage: {
		{"amd64", "sha256:a26a00a576e248e73230eff35c8fbe77279bf0d8b6550d3007c56ee69287c664", "sha256:7ae05f6dd9045484789377bb2946f049a3bccba7560a38d8575df39babdc969c"},
		{"arm64", "sha256:3e89f38939cf42bb3639563e758a0d6f8a06f674bae790bf50c6415bf54d14ed", "sha256:372757af1b93f214b0f2a2af0e2fc081e19b41edaf652b932be6d927251c8b33"},
	},
	ProxySQLImage: {
		{"amd64", "sha256:097c73ac29503cf0e9082dae9353583d0b0931ad2ea960a189030f2a4a491392", "sha256:965728157a5cad4c2432d1d1aba21753d8b2608b2d2fd637760372bd82579a6f"},
		{"arm64", "sha256:457b24d69ba72b5a53470b2f40f05b679d75ed6694f622fed61591f1535eaa61", "sha256:7ee5799c9a7a0322645c445d3d48c206b057e3f1c0e776d0222cbf850596f5bf"},
	},
}

// PlatformImages are Berth's pinned public platform images.
var PlatformImages = []string{HAProxyImage, PgBouncerImage, ProxySQLImage}

// PlatformImage reports whether image is one of Berth's pinned public platform images. Such an
// image may be used from the node's store without asking the registry: it is public and named
// by its content digest, so no registry access control is bypassed (unlike a tenant's image,
// docker.PullLedger).
func PlatformImage(image string) bool {
	switch image {
	case HAProxyImage, PgBouncerImage, ProxySQLImage:
		return true
	}
	return false
}

// PinnedIndexID is the platform image's index digest: the image id of a copy of it with the
// containerd image store ("" for other images). It names every platform, so a copy found by it
// must still be checked for the node's platform.
func PinnedIndexID(image string) string {
	if !PlatformImage(image) {
		return ""
	}
	_, dg, _ := strings.Cut(image, "@")
	return dg
}

// PinnedImageIDs are the local image ids a copy of the platform image built for arch may have
// (its platform manifest and config, pinnedContent); with arch "" those of every listed
// platform. Empty for other images and other architectures.
func PinnedImageIDs(image, arch string) []string {
	if !PlatformImage(image) {
		return nil
	}
	var out []string
	for _, p := range pinnedContent[image] {
		if arch == "" || p.arch == arch {
			out = append(out, p.manifest, p.config)
		}
	}
	return out
}

// ImageRegistryHost is the registry host an image reference names explicitly, by Docker's
// rule: the first path component is a host only when it contains '.' or ':', is "localhost",
// or has upper-case letters. Otherwise ("acme/postgres:17") Docker pulls from Docker Hub, and
// ok is false: a credential saved for a host "acme" must never be sent with it.
func ImageRegistryHost(image string) (host string, ok bool) {
	first, _, slash := strings.Cut(image, "/")
	if !slash || first == "" {
		return "", false
	}
	if strings.ContainsAny(first, ".:") || first == "localhost" || first != strings.ToLower(first) {
		return first, true
	}
	return "", false
}

var (
	// Docker image reference: [registry[:port]/]path[:tag][@sha256:digest].
	imageRefRe = regexp.MustCompile(`^(?:[a-zA-Z0-9](?:[a-zA-Z0-9.-]*[a-zA-Z0-9])?(?::[0-9]{1,5})?/)?` +
		`[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*` +
		`(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(?:@sha256:[a-f0-9]{64})?$`)
	imageIDRe = regexp.MustCompile(`^(?i:sha256:)?[0-9a-fA-F]+$`)
)

// ValidImageRef reports whether ref is an image reference a service may run. It also refuses
// what Docker would resolve as an image id (sha256:<hex> or a bare hex prefix): an id names
// whatever is in a node's store, including other orgs' images. Digests are accepted only as
// name@sha256:<64 hex>. The API (image services, custom database images) and the template
// loader share it.
func ValidImageRef(ref string) bool {
	return len(ref) <= 255 && imageRefRe.MatchString(ref) && !strings.Contains(ref, "..") && !imageIDRe.MatchString(ref)
}
