package deploy

import (
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// Berth's PORT is a default: a PORT the user set (or inherited) wins, for images that run their
// own reverse proxy on the service port.
func TestContainerPortIsDefaultOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		vars map[string]string
		want string
	}{
		{"default", map[string]string{"A": "b"}, "3000"},
		{"user variable wins", map[string]string{"PORT": "8080"}, "8080"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &run{
				os:   memstore.New().Org("org"),
				vars: tc.vars,
				svc:  &core.Service{ID: "svc", Port: 3000},
				dep:  &core.Deployment{ID: "dep"},
				env:  &core.Environment{ID: "env"},
			}
			if got := r.env_()["PORT"]; got != tc.want {
				t.Fatalf("PORT = %q, want %q", got, tc.want)
			}
		})
	}
}
