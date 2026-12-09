package docker

import (
	"archive/tar"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

func TestValidateConfigFiles(t *testing.T) {
	f := func(p string) *agentpb.ContainerFile {
		return &agentpb.ContainerFile{Path: p, Content: []byte("x"), Mode: 0o444}
	}
	big := &agentpb.ContainerFile{Path: "/etc/big", Content: make([]byte, 64<<10+1)}
	for _, tc := range []struct {
		name    string
		files   []*agentpb.ContainerFile
		volumes []*agentpb.VolumeMount
		bad     string
	}{
		{"etc is allowed", []*agentpb.ContainerFile{f("/etc/prometheus/prometheus.yml"), f("/usr/share/app/c.json")}, nil, ""},
		{"empty content is a file", []*agentpb.ContainerFile{{Path: "/etc/empty"}}, nil, ""},
		{"relative", []*agentpb.ContainerFile{f("etc/a")}, nil, "clean absolute"},
		{"unclean", []*agentpb.ContainerFile{f("/etc/../a")}, nil, "clean absolute"},
		{"proc", []*agentpb.ContainerFile{f("/proc/x")}, nil, "/proc"},
		{"dev", []*agentpb.ContainerFile{f("/dev/x")}, nil, "/dev"},
		{"root", []*agentpb.ContainerFile{f("/")}, nil, "clean absolute"},
		{"too big", []*agentpb.ContainerFile{big}, nil, "64 KiB"},
		{"duplicate", []*agentpb.ContainerFile{f("/a"), f("/a")}, nil, "duplicate"},
		{"file inside file", []*agentpb.ContainerFile{f("/a"), f("/a/b")}, nil, "cannot be inside"},
		{"setuid", []*agentpb.ContainerFile{{Path: "/a", Mode: 0o4755}}, nil, "mode"},
		{"under a volume", []*agentpb.ContainerFile{f("/data/c.yml")}, []*agentpb.VolumeMount{{Name: "v", MountPath: "/data"}}, "hide"},
		{"parent of a volume", []*agentpb.ContainerFile{f("/data")}, []*agentpb.VolumeMount{{Name: "v", MountPath: "/data/sub"}}, "overlaps"},
		{"equal to a volume", []*agentpb.ContainerFile{f("/data")}, []*agentpb.VolumeMount{{Name: "v", MountPath: "/data"}}, "overlaps"},
		{"beside a volume", []*agentpb.ContainerFile{f("/database.yml")}, []*agentpb.VolumeMount{{Name: "v", MountPath: "/data"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := validReq()
			req.ConfigFiles, req.Volumes = tc.files, tc.volumes
			err := validateRun(req)
			if tc.bad == "" && err != nil || tc.bad != "" && (err == nil || !strings.Contains(err.Error(), tc.bad)) {
				t.Fatalf("want %q, got %v", tc.bad, err)
			}
		})
	}
	t.Run("too many and too large together", func(t *testing.T) {
		req := validReq()
		for range 17 {
			req.ConfigFiles = append(req.ConfigFiles, f("/a"+strings.Repeat("x", len(req.ConfigFiles))))
		}
		if err := validateRun(req); err == nil || !strings.Contains(err.Error(), "at most 16") {
			t.Fatalf("17 files: %v", err)
		}
		req.ConfigFiles = nil
		for i := range 5 {
			req.ConfigFiles = append(req.ConfigFiles, &agentpb.ContainerFile{Path: "/f" + string(rune('a'+i)), Content: make([]byte, 60<<10)})
		}
		if err := validateRun(req); err == nil || !strings.Contains(err.Error(), "in total") {
			t.Fatalf("300 KiB: %v", err)
		}
	})
	t.Run("error never holds content", func(t *testing.T) {
		req := validReq()
		req.ConfigFiles = []*agentpb.ContainerFile{{Path: "/proc/x", Content: []byte("hunter2-secret")}}
		if err := validateRun(req); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("rejects overlap with container TLS files dir when Files non-empty", func(t *testing.T) {
		for _, p := range []string{FilesDir + "/ca.crt", FilesDir, "/etc"} {
			req := validReq()
			req.Files = []*agentpb.ContainerFile{{Path: FilesDir + "/ca.crt", Content: []byte("pem"), Mode: 0o400}}
			req.ConfigFiles = []*agentpb.ContainerFile{f(p)}
			if err := validateRun(req); err == nil || !strings.Contains(err.Error(), "container TLS files") {
				t.Fatalf("path %s: err = %v, want TLS files overlap error", p, err)
			}
		}
		// Allowed when req.Files is empty.
		req := validReq()
		req.ConfigFiles = []*agentpb.ContainerFile{f(FilesDir + "/app.conf")}
		if err := validateRun(req); err != nil {
			t.Fatalf("without req.Files, %s should be allowed: %v", FilesDir+"/app.conf", err)
		}
	})
}

func TestConfigFilesArchive(t *testing.T) {
	buf, err := configFilesArchive([]*agentpb.ContainerFile{
		{Path: "/etc/prometheus/prometheus.yml", Content: []byte("global: {}\n"), Mode: 0o444, Uid: 65534, Gid: 65534},
		{Path: "/app.cfg", Content: []byte("k=v"), Mode: 0o600},
		{Path: "/default-mode.cfg", Content: []byte("d=1"), Mode: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(buf)
	type ent struct {
		mode     int64
		uid, gid int
		body     string
	}
	got := map[string]ent{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag != tar.TypeReg {
			t.Fatalf("%s is not a regular file: no directory entries may reset an existing directory", h.Name)
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = ent{h.Mode, h.Uid, h.Gid, string(b)}
	}
	if len(got) != 3 || got["etc/prometheus/prometheus.yml"] != (ent{0o444, 65534, 65534, "global: {}\n"}) || got["app.cfg"] != (ent{0o600, 0, 0, "k=v"}) || got["default-mode.cfg"] != (ent{0o444, 0, 0, "d=1"}) {
		t.Fatalf("archive: %+v", got)
	}
}

// Config files do not touch the files label (database TLS only) nor the image entrypoint; the
// service's own entrypoint replaces it and keeps the command as arguments.
func TestCreateOptionsEntrypointAndConfigFiles(t *testing.T) {
	ip := netip.MustParseAddr("127.0.0.1")
	req := validReq()
	req.Command = []string{"--config.file=/etc/p.yml"}
	req.ConfigFiles = []*agentpb.ContainerFile{{Path: "/etc/p.yml", Content: []byte("top secret"), Mode: 0o444}}
	c := createOptions(req, ip, "").Config
	if len(c.Entrypoint) != 0 || strings.Join(c.Cmd, " ") != "--config.file=/etc/p.yml" || c.Labels[LabelFiles] != "" {
		t.Fatalf("config files changed the entrypoint or label: %v %v %v", c.Entrypoint, c.Cmd, c.Labels)
	}
	for _, v := range c.Labels {
		if strings.Contains(v, "secret") {
			t.Fatal("content in a label")
		}
	}
	req.Entrypoint = []string{"/bin/prometheus", "--web.config.file=/etc/web.yml"}
	c = createOptions(req, ip, "").Config
	if strings.Join(c.Entrypoint, "|") != "/bin/prometheus|--web.config.file=/etc/web.yml" || strings.Join(c.Cmd, "|") != "--config.file=/etc/p.yml" {
		t.Fatalf("entrypoint %v cmd %v", c.Entrypoint, c.Cmd)
	}
	req.Command = nil
	c = createOptions(req, ip, "").Config
	if len(c.Entrypoint) != 2 || len(c.Cmd) != 0 {
		t.Fatalf("entrypoint without command: %v %v", c.Entrypoint, c.Cmd)
	}
	req.Entrypoint = []string{""}
	if err := validateRun(func() *agentpb.RunContainer { r := validReq(); r.Entrypoint = req.Entrypoint; return r }()); err == nil {
		t.Fatal("empty entrypoint program accepted")
	}
}

// What the engine receives for a container that has a user: no copyUIDGID (which would make
// the daemon replace every owner with the container's user), and headers with the declared
// owners.
func TestCopyConfigFilesKeepsDeclaredOwners(t *testing.T) {
	var query string
	owners := map[string][2]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/archive") {
			http.NotFound(w, r)
			return
		}
		query = r.URL.RawQuery
		tr := tar.NewReader(r.Body)
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			owners[h.Name] = [2]int{h.Uid, h.Gid}
		}
	}))
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runtime{cli: cli, log: slog.New(slog.DiscardHandler)}
	err = r.copyConfigFiles(context.Background(), "c1", []*agentpb.ContainerFile{
		{Path: "/etc/secret", Content: []byte("x"), Mode: 0o400, Uid: 0, Gid: 0},
		{Path: "/etc/app.cfg", Content: []byte("y"), Mode: 0o444, Uid: 65534, Gid: 65534},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(query, "copyUIDGID") {
		t.Fatalf("copyUIDGID requested: %q", query)
	}
	if owners["etc/secret"] != [2]int{0, 0} || owners["etc/app.cfg"] != [2]int{65534, 65534} {
		t.Fatalf("owners %v", owners)
	}
}
