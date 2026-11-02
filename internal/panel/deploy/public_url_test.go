package deploy

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestPublicURL(t *testing.T) {
	gen := core.Domain{Hostname: "web.acme.example.org", Generated: true}
	custom := core.Domain{Hostname: "www.example.com"}
	other := core.Domain{Hostname: "shop.example.com"}
	for name, tc := range map[string]struct {
		ds   []core.Domain
		want string
	}{
		"none":          {nil, ""},
		"generated":     {[]core.Domain{gen}, "https://web.acme.example.org"},
		"custom wins":   {[]core.Domain{gen, custom}, "https://www.example.com"},
		"first custom":  {[]core.Domain{custom, other}, "https://www.example.com"},
		"custom no gen": {[]core.Domain{other}, "https://shop.example.com"},
	} {
		if got := core.DeploymentVariables(&core.Deployment{}, &core.Service{Public: true}, &core.Environment{}, tc.ds)["BERTH_PUBLIC_URL"]; got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
