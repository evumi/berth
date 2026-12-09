package core

import (
	"errors"
	"strings"
	"testing"
)

func shareFixture() (owner, follower Service) {
	owner = Service{ID: "svc_web", ProjectID: "prj_a", Name: "web", Replicas: 1, Source: Source{Type: SourceImage, Image: "app"},
		Volumes: []Volume{{Name: "system", MountPath: "/app/public/system"}, {Name: "cache", MountPath: "/cache"}}}
	follower = Service{ID: "svc_worker", ProjectID: "prj_a", Name: "worker", Replicas: 1, Source: Source{Type: SourceImage, Image: "app"},
		Volumes: []Volume{{Name: "system", MountPath: "/mnt/system", FromService: "svc_web"}}}
	return owner, follower
}

func TestCheckVolumeShares(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(owner, follower *Service, project *[]Service)
		// check is the service validated: "follower" (default) or "owner".
		check string
		want  string // "" accepts; otherwise a substring of the error
	}{
		{name: "follower accepted"},
		{name: "owner accepted", check: "owner"},
		{name: "follower with an own volume too", edit: func(_, f *Service, _ *[]Service) {
			f.Volumes = append(f.Volumes, Volume{Name: "tmp", MountPath: "/tmp/x"})
		}},
		{name: "owner of another project (or org) is not found", edit: func(o, _ *Service, _ *[]Service) { o.ProjectID = "prj_b" },
			want: "from_service svc_web is not a service of this project"},
		{name: "unknown owner", edit: func(_, f *Service, _ *[]Service) { f.Volumes[0].FromService = "svc_other" },
			want: "from_service svc_other is not a service of this project"},
		{name: "owner being deleted", edit: func(o, _ *Service, _ *[]Service) { o.Deleting = true }, want: "not a service of this project"},
		{name: "missing owner volume", edit: func(_, f *Service, _ *[]Service) { f.Volumes[0].Name = "uploads" }, want: "web has no volume named uploads"},
		{name: "own volume shared as itself", edit: func(_, f *Service, _ *[]Service) { f.Volumes[0].FromService = f.ID }, want: "its own volume"},
		{name: "two owners", edit: func(_, f *Service, p *[]Service) {
			*p = append(*p, Service{ID: "svc_c", ProjectID: "prj_a", Name: "c", Replicas: 1, Source: Source{Type: SourceImage}, Volumes: []Volume{{Name: "x", MountPath: "/x"}}})
			f.Volumes = append(f.Volumes, Volume{Name: "x", MountPath: "/x", FromService: "svc_c"})
		}, want: "one other service"},
		{name: "follower replicas", edit: func(_, f *Service, _ *[]Service) { f.Replicas = 2 }, want: "runs 2 replicas"},
		{name: "follower autoscales", edit: func(_, f *Service, _ *[]Service) { f.Autoscale = &Autoscale{} }, want: "autoscales"},
		{name: "owner replicas", edit: func(o, _ *Service, _ *[]Service) { o.Replicas = 3 }, want: "web would share its volumes, so it must run one replica"},
		{name: "owner database", edit: func(o, _ *Service, _ *[]Service) { o.Source.Type = SourceDatabase }, want: "a database"},
		{name: "follower Worker", edit: func(_, f *Service, _ *[]Service) { f.Source.Type = SourceWorker }, want: "a Worker"},
		{name: "follower platform", edit: func(_, f *Service, _ *[]Service) { f.Platform = PlatformValkey }, want: "a platform service"},
		{name: "chain: owner mounts a third service's volume", edit: func(o, _ *Service, p *[]Service) {
			*p = append(*p, Service{ID: "svc_c", ProjectID: "prj_a", Name: "c", Replicas: 1, Source: Source{Type: SourceImage}, Volumes: []Volume{{Name: "x", MountPath: "/x"}}})
			o.Volumes = append(o.Volumes, Volume{Name: "x", MountPath: "/x", FromService: "svc_c"})
		}, want: "its own volumes cannot be shared"},
		{name: "a follower cannot become an owner", edit: func(_, f *Service, p *[]Service) {
			f.Volumes = append(f.Volumes, Volume{Name: "tmp", MountPath: "/tmp/x"})
			*p = append(*p, Service{ID: "svc_c", ProjectID: "prj_a", Name: "c", Replicas: 1, Source: Source{Type: SourceImage}, Volumes: []Volume{{Name: "tmp", MountPath: "/y", FromService: "svc_worker"}}})
		}, want: "worker shares its volumes with c, so it cannot mount another service's volume"},
		{name: "owner drops a shared volume", check: "owner", edit: func(o, _ *Service, _ *[]Service) { o.Volumes = o.Volumes[1:] },
			want: "volume system is shared with worker; remove it from worker first"},
		{name: "owner scales up", check: "owner", edit: func(o, _ *Service, _ *[]Service) { o.Replicas = 2 }, want: "web shares its volumes with worker, so it runs one replica"},
		{name: "owner DuckDB on the shared volume", check: "owner", edit: func(o, _ *Service, _ *[]Service) { o.DuckDB = &DuckDB{MountPath: "/app/public/system"} },
			want: "DuckDB"},
		{name: "follower DuckDB on the shared volume", edit: func(_, f *Service, _ *[]Service) { f.DuckDB = &DuckDB{MountPath: "/mnt/system"} }, want: "DuckDB"},
		{name: "size threshold on a shared entry", edit: func(_, f *Service, _ *[]Service) { f.Volumes[0].SizeGB = 5 }, want: "size threshold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, follower := shareFixture()
			var extra []Service
			if tc.edit != nil {
				tc.edit(&owner, &follower, &extra)
			}
			project := append([]Service{owner, follower}, extra...)
			s := &follower
			if tc.check == "owner" {
				s = &owner
			}
			err := CheckVolumeShares(s, project)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err %v does not wrap ErrInvalid", err)
			}
		})
	}
}

