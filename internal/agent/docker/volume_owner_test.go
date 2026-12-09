package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
)

type ownerSpec struct {
	existing   map[string]bool // volumes that exist
	user       string          // the container's Config.User
	rootUID    int             // owner of the mount directory
	content    bool            // the mount directory has an entry
	rootless   bool
	noPasswd   bool              // the container has no /etc/passwd entry for the user
	etcFiles   map[string]string // optional custom /etc/* file contents
	etcLinks   map[string]string // optional symlinks for /etc/* paths
	etcNonReg  map[string]bool   // optional non-regular (dir) tar entries for /etc/* paths
}

type ownerEngine struct {
	ownerSpec
	mu          sync.Mutex
	puts        []string // "path|entry|uid:gid|copyUIDGID"
	volInspec   int
	infoCalls   int
	passwdCalls int
}

func (e *ownerEngine) handler(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/info"):
		e.infoCalls++
		opts := []string{"name=seccomp"}
		if e.rootless {
			opts = append(opts, "name=rootless")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"SecurityOptions": opts})
	case strings.Contains(r.URL.Path, "/volumes/"):
		e.volInspec++
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if !e.existing[name] {
			http.Error(w, `{"message":"no such volume"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Name": name})
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/archive") && strings.HasPrefix(r.URL.Query().Get("path"), "/etc/"):
		p := r.URL.Query().Get("path")
		if p == "/etc/passwd" {
			e.passwdCalls++
		}
		stat, _ := json.Marshal(map[string]any{"name": "f", "size": 1, "mode": 0o644, "mtime": "2026-01-01T00:00:00Z"})
		w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(stat))
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		if target, ok := e.etcLinks[p]; ok {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: "f", Linkname: target, Mode: 0o777})
			_ = tw.Close()
			_, _ = w.Write(buf.Bytes())
			return
		}
		if e.etcNonReg[p] {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "f/", Mode: 0o755})
			_ = tw.Close()
			_, _ = w.Write(buf.Bytes())
			return
		}
		body, hasCustom := e.etcFiles[p]
		if !hasCustom {
			body = "root:x:0:0::/root:/bin/sh\nnode:x:1000:1001::/home/node:/bin/sh\n"
			if p == "/etc/group" {
				body = "root:x:0:\nstaff:x:50:\n"
			}
			if e.noPasswd {
				body = "root:x:0:0::/root:/bin/sh\n"
			}
		}
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "f", Mode: 0o644, Size: int64(len(body))})
		_, _ = tw.Write([]byte(body))
		_ = tw.Close()
		_, _ = w.Write(buf.Bytes())
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/archive"):
		stat, _ := json.Marshal(map[string]any{"name": "d", "size": 0, "mode": 0o20000000755, "mtime": "2026-01-01T00:00:00Z"})
		w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(stat))
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "d/", Mode: 0o755, Uid: e.rootUID, Gid: e.rootUID})
		if e.content {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "d/f", Mode: 0o644, Size: 1})
			_, _ = tw.Write([]byte("x"))
		}
		_ = tw.Close()
		_, _ = w.Write(buf.Bytes())
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/archive"):
		tr := tar.NewReader(r.Body)
		h, _ := tr.Next()
		name := ""
		if h != nil {
			name = h.Name
		}
		owner := ""
		if h != nil {
			owner = strconv.Itoa(h.Uid) + ":" + strconv.Itoa(h.Gid)
		}
		e.puts = append(e.puts, r.URL.Query().Get("path")+"|"+name+"|"+owner+"|"+r.URL.Query().Get("copyUIDGID"))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "c1", "Config": map[string]any{"User": e.user}})
	default:
		http.NotFound(w, r)
	}
}

func (e *ownerEngine) runtime(t *testing.T, kind engine.Kind) *Runtime {
	srv := httptest.NewServer(http.HandlerFunc(e.handler))
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	return &Runtime{cli: cli, engine: engine.Config{Kind: kind}, log: slog.New(slog.DiscardHandler)}
}

func TestFixNewVolumes(t *testing.T) {
	req := func(user string) *agentpb.RunContainer {
		return &agentpb.RunContainer{InstanceId: "inst_1", User: user,
			Volumes: []*agentpb.VolumeMount{{Name: "berth-org_a-svc_b-env_c-data", MountPath: "/home/node/.flowise"}}}
	}
	for _, tc := range []struct {
		name     string
		kind     engine.Kind
		eng      ownerSpec
		reqUser  string
		wantPut  string // "" = no extraction
		wantInsp bool   // the volume was looked up
	}{
		{name: "new empty root-owned volume, image user", kind: engine.Docker, eng: ownerSpec{user: "node"}, wantPut: "/home/node|.flowise/|1000:1001|", wantInsp: true},
		{name: "user and group by name", kind: engine.Docker, eng: ownerSpec{user: "node:staff"}, wantPut: "/home/node|.flowise/|1000:50|", wantInsp: true},
		{name: "a name the container does not know stays root-owned", kind: engine.Docker, eng: ownerSpec{user: "ghost", noPasswd: true}, wantInsp: true},
		{name: "numeric user from the service", kind: engine.Docker, eng: ownerSpec{user: "1000:1000"}, reqUser: "1000:1000", wantPut: "/home/node|.flowise/|1000:1000|", wantInsp: true},
		{name: "numeric uid takes the passwd gid", kind: engine.Docker, eng: ownerSpec{user: "1000"}, reqUser: "1000", wantPut: "/home/node|.flowise/|1000:1001|", wantInsp: true},
		{name: "numeric uid unknown to the container keeps gid 0", kind: engine.Docker, eng: ownerSpec{user: "4242"}, reqUser: "4242", wantPut: "/home/node|.flowise/|4242:0|", wantInsp: true},
		{name: "image runs as root", kind: engine.Docker, eng: ownerSpec{user: ""}, wantInsp: true},
		{name: "service runs as root explicitly", kind: engine.Docker, eng: ownerSpec{user: "0"}, reqUser: "0"},
		{name: "volume existed before this start", kind: engine.Docker, eng: ownerSpec{user: "node", existing: map[string]bool{"berth-org_a-svc_b-env_c-data": true}}, wantInsp: true},
		{name: "copy-up put content in it", kind: engine.Docker, eng: ownerSpec{user: "node", content: true}, wantInsp: true},
		{name: "root is owned by someone else", kind: engine.Docker, eng: ownerSpec{user: "node", rootUID: 1000}, wantInsp: true},
		{name: "podman inspects volume freshness and skips docker archive chown", kind: engine.Podman, eng: ownerSpec{user: "node"}, wantInsp: true},
		{name: "rootless docker", kind: engine.Docker, eng: ownerSpec{user: "node", rootless: true}, wantInsp: true},
		{name: "passwd entry mapping to 0:0 skips CopyToContainer", kind: engine.Docker, eng: ownerSpec{
			user:     "toor",
			etcFiles: map[string]string{"/etc/passwd": "root:x:0:0::/root:/bin/sh\ntoor:x:0:0::/root:/bin/sh\n"},
		}, wantInsp: true},
		{name: "CRLF passwd and group entries", kind: engine.Docker, eng: ownerSpec{
			user: "node:staff",
			etcFiles: map[string]string{
				"/etc/passwd": "node:x:1000:1001::/home/node:/bin/sh\r\n",
				"/etc/group":  "staff:x:50:\r\n",
			},
		}, wantPut: "/home/node|.flowise/|1000:50|", wantInsp: true},
		{name: "malformed passwd uid is rejected instead of falling back to 0", kind: engine.Docker, eng: ownerSpec{
			user:     "node",
			etcFiles: map[string]string{"/etc/passwd": "node:x:notanumber:1001::/home/node:/bin/sh\n"},
		}, wantInsp: true},
		{name: "negative passwd gid is rejected", kind: engine.Docker, eng: ownerSpec{
			user:     "node",
			etcFiles: map[string]string{"/etc/passwd": "node:x:1000:-1::/home/node:/bin/sh\n"},
		}, wantInsp: true},
		{name: "overflow passwd uid (> 4294967294) is rejected", kind: engine.Docker, eng: ownerSpec{
			user:     "node",
			etcFiles: map[string]string{"/etc/passwd": "node:x:4294967295:1001::/home/node:/bin/sh\n"},
		}, wantInsp: true},
		{name: "symlink /etc/passwd followed up to 4 hops", kind: engine.Docker, eng: ownerSpec{
			user: "node",
			etcLinks: map[string]string{
				"/etc/passwd":       "passwd.1",
				"/etc/passwd.1":     "/etc/passwd.2",
				"/etc/passwd.2":     "./passwd.3",
				"/etc/passwd.3":     "/etc/passwd.real",
			},
			etcFiles: map[string]string{"/etc/passwd.real": "node:x:1000:1001::/home/node:/bin/sh\n"},
		}, wantPut: "/home/node|.flowise/|1000:1001|", wantInsp: true},
		{name: "symlink loop exceeding 4 hops is rejected", kind: engine.Docker, eng: ownerSpec{
			user: "node",
			etcLinks: map[string]string{
				"/etc/passwd":   "/etc/passwd.1",
				"/etc/passwd.1": "/etc/passwd.2",
				"/etc/passwd.2": "/etc/passwd.3",
				"/etc/passwd.3": "/etc/passwd.4",
				"/etc/passwd.4": "/etc/passwd.real",
			},
			etcFiles: map[string]string{"/etc/passwd.real": "node:x:1000:1001::/home/node:/bin/sh\n"},
		}, wantInsp: true},
		{name: "non-regular /etc/passwd is rejected", kind: engine.Docker, eng: ownerSpec{
			user:      "node",
			etcNonReg: map[string]bool{"/etc/passwd": true},
		}, wantInsp: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &ownerEngine{ownerSpec: tc.eng}
			r := e.runtime(t, tc.kind)
			rq := req(tc.reqUser)
			ctx := context.Background()
			fresh := r.newVolumes(ctx, rq)
			r.fixNewVolumes(ctx, "c1", rq, fresh)
			if (e.volInspec > 0) != tc.wantInsp {
				t.Errorf("volume lookups = %d, want lookup=%v", e.volInspec, tc.wantInsp)
			}
			switch {
			case tc.wantPut == "" && len(e.puts) != 0:
				t.Errorf("extracted %v, want nothing", e.puts)
			case tc.wantPut != "" && (len(e.puts) != 1 || e.puts[0] != tc.wantPut):
				t.Errorf("extracted %v, want [%s]", e.puts, tc.wantPut)
			}
		})
	}
}

func TestCreateOptionsRunUser(t *testing.T) {
	if got := createOptions(&agentpb.RunContainer{InstanceId: "i", Name: "n", Image: "a:1", User: "1000:1000"}, netip.Addr{}, ""); got.Config.User != "1000:1000" {
		t.Fatalf("user %q", got.Config.User)
	}
}

func TestValidateRunUser(t *testing.T) {
	base := func(u string) *agentpb.RunContainer {
		return &agentpb.RunContainer{InstanceId: "inst_1", Name: "berth-app-inst_1", Image: "nginx:1.27", User: u}
	}
	for u, ok := range map[string]bool{"": true, "1000": true, "node:node": true, "a;b": false, "$(id)": false, "1:2:3": false} {
		if err := validateRun(base(u)); (err == nil) != ok {
			t.Errorf("user %q: %v", u, err)
		}
	}
}

func TestAnonymousOrphan(t *testing.T) {
	now := time.Now()
	anon := strings.Repeat("ab", 32)
	old := now.Add(-2 * time.Hour).Format(time.RFC3339Nano)
	young := now.Add(-5 * time.Minute).Format(time.RFC3339Nano)
	for _, tc := range []struct {
		name    string
		v       volume.Volume
		mounted map[string]bool
		want    bool
	}{
		{"old unmounted", volume.Volume{Name: anon, CreatedAt: old}, nil, true},
		{"young", volume.Volume{Name: anon, CreatedAt: young}, nil, false},
		{"mounted by a stopped container", volume.Volume{Name: anon, CreatedAt: old}, map[string]bool{anon: true}, false},
		{"named volume", volume.Volume{Name: "my-data", CreatedAt: old}, nil, false},
		{"service volume", volume.Volume{Name: "berth-org_a-svc_b-env_c-data", CreatedAt: old}, nil, false},
		{"buildkit state", volume.Volume{Name: anon, CreatedAt: old, Labels: map[string]string{labelBuildkit: "1"}}, nil, false},
		{"bad time", volume.Volume{Name: anon, CreatedAt: "x"}, nil, false},
	} {
		if got := anonymousOrphan(tc.v, tc.mounted, now); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestImageVolumePaths(t *testing.T) {
	var body any = map[string]any{"Id": "c1", "Mounts": []map[string]any{
		{"Type": "volume", "Name": "berth-org_a-svc_b-env_c-data", "Destination": "/data"},
		{"Type": "volume", "Name": strings.Repeat("c", 64), "Destination": "/usr/src/app/media"},
		{"Type": "volume", "Name": strings.Repeat("d", 64), "Destination": "/usr/src/app/data"},
		{"Type": "bind", "Source": "/x", "Destination": "/bind"},
		{"Type": "volume", "Name": strings.Repeat("e", 64), "Destination": "/bad\npath"},
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(body) }))
	defer srv.Close()
	cli, _ := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	r := &Runtime{cli: cli, log: slog.New(slog.DiscardHandler)}
	got := r.imageVolumePaths(context.Background(), "c1", &agentpb.RunContainer{Volumes: []*agentpb.VolumeMount{{Name: "berth-org_a-svc_b-env_c-data", MountPath: "/data"}}})
	if strings.Join(got, ",") != "/usr/src/app/data,/usr/src/app/media" {
		t.Fatalf("paths %v", got)
	}
}

// On Podman brand-new volumes of a non-root container travel as "name:/path:U" binds, while
// existing volumes and shared volumes stay plain mounts so libpod never recursively chowns
// already-used data on redeploy.
func TestPodmanOwnedVolumes(t *testing.T) {
	vols := []*agentpb.VolumeMount{{Name: "berth-a-data", MountPath: "/srv"}, {Name: "berth-a-cfg", MountPath: "/etc/app"}}
	allFresh := map[string]bool{"berth-a-data": true, "berth-a-cfg": true}
	for _, tc := range []struct {
		name      string
		user      string // the service's run-as user
		imageUser string // the image's USER
		vols      []*agentpb.VolumeMount
		fresh     map[string]bool
		wantBinds []string
		wantMnts  int
		wantWarn  bool
	}{
		{name: "image user with fresh volumes", imageUser: "node", vols: vols, fresh: allFresh, wantBinds: []string{"berth-a-data:/srv:U", "berth-a-cfg:/etc/app:U"}},
		{name: "numeric service user", user: "1000:1000", vols: vols, fresh: allFresh, wantBinds: []string{"berth-a-data:/srv:U", "berth-a-cfg:/etc/app:U"}},
		{name: "named service user", user: "node", vols: vols[:1], fresh: allFresh, wantBinds: []string{"berth-a-data:/srv:U"}},
		{name: "existing volumes never get :U", imageUser: "node", vols: vols, fresh: nil, wantMnts: 2},
		{name: "mixed fresh and existing volumes: only fresh gets :U", imageUser: "node", vols: vols, fresh: map[string]bool{"berth-a-data": true}, wantBinds: []string{"berth-a-data:/srv:U"}, wantMnts: 1},
		{name: "dotted volume name gets :U", imageUser: "node", vols: []*agentpb.VolumeMount{{Name: "app.data", MountPath: "/srv"}}, fresh: map[string]bool{"app.data": true}, wantBinds: []string{"app.data:/srv:U"}},
		{name: "leading dot or double dot volume name stays plain mount and warns", imageUser: "node", vols: []*agentpb.VolumeMount{{Name: ".hidden", MountPath: "/a"}, {Name: "a..b", MountPath: "/b"}}, fresh: map[string]bool{".hidden": true, "a..b": true}, wantMnts: 2, wantWarn: true},
		{name: "shared follower volume never gets :U even if fresh", imageUser: "node", vols: []*agentpb.VolumeMount{{Name: "berth-a-data", MountPath: "/srv", FromService: "svc_owner"}}, fresh: allFresh, wantMnts: 1},
		{name: "root", user: "0", vols: vols, fresh: allFresh, wantMnts: 2},
		{name: "service user root over a non-root image", user: "root", imageUser: "node", vols: vols, fresh: allFresh, wantMnts: 2},
		{name: "image runs as root (empty USER)", vols: vols, fresh: allFresh, wantMnts: 2},
		{name: "image USER 0:0", imageUser: "0:0", vols: vols, fresh: allFresh, wantMnts: 2},
		{name: "path the bind syntax cannot carry", imageUser: "node", vols: []*agentpb.VolumeMount{{Name: "v", MountPath: "/a:b"}}, fresh: map[string]bool{"v": true}, wantMnts: 1, wantWarn: true},
		{name: "name that is a path", imageUser: "node", vols: []*agentpb.VolumeMount{{Name: "/host", MountPath: "/a"}}, fresh: map[string]bool{"/host": true}, wantMnts: 1, wantWarn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rq := &agentpb.RunContainer{InstanceId: "i", Name: "n", Image: "a:1", User: tc.user, Volumes: tc.vols}
			hc := createOptions(rq, netip.Addr{}, "").HostConfig
			user := tc.user
			if user == "" {
				user = tc.imageUser
			}
			var logBuf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logBuf, nil))
			podmanOwnedVolumes(hc, rq, user, tc.fresh, log)
			if strings.Join(hc.Binds, ",") != strings.Join(tc.wantBinds, ",") {
				t.Fatalf("binds = %v, want %v", hc.Binds, tc.wantBinds)
			}
			if len(hc.Mounts) != tc.wantMnts {
				t.Fatalf("mounts = %v, want %d left", hc.Mounts, tc.wantMnts)
			}
			if tc.wantWarn && !strings.Contains(logBuf.String(), "podman volume ownership skipped") {
				t.Fatalf("expected skip warning, got logs %q", logBuf.String())
			}
		})
	}
	podmanOwnedVolumes(nil, &agentpb.RunContainer{}, "node", allFresh, nil) // no panic
}

func TestResolveRunUserSkipsPasswdForNumericPairAndCachesRootless(t *testing.T) {
	e := &ownerEngine{ownerSpec: ownerSpec{user: "1000:1000"}}
	r := e.runtime(t, engine.Docker)
	rq := &agentpb.RunContainer{
		InstanceId: "inst_1",
		User:       "1000:1000",
		Volumes:    []*agentpb.VolumeMount{{Name: "berth-org_a-svc_b-env_c-data", MountPath: "/home/node/.flowise"}},
	}
	ctx := context.Background()
	fresh := r.newVolumes(ctx, rq)
	r.fixNewVolumes(ctx, "c1", rq, fresh)
	r.fixNewVolumes(ctx, "c1", rq, fresh)
	if e.infoCalls != 1 {
		t.Fatalf("engine Info called %d times, want 1 (cached)", e.infoCalls)
	}
	if e.passwdCalls != 0 {
		t.Fatalf("/etc/passwd read %d times for numeric uid:gid, want 0", e.passwdCalls)
	}
	if len(e.puts) != 2 || e.puts[0] != "/home/node|.flowise/|1000:1000|" {
		t.Fatalf("puts = %v", e.puts)
	}
}
