package databases

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestCatalogShape(t *testing.T) {
	for _, k := range Kinds() {
		vs := Versions(k.Name)
		if len(vs) == 0 {
			t.Fatalf("%s: no versions", k.Name)
		}
		defaults, seen := 0, map[string]bool{}
		for _, v := range vs {
			if seen[v.ID] {
				t.Errorf("%s: duplicate version %s", k.Name, v.ID)
			}
			seen[v.ID] = true
			if v.Default {
				defaults++
				// The single-version catalog's id and image: existing databases do not change.
				if v.ID != k.Version || v.Image != k.Image || v.Mount != k.Mount {
					t.Errorf("%s: default %+v differs from %+v", k.Name, v, k)
				}
			}
			if v.Label == "" || v.License == "" || v.MaxMembers < 1 || v.MaxMembers > MaxMembers || !strings.HasPrefix(v.Mount, "/") {
				t.Errorf("%s %s: incomplete %+v", k.Name, v.ID, v)
			}
			if _, tag, ok := strings.Cut(v.Image[strings.LastIndex(v.Image, "/")+1:], ":"); !ok || tag == "" || tag == "latest" || strings.Count(tag, ".") < 1 {
				t.Errorf("%s %s: image %q is not pinned to a release", k.Name, v.ID, v.Image)
			}
			if k.Name != "redis" && v.Engine != k.Name || k.Name == "redis" && v.Engine != "redis" && v.Engine != "valkey" {
				t.Errorf("%s %s: engine %q", k.Name, v.ID, v.Engine)
			}
		}
		if defaults != 1 {
			t.Errorf("%s: %d defaults", k.Name, defaults)
		}
	}
}

func TestNormalizeVersions(t *testing.T) {
	tests := []struct {
		kind, version string
		wantImage     string
		wantMount     string
		valkey        bool
	}{
		{"postgres", "", "postgres:17.11-alpine", "/var/lib/postgresql/data", false},
		{"postgres", "15", "postgres:15.19-alpine", "/var/lib/postgresql/data", false},
		{"postgres", "16", "postgres:16.15-alpine", "/var/lib/postgresql/data", false},
		// PostgreSQL 18 images keep PGDATA in /var/lib/postgresql/18/docker.
		{"postgres", "18", "postgres:18.6-alpine", "/var/lib/postgresql", false},
		{"mysql", "8.0", "mysql:8.0.46", "/var/lib/mysql", false},
		{"mysql", "8.4", "mysql:8.4.13", "/var/lib/mysql", false},
		{"redis", "7", "redis:7.4.11-alpine", "/data", false},
		{"redis", "8", "redis:8.4.8-alpine", "/data", false},
		{"redis", "valkey-8", "valkey/valkey:8.1.11-alpine", "/data", true},
		{"redis", "valkey-9", "valkey/valkey:9.0.7-alpine", "/data", true},
		{"mongodb", "7", "mongo:7.0.48", "/data/db", false},
		{"libsql", "0.24", "ghcr.io/tursodatabase/libsql-server:v0.24.33", "/var/lib/sqld", false},
	}
	for _, tt := range tests {
		t.Run(tt.kind+"-"+tt.version, func(t *testing.T) {
			s := core.Service{Name: "db", Replicas: 3, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: tt.kind, DatabaseVersion: tt.version}}
			s.Defaults()
			if err := Normalize(&s); err != nil {
				t.Fatal(err)
			}
			if s.Source.Image != tt.wantImage || s.Volumes[0].MountPath != tt.wantMount || s.Source.DatabaseVersion == "" {
				t.Fatalf("source %+v volumes %+v", s.Source, s.Volumes)
			}
			if got := strings.Join(s.Command, " "); strings.Contains(got, "valkey-server") != tt.valkey {
				t.Fatalf("command for %s: %s", tt.version, got)
			}
			if !reflect.DeepEqual(MemberCommandFor(&s), s.Command) && tt.kind != "libsql" {
				t.Fatalf("deploy command differs from the stored one")
			}
		})
	}
	for _, bad := range []string{"9.6", "14", "valkey", "latest", "17.11"} {
		s := core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", DatabaseVersion: bad}}
		var fe *FieldError
		if err := Normalize(&s); !errors.As(err, &fe) || fe.Field != "source.database_version" {
			t.Errorf("version %q: %v", bad, err)
		}
	}
}

func TestValkeyMemberScript(t *testing.T) {
	for _, want := range []string{"chown valkey:valkey \"$cfg\"", "exec docker-entrypoint.sh valkey-server \"$cfg\"", "user berth-probe on"} {
		if !strings.Contains(valkeyMemberScript, want) {
			t.Errorf("valkey script lacks %q", want)
		}
	}
	if strings.Contains(valkeyMemberScript, "redis:redis") || strings.Contains(valkeyMemberScript, "redis-server") {
		t.Error("valkey script still names the redis user or binary")
	}
	// Official Redis databases keep their exact command (no restart from this change).
	if got := MemberCommand("redis"); got[2] != redisMemberScript {
		t.Error("redis member command changed")
	}
}

