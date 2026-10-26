package docker

import (
	"errors"
	"testing"
)

func TestImageOrgAllowed(t *testing.T) {
	own := map[string]string{LabelOrg: "orgA"}
	tests := []struct {
		name, image string
		labels      map[string]string
		org         string
		ok          bool
	}{
		{"own build", "berth/svc:dep", own, "orgA", true},
		{"another org's build by tag", "berth/svc:dep", own, "orgB", false},
		{"another org's build by image id", "3f2a9c0d1e4b", own, "orgB", false},
		{"unlabelled local build", "berth/svc:dep", nil, "orgA", false},
		{"fully qualified local name", "docker.io/berth/svc:dep", nil, "orgA", false},
		{"container without org", "berth/svc:dep", own, "", false},
		{"public image", "nginx:1.27", nil, "orgA", true},
		{"registry image of own org", "10.0.0.1:5000/orgA/svc:dep", own, "orgA", true},
		{"registry image of another org", "10.0.0.1:5000/orgA/svc:dep", own, "orgB", false},
	}
	for _, tt := range tests {
		err := imageOrgAllowed(tt.image, tt.labels, tt.org)
		if (err == nil) != tt.ok {
			t.Errorf("%s: err = %v, want ok=%v", tt.name, err, tt.ok)
		}
		if err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err %v is not ErrInvalid", tt.name, err)
		}
	}
}

func TestIsLocalBuild(t *testing.T) {
	for img, want := range map[string]bool{
		"berth/s:d": true, "docker.io/berth/s:d": true, "index.docker.io/berth/s:d": true,
		"nginx": false, "reg:5000/org/s:d": false, "berthx/s:d": false,
	} {
		if got := isLocalBuild(img); got != want {
			t.Errorf("isLocalBuild(%q) = %v", img, got)
		}
	}
}
