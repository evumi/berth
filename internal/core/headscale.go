package core

import (
	"slices"
	"strconv"
	"strings"
)

// HeadscaleVersion is the Headscale Berth installs and upgrades to, HeadscaleImage its image.
// Raise them together with TailscaleVersion, docs/DEPLOYMENT.md and
// internal/panel/mesh/mesh_docker_test.go. A new version enters headscaleImages only after its
// schema.sql and migrations were compared with every older one listed: a rollback starts the
// old version on the database the new one wrote.
const (
	HeadscaleVersion = "0.29.9"
	HeadscaleImage   = "headscale/headscale:0.29.9@sha256:283bc78297214ae91da36c90ac0ee71c81a98afc2d47e0f4bd1eecde049ae1c8"
)

const (
	// HeadscaleLabel marks a Headscale container Berth created and manages. Never
	// "berth.system": uninstall.sh removes those containers although data is kept.
	HeadscaleLabel        = "berth.headscale"
	HeadscaleLabelManaged = "managed"
	// HeadscaleMoveLabel is on a Headscale container that a panel move created.
	HeadscaleMoveLabel = "berth.panel-move"
	// HeadscaleContainer is the container name the deployment guide gives.
	HeadscaleContainer = "berth-headscale"
	// HeadscaleFirstMixed is the first Headscale under which Tailscale clients from
	// TailscaleNewHandshake on and older ones reach each other (juanfont/headscale#3724).
	HeadscaleFirstMixed = "0.29.8"
	// HeadscaleFirstPatched is the first 0.29 release with the known security fixes.
	HeadscaleFirstPatched = "0.29.7"
	// HeadscaleUnsupported is the first version whose database cannot go back.
	HeadscaleUnsupported  = "0.30.0"
	TailscaleNewHandshake = "1.106.0"
	// TailscaleOldest is the oldest client Headscale 0.29 serves.
	TailscaleOldest = "1.80.0"
)

type headscaleImage struct {
	version, index string
	platforms      []pinnedPlatform
}

// headscaleImages are the Headscale images Berth takes over and upgrades from, oldest first.
// A container is judged by its image id: a panel move creates it from an id, so its configured
// name can be "sha256:…", and the id is the index, the manifest or the config depending on
// the node's image store.
var headscaleImages = []headscaleImage{
	{"0.29.6", "sha256:cabe84f0699913dbca9320f0883dca7565dd08df3c5be29edfabbebeff763966", []pinnedPlatform{
		{"amd64", "sha256:d080ca49bf379cc8d6b8df07f0d11d7fb3d11812965a09c2c3a1acfb3c6e6130", "sha256:e0618b532af88183cd6e773038571f4ddc73f1a6d1be668ba12a207989130130"},
		{"arm64", "sha256:8c89809526c15c1c0ff4a49cc205e0f7d9b9fe2533f476eabdb2a95363a2f08a", "sha256:3e45aff1d231129ce7fd431d0d3a1e938d188dd26fcf95889cbb372fdec0eceb"},
	}},
	{"0.29.7", "sha256:11f81665e842809db9fe3006a38c56a66e968baa5abd4bac498e86445572b970", []pinnedPlatform{
		{"amd64", "sha256:4f36e125a41713eedc98a7baa5ab6849fd8c4f769281d832997eb2e59d7ace37", "sha256:b3b28401486c0afe69b54757ba456c294eab0de55a5468155eb76724a4e82fc4"},
		{"arm64", "sha256:8f64e19972c001efa48be48a9d81a2f86c4f239767ee3ffd50de119b01fe96f1", "sha256:bafb6b3f08d76f957bf1ba06e25455eea6ffd494f4ce3874f9107ca31f72b105"},
	}},
	{"0.29.8", "sha256:f549a444481d7ab0ad8b506a7ee43cadb00001a20fbaec34b56f8ccb136735e0", []pinnedPlatform{
		{"amd64", "sha256:89c0e4af252427fbc5b36c06dd0cdfe7c0eec660005fd3a80fe3331d78f5568b", "sha256:0ffe4c8a1cbd2d9b7df111702c6b9b7773aa09f4249059fe571f26245d173a05"},
		{"arm64", "sha256:0083ca72eb558f55f79d40bcb2a63d9bd287b8618ccef20bf1e180697d175b25", "sha256:f57e30553edd7411a8c08b5f7d1256bab95563e8a4f22a494486ccc86b27a560"},
	}},
	{HeadscaleVersion, "sha256:283bc78297214ae91da36c90ac0ee71c81a98afc2d47e0f4bd1eecde049ae1c8", []pinnedPlatform{
		{"amd64", "sha256:1e8873edc03e37f5051ba48a3da16d80113d1cb1b5f0100f120c47f8d2a4aaff", "sha256:573a87541460527110c85a2000388c0809ac27e359c3c2c73acb27009c6764d2"},
		{"arm64", "sha256:dddef45778f2d9e99b7a1590fed3c0525bac4d8aa50ba152fd39d8f1cfedd5cc", "sha256:18df2270441fd8ddd4a29e0231d1bc57774d3af1fab15b2eea30e4eecc5110dd"},
	}},
}

// KnownHeadscale is the version of the Headscale image with this local image id ("", false: not
// one Berth has verified).
func KnownHeadscale(imageID string) (string, bool) {
	for _, h := range headscaleImages {
		if imageID == h.index && imageID != "" {
			return h.version, true
		}
		for _, p := range h.platforms {
			if imageID == p.manifest || imageID == p.config {
				return h.version, true
			}
		}
	}
	return "", false
}

// HeadscaleImageName reports whether an image reference names the official Headscale image.
func HeadscaleImageName(ref string) bool {
	name, _, _ := strings.Cut(ref, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return slices.Contains([]string{"headscale/headscale", "docker.io/headscale/headscale", "ghcr.io/juanfont/headscale"}, name)
}

// ReleaseNumbers reads "v1.104.7-t0a1b2c3" as {1, 104, 7}. ok is false for anything that does
// not start with major.minor.
func ReleaseNumbers(v string) (out [3]int, ok bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+ "); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return out, false
	}
	for i, p := range parts {
		if i == len(out) {
			break
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// ReleaseBefore reports whether version v is older than than; known is false when either
// cannot be read, and then nothing may be concluded.
func ReleaseBefore(v, than string) (before, known bool) {
	a, okA := ReleaseNumbers(v)
	b, okB := ReleaseNumbers(than)
	if !okA || !okB {
		return false, false
	}
	return slices.Compare(a[:], b[:]) < 0, true
}

// HeadscaleImageIDs are the local image ids a copy of a verified version may have.
func HeadscaleImageIDs(version string) []string {
	var out []string
	for _, h := range headscaleImages {
		if h.version == version {
			out = append(out, h.index)
			for _, p := range h.platforms {
				out = append(out, p.manifest, p.config)
			}
		}
	}
	return out
}