func TestNormalizeCustomImage(t *testing.T) {
	tests := []struct {
		name      string
		src       core.Source
		platform  string
		wantImage string
		wantCred  string
		wantField string
	}{
		{name: "catalog ignores a sent image and credential", src: core.Source{DatabaseKind: "postgres", Image: "attacker/image:1", RegistryCredentialID: "rcr_1"}, wantImage: "postgres:17.11-alpine"},
		{name: "custom keeps image and credential", src: core.Source{DatabaseKind: "postgres", DatabaseVersion: "16", DatabaseCustomImage: true, Image: "ghcr.io/acme/postgis:16-3.5", RegistryCredentialID: "rcr_1"},
			wantImage: "ghcr.io/acme/postgis:16-3.5", wantCred: "rcr_1"},
		{name: "custom without image", src: core.Source{DatabaseKind: "redis", DatabaseCustomImage: true}, wantField: "source.image"},
		{name: "platform databases stay pinned", src: core.Source{DatabaseKind: "redis", DatabaseCustomImage: true, Image: "valkey/valkey:9"}, platform: core.PlatformValkey, wantField: "source.image"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.src.Type = core.SourceDatabase
			s := core.Service{Name: "db", Source: tt.src, Platform: tt.platform}
			s.Defaults()
			err := Normalize(&s)
			if tt.wantField != "" {
				var fe *FieldError
				if !errors.As(err, &fe) || fe.Field != tt.wantField {
					t.Fatalf("err %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s.Source.Image != tt.wantImage || s.Source.RegistryCredentialID != tt.wantCred || s.Source.DatabaseCustomImage != (tt.wantCred != "") {
				t.Fatalf("source %+v", s.Source)
			}
			// The base version still decides the data directory and member script.
			if v, _ := VersionOf(&s); s.Volumes[0].MountPath != v.Mount {
				t.Fatalf("mount %s", s.Volumes[0].MountPath)
			}
		})
	}
}

func TestVolumeSizeThreshold(t *testing.T) {
	for _, tt := range []struct {
		gb int
		ok bool
	}{{0, true}, {1, true}, {50, true}, {MaxVolumeGB, true}, {-1, false}, {MaxVolumeGB + 1, false}} {
		s := core.Service{Name: "db", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}, Volumes: []core.Volume{{Name: "data", SizeGB: tt.gb}}}
		s.Defaults()
		err := Normalize(&s)
		if (err == nil) != tt.ok {
			t.Fatalf("%d GB: %v", tt.gb, err)
		}
		if err == nil && DataVolumeSize(&s) != tt.gb {
			t.Fatalf("%d GB not kept: %+v", tt.gb, s.Volumes)
		}
	}
}

func TestCheckChange(t *testing.T) {
	db := func(kind, version string, gb int, mod ...func(*core.Service)) *core.Service {
		s := &core.Service{Name: "db", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind, DatabaseVersion: version}, Volumes: []core.Volume{{Name: "data", SizeGB: gb}}}
		for _, m := range mod {
			m(s)
		}
		return s
	}
	custom := func(s *core.Service) { s.Source.DatabaseCustomImage, s.Source.Image = true, "ghcr.io/acme/pg:17" }
	tests := []struct {
		name      string
		cur, next *core.Service
		wantField string
	}{
		{"same version", db("postgres", "17", 0), db("postgres", "17", 0), ""},
		{"legacy empty version is the default", db("postgres", "", 0), db("postgres", "17", 0), ""},
		{"major upgrade", db("postgres", "17", 0), db("postgres", "18", 0), "source.database_version"},
		{"major downgrade", db("postgres", "17", 0), db("postgres", "16", 0), "source.database_version"},
		{"mysql 8.0 to 8.4", db("mysql", "8.0", 0), db("mysql", "8.4", 0), "source.database_version"},
		{"redis to valkey", db("redis", "7", 0), db("redis", "valkey-9", 0), "source.database_version"},
		{"switch to a custom image of the same version", db("postgres", "17", 0), db("postgres", "17", 0, custom), ""},
		{"grow the threshold", db("postgres", "17", 10), db("postgres", "17", 20), ""},
		{"set a first threshold", db("postgres", "17", 0), db("postgres", "17", 5), ""},
		{"shrink the threshold", db("postgres", "17", 20), db("postgres", "17", 10), "volume_size_gb"},
		{"remove the threshold", db("postgres", "17", 20), db("postgres", "17", 0), "volume_size_gb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckChange(tt.cur, tt.next)
			var fe *FieldError
			if tt.wantField == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.As(err, &fe) || fe.Field != tt.wantField {
				t.Fatalf("err %v", err)
			}
			if tt.wantField == "source.database_version" && !strings.Contains(fe.Message, "restore a backup") {
				t.Fatalf("message gives no way forward: %s", fe.Message)
			}
		})
	}
}

func TestCreatable(t *testing.T) {
	now := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	mysql80, _ := LookupVersion("mysql", "8.0")
	pg15, _ := LookupVersion("postgres", "15")
	if Creatable(mysql80, now) || !Creatable(pg15, now) || Creatable(Version{EOL: "2026-10"}, now) || !Creatable(Version{EOL: "2026-11"}, now) {
		t.Fatal("creatable")
	}
}

func TestMemberDataEnv(t *testing.T) {
	for v, want := range map[string]string{"15": "/var/lib/postgresql/data", "17": "/var/lib/postgresql/data", "18": "/var/lib/postgresql/18/docker"} {
		got, _ := MemberDataEnv(&core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", DatabaseVersion: v, DatabaseCustomImage: true, Image: "x/y:1"}}, "")
		if got[EnvPGDATA] != want {
			t.Errorf("%s: %v", v, got)
		}
		ver, _ := LookupVersion("postgres", v)
		if !strings.HasPrefix(want, ver.Mount) {
			t.Errorf("%s: PGDATA %s outside the mount %s", v, want, ver.Mount)
		}
	}
	if got, _ := MemberDataEnv(&core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "mysql"}}, ""); got != nil {
		t.Error("PGDATA for mysql")
	}
}