func TestCheckVolumeSharesNewService(t *testing.T) {
	owner, follower := shareFixture()
	follower.ID = "" // being created: no followers can name it yet
	if err := CheckVolumeShares(&follower, []Service{owner}); err != nil {
		t.Fatal(err)
	}
	plain := Service{Name: "plain", ProjectID: "prj_a", Replicas: 3, Source: Source{Type: SourceImage}}
	if err := CheckVolumeShares(&plain, []Service{owner}); err != nil {
		t.Fatalf("a service that shares nothing is not checked: %v", err)
	}
}

func TestVolumeHelpers(t *testing.T) {
	owner, follower := shareFixture()
	follower.Volumes = append(follower.Volumes, Volume{Name: "tmp", MountPath: "/tmp/x"})
	if owner.SharesVolumes() || !follower.SharesVolumes() || follower.VolumeOwner() != "svc_web" || owner.VolumeOwner() != "" {
		t.Fatal("SharesVolumes/VolumeOwner")
	}
	if own := follower.OwnVolumes(); len(own) != 1 || own[0].Name != "tmp" || !follower.HasOwnVolumes() {
		t.Fatalf("OwnVolumes = %+v", own)
	}
	only := Service{Volumes: []Volume{{Name: "system", MountPath: "/s", FromService: "svc_web"}}}
	if only.HasOwnVolumes() || len(only.OwnVolumes()) != 0 {
		t.Fatal("a follower with only shared volumes owns none")
	}
	deleting := follower
	deleting.ID, deleting.Deleting = "svc_gone", true
	if got := VolumeFollowers("svc_web", []Service{owner, follower, deleting}); len(got) != 1 || got[0].ID != "svc_worker" {
		t.Fatalf("VolumeFollowers = %+v", got)
	}
	for id, ok := range map[string]bool{"svc_web": true, "svc_abc12_xyz234": true, "svc-web": false, "": false, "SVC": false, "../x": false} {
		if ValidVolumeOwnerID(id) != ok {
			t.Errorf("ValidVolumeOwnerID(%q) = %v", id, !ok)
		}
	}
}
