package core

import (
	"os"
	"strings"
	"testing"
)

func TestKnownHeadscale(t *testing.T) {
	seen := map[string]bool{}
	for _, h := range headscaleImages {
		ids := []string{h.index}
		for _, p := range h.platforms {
			ids = append(ids, p.manifest, p.config)
		}
		for _, id := range ids {
			if seen[id] || len(id) != 71 {
				t.Errorf("%s: digest %q is repeated or malformed", h.version, id)
			}
			seen[id] = true
			if v, ok := KnownHeadscale(id); !ok || v != h.version {
				t.Errorf("KnownHeadscale(%s) = %q, %v", id, v, ok)
			}
		}
	}
	for _, id := range []string{"", "sha256:", "headscale/headscale:0.29.9"} {
		if v, ok := KnownHeadscale(id); ok {
			t.Errorf("KnownHeadscale(%q) = %q", id, v)
		}
	}
	last := headscaleImages[len(headscaleImages)-1]
	if HeadscaleImage != "headscale/headscale:"+HeadscaleVersion+"@"+last.index || last.version != HeadscaleVersion {
		t.Errorf("HeadscaleImage %s does not name the newest verified image", HeadscaleImage)
	}
}

// The versions are named in the deployment guide and in the test against a real Headscale; a
// raise that misses one of them must fail.
func TestHeadscalePinsAgree(t *testing.T) {
	for _, path := range []string{"../../docs/DEPLOYMENT.md", "../panel/mesh/mesh_docker_test.go"} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), HeadscaleImage) {
			t.Errorf("%s does not use %s", path, HeadscaleImage)
		}
	}
	b, _ := os.ReadFile("../../docs/DEPLOYMENT.md")
	if !strings.Contains(string(b), "TAILSCALE_VERSION="+TailscaleVersion) {
		t.Errorf("docs/DEPLOYMENT.md does not install Tailscale %s", TailscaleVersion)
	}
}

func TestHeadscaleImageName(t *testing.T) {
	for ref, want := range map[string]bool{
		HeadscaleImage: true, "headscale/headscale": true, "headscale/headscale:0.29.6": true, "docker.io/headscale/headscale:v1": true,
		"ghcr.io/juanfont/headscale:0.29.9": true, "sha256:283b": false, "acme/headscale:1": false, "localhost:5000/headscale/headscale:1": false, "": false,
	} {
		if got := HeadscaleImageName(ref); got != want {
			t.Errorf("HeadscaleImageName(%q) = %v", ref, got)
		}
	}
}

func TestReleaseBefore(t *testing.T) {
	for _, c := range []struct {
		v, than       string
		before, known bool
	}{
		{"0.29.6", "0.29.8", true, true}, {"v0.29.8", "0.29.8", false, true}, {"v0.29.6+dirty", "0.29.7", true, true},
		{"1.104.7-tabc-gdef", "1.106.0", true, true}, {"1.106.6", "1.106.0", false, true}, {"0.30.0-beta.1", "0.30.0", false, true},
		{"0.9.1", "0.29.0", true, true}, {"", "0.29.8", false, false}, {"dev", "0.29.8", false, false}, {"1", "0.29.8", false, false},
	} {
		if before, known := ReleaseBefore(c.v, c.than); before != c.before || known != c.known {
			t.Errorf("ReleaseBefore(%q, %q) = %v, %v", c.v, c.than, before, known)
		}
	}
}
