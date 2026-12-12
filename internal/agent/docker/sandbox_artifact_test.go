package docker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/staticbundle"
)

func artifactTar(t *testing.T, entries ...tarSpec) []byte {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(buildTarGz(t, entries)))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSandboxPublishArtifactWithoutExecdir(t *testing.T) {
	const secret = "not-for-publication"
	red := redact.New([]string{secret})
	src := artifactTar(t,
		tarSpec{hdr: tar.Header{Name: "project/.env"}, body: []byte("sibling")},
		tarSpec{hdr: tar.Header{Name: "project/out/", Typeflag: tar.TypeDir}},
		tarSpec{hdr: tar.Header{Name: "project/out/index.html", Uname: secret, PAXRecords: map[string]string{"X-Origin": secret}}, body: []byte("public " + secret)},
		tarSpec{hdr: tar.Header{Name: "project/out/assets/main.css"}, body: []byte("body {}")},
	)
	for _, directory := range []bool{false, true} {
		name := "/home/user/project/out"
		typ := "directory"
		if !directory {
			name += "/index.html"
			typ = "regular file"
		}
		se := &scriptedExec{t: t, steps: []scriptedStep{{stdout: []byte(name + "\n")}, {stdout: []byte(typ + "\n")}}}
		if !directory {
			se.steps = append(se.steps, scriptedStep{stdout: []byte("1\n")})
		}
		se.steps = append(se.steps, scriptedStep{code: 1}, scriptedStep{stdout: src})
		var dst bytes.Buffer
		archive, err := exportArtifact(context.Background(), se, "ctr", name, &dst, red)
		if err != nil || archive != directory {
			t.Fatalf("%s: archive=%t, %v", name, archive, err)
		}
		cmd := se.calls[len(se.calls)-1]
		if cmd.User != SandboxUser || !slices.Contains(cmd.Env, "TAR_OPTIONS=") || !slices.Equal(cmd.Cmd, []string{"tar", "-cf", "-", "-C", SandboxHomeDir, "--", "project"}) {
			t.Fatalf("unexpected sandbox command: %s %q", cmd.User, cmd.Cmd)
		}
		if !archive {
			if got := dst.String(); got != "public ***" {
				t.Errorf("expected redacted file, got %d bytes", len(got))
			}
			continue
		}
		gz, err := gzip.NewReader(&dst)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(gz)
		if err != nil {
			t.Fatal(err)
		}
		gz.Close()
		if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte("sibling")) {
			t.Fatal("secret or sibling in exported archive")
		}
		path := filepath.Join(t.TempDir(), "test.site")
		if _, err := staticbundle.PackTar(bytes.NewReader(raw), path, staticbundle.PackOptions{}); err != nil {
			t.Fatal(err)
		}
		b, err := staticbundle.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		if len(b.Manifest().Files) != 2 {
			t.Fatalf("unexpected entries: %d", len(b.Manifest().Files))
		}
		for file, want := range map[string]string{"index.html": "public ***", "assets/main.css": "body {}"} {
			entry, ok := b.Lookup(file)
			if !ok {
				t.Fatalf("missing %q", file)
			}
			data, err := io.ReadAll(entry.RawReader())
			if err != nil || string(data) != want {
				t.Errorf("bad contents of %q", file)
			}
		}
	}
}

func TestSandboxPublishArtifactSelection(t *testing.T) {
	const parent = "/home/user/web[1]/build*"
	for _, directory := range []bool{false, true} {
		name, typ, entry := parent+"/out?", "directory", "./out?/index.html"
		if !directory {
			name, typ, entry = parent+"/-a?.html", "regular file", "./-a?.html"
		}
		se := &scriptedExec{t: t, steps: []scriptedStep{{stdout: []byte(name + "\n")}, {stdout: []byte(typ + "\n")}}}
		if !directory {
			se.steps = append(se.steps, scriptedStep{stdout: []byte("1\n")})
		}
		src := artifactTar(t, tarSpec{hdr: tar.Header{Name: entry}, body: []byte("ok")})
		se.steps = append(se.steps, scriptedStep{}, scriptedStep{stdout: src})
		var dst bytes.Buffer
		archive, err := exportArtifact(t.Context(), se, "ctr", name, &dst, nil)
		if err != nil || archive != directory {
			t.Fatalf("%s: archive=%t, %v", name, archive, err)
		}
		cmd := se.calls[len(se.calls)-1]
		want := []string{"find", "-P", "--", "/home/user/web[1]", "-path",
			"/home/user/web\\[1\\]/build\\*/" + strings.ReplaceAll(strings.TrimPrefix(name, parent+"/"), "?", "\\?"),
			"-prune", "-execdir", "tar", "-cf", "-", "--", "{}", "+", "-o",
			"!", "-path", "/home/user/web\\[1\\]/build\\*", "!", "-path", "/home/user/web\\[1\\]", "-prune"}
		if cmd.User != SandboxUser || !slices.Contains(cmd.Env, systemExecPath) || !slices.Contains(cmd.Env, "TAR_OPTIONS=") || !slices.Equal(cmd.Cmd, want) {
			t.Fatalf("unexpected sandbox command: %s %q", cmd.User, cmd.Cmd)
		}
		if !archive {
			if dst.String() != "ok" {
				t.Fatalf("wrong file contents: %q", dst.String())
			}
			continue
		}
		gz, err := gzip.NewReader(&dst)
		if err != nil {
			t.Fatal(err)
		}
		header, err := tar.NewReader(gz).Next()
		gz.Close()
		if err != nil || header.Name != "index.html" {
			t.Fatalf("wrong directory root: %v, %v", header, err)
		}
	}
}

func TestSandboxPublishArtifactNoFallbackAfterFindFailure(t *testing.T) {
	const name = "/home/user/web/build"
	se := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte(name + "\n")}, {stdout: []byte("directory\n")}, {}, {code: 1},
	}}
	if _, err := exportArtifact(t.Context(), se, "ctr", name, io.Discard, nil); err == nil || len(se.calls) != 4 {
		t.Fatalf("failed selection retried: err=%v, calls=%d", err, len(se.calls))
	}
}

func TestSandboxPublishRejectsUnsafePaths(t *testing.T) {
	var r Runtime
	for _, name := range []string{"/tmp/output", "/etc/config", "/home/user/../foo", "/home/user-other/ok", "/home/user//file", "./file"} {
		if _, err := r.SandboxPublishStatic(context.Background(), "sbx_1", "org_a", name, io.Discard); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, tc := range []struct{ name, canonical, typ, links string }{
		{"/home/user/site", "/etc/config", "regular file", "1"},
		{"/home/user/site", "/home/user/elsewhere", "regular file", "1"},
		{"/home/user/site", "/home/user/site", "fifo", "1"},
		{"/home/user/site", "/home/user/site", "regular file", "2"},
	} {
		se := &scriptedExec{t: t, steps: []scriptedStep{{stdout: []byte(tc.canonical + "\n")}, {stdout: []byte(tc.typ + "\n")}, {stdout: []byte(tc.links + "\n")}}}
		if _, err := exportArtifact(context.Background(), se, "ctr", tc.name, io.Discard, nil); err == nil || se.calls[len(se.calls)-1].Cmd[0] == "tar" {
			t.Errorf("accepted unsafe artifact %+v", tc)
		}
	}
}

func TestSandboxPublishRejectsUnsafeArchive(t *testing.T) {
	red := redact.New([]string{"my-secret"})
	good := tarSpec{hdr: tar.Header{Name: "dist/index.html"}, body: []byte("ok")}
	for _, bad := range []tar.Header{
		{Name: "dist/index.html"},
		{Name: "dist/../elsewhere"},
		{Name: "dist/.git/config"},
		{Name: "dist/my-secret.txt"},
		{Name: "dist/data", Typeflag: tar.TypeSymlink, Linkname: "/home/user/file"},
		{Name: "dist/link", Typeflag: tar.TypeLink, Linkname: "dist/index.html"},
		{Name: "dist/pipe", Typeflag: tar.TypeFifo},
	} {
		src := artifactTar(t, good, tarSpec{hdr: bad})
		if err := filterArtifactTar(bytes.NewReader(src), io.Discard, "dist", true, red); err == nil {
			t.Errorf("accepted unsafe entry %q", bad.Name)
		}
	}
	src := artifactTar(t, tarSpec{hdr: tar.Header{Name: "./", Typeflag: tar.TypeDir}}, good)
	if err := filterArtifactTar(bytes.NewReader(src), io.Discard, "", true, nil); err != nil {
		t.Errorf("home directory export failed: %v", err)
	}
	if err := filterArtifactTar(bytes.NewReader(src), io.Discard, "missing", true, nil); err == nil {
		t.Fatal("missing selection produced a successful upload")
	}
}

func TestSandboxPublishLargeRedactedEntry(t *testing.T) {
	const secret = "unpublished-secret"
	raw := strings.Repeat("x", sandboxStreamTarRedactMemCap) + secret
	src := artifactTar(t, tarSpec{hdr: tar.Header{Name: "dist/data.txt"}, body: []byte(raw)})
	var out bytes.Buffer
	if err := filterArtifactTar(bytes.NewReader(src), &out, "dist", true, redact.New([]string{secret})); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	h, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	if h.Size != sandboxStreamTarRedactMemCap+3 {
		t.Fatal("large file header did not reflect redaction")
	}
	v, err := io.ReadAll(tr)
	if err != nil || !bytes.HasSuffix(v, []byte("***")) {
		t.Error("large file redaction failed")
	}
}
