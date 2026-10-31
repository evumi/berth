package docker

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
)

func TestValidateFiles(t *testing.T) {
	ok := func(p string) *agentpb.ContainerFile {
		return &agentpb.ContainerFile{Path: p, Content: []byte("x"), Mode: 0o600, Uid: 70, Gid: 70}
	}
	tests := []struct {
		name  string
		files []*agentpb.ContainerFile
		bad   bool
	}{
		{"none", nil, false},
		{"cert and key", []*agentpb.ContainerFile{ok("/etc/berth-tls/server.crt"), ok("/etc/berth-tls/server.key")}, false},
		{"relative", []*agentpb.ContainerFile{ok("etc/berth-tls/server.key")}, true},
		{"outside dir", []*agentpb.ContainerFile{ok("/etc/passwd")}, true},
		{"dir itself", []*agentpb.ContainerFile{ok("/etc/berth-tls")}, true},
		{"prefix sibling", []*agentpb.ContainerFile{ok("/etc/berth-tlsx/server.key")}, true},
		{"dot dot", []*agentpb.ContainerFile{ok("/etc/berth-tls/../passwd")}, true},
		{"unclean", []*agentpb.ContainerFile{ok("/etc/berth-tls//server.key")}, true},
		{"nul", []*agentpb.ContainerFile{ok("/etc/berth-tls/a\x00b")}, true},
		{"duplicate", []*agentpb.ContainerFile{ok("/etc/berth-tls/server.key"), ok("/etc/berth-tls/server.key")}, true},
		{"empty content", []*agentpb.ContainerFile{{Path: "/etc/berth-tls/server.key", Mode: 0o600}}, true},
		{"oversize content", []*agentpb.ContainerFile{{Path: "/etc/berth-tls/server.key", Content: make([]byte, maxFileBytes+1), Mode: 0o600}}, true},
		{"setuid mode", []*agentpb.ContainerFile{{Path: "/etc/berth-tls/server.key", Content: []byte("x"), Mode: 0o4000}}, true},
		{"negative uid", []*agentpb.ContainerFile{{Path: "/etc/berth-tls/server.key", Content: []byte("x"), Mode: 0o600, Uid: -1}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateFiles(tt.files)
			if (err != nil) != tt.bad {
				t.Fatalf("validateFiles error = %v, want bad=%v", err, tt.bad)
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Fatalf("error %v does not wrap ErrInvalid", err)
			}
		})
	}
}

func TestFilesArchive(t *testing.T) {
	files := []*agentpb.ContainerFile{
		{Path: "/etc/berth-tls/server.crt", Content: []byte("CERT"), Mode: 0o644, Uid: 70, Gid: 70},
		{Path: "/etc/berth-tls/server.key", Content: []byte("KEY"), Mode: 0o600, Uid: 70, Gid: 71},
	}
	buf, err := filesArchive(files)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(buf.Bytes()))
	want := []struct {
		name     string
		typ      byte
		mode     int64
		uid, gid int
		body     string
	}{
		{"etc/berth-tls/", tar.TypeDir, 0o755, 0, 0, ""},
		{"etc/berth-tls/server.crt", tar.TypeReg, 0o644, 70, 70, "CERT"},
		{"etc/berth-tls/server.key", tar.TypeReg, 0o600, 70, 71, "KEY"},
	}
	for _, w := range want {
		h, err := tr.Next()
		if err != nil {
			t.Fatalf("entry %s: %v", w.name, err)
		}
		if h.Name != w.name || h.Typeflag != w.typ || h.Mode != w.mode || h.Uid != w.uid || h.Gid != w.gid {
			t.Fatalf("header %+v, want %+v", h, w)
		}
		body, _ := io.ReadAll(tr)
		if string(body) != w.body {
			t.Fatalf("%s body %q, want %q", w.name, body, w.body)
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatalf("archive has extra entries: %v", err)
	}
}

func TestValidateRunChecksFiles(t *testing.T) {
	req := &agentpb.RunContainer{
		InstanceId: "inst1", Name: "berth-db-inst1", Image: "postgres:17-alpine",
		Files: []*agentpb.ContainerFile{{Path: "/etc/shadow", Content: []byte("x"), Mode: 0o600}},
	}
	if err := validateRun(req); !errors.Is(err, ErrInvalid) {
		t.Fatalf("validateRun with a file outside %s = %v, want ErrInvalid", FilesDir, err)
	}
	req.Files[0].Path = "/etc/berth-tls/server.key"
	if err := validateRun(req); err != nil {
		t.Fatalf("validateRun with a valid file: %v", err)
	}
}

const testKeyPEM = "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7\nqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7MIIEvQIBADANBg\n-----END PRIVATE KEY-----\n"

// A container's files are redacted like its env values: whole, per line and encoded.
func TestFileSecretsRedactKeyMaterial(t *testing.T) {
	files := []*agentpb.ContainerFile{
		{Path: "/etc/berth-tls/server.key", Content: []byte(testKeyPEM), Mode: 0o600},
		{Path: "/etc/berth-tls/server.crt", Content: []byte("CERTIFICATE-BODY"), Mode: 0o644},
	}
	red := redact.New(fileSecrets(files))
	for _, line := range []string{
		"key leaked: MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7 end",
		"whole: " + testKeyPEM,
		"cert: CERTIFICATE-BODY",
	} {
		if got := red.String(line); strings.Contains(got, "MIIEvQ") || strings.Contains(got, "CERTIFICATE-BODY") {
			t.Fatalf("not redacted: %q", got)
		}
	}
	if fileSecrets(nil) != nil {
		t.Fatal("no files, no values")
	}
}

// After an agent restart the files are read back from the container (CopyFromContainer of
// FilesDir): every labeled path must be there, unlabeled entries are ignored.
func TestSecretsFromFilesArchive(t *testing.T) {
	archive := func(entries map[string]string) *bytes.Buffer {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "berth-tls/", Mode: 0o755})
		for name, content := range entries {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "berth-tls/" + name, Mode: 0o600, Size: int64(len(content))})
			_, _ = tw.Write([]byte(content))
		}
		_ = tw.Close()
		return &buf
	}
	label := filesLabel([]*agentpb.ContainerFile{{Path: "/etc/berth-tls/server.key"}, {Path: "/etc/berth-tls/server.crt"}})

	got, err := secretsFromFilesArchive(archive(map[string]string{"server.key": testKeyPEM, "server.crt": "CERT-BODY", "other": "ignored"}), label)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !(got[0] == testKeyPEM || got[1] == testKeyPEM) || (got[0] == "ignored" || got[1] == "ignored") {
		t.Fatalf("values %q", got)
	}
	if _, err := secretsFromFilesArchive(archive(map[string]string{"server.key": testKeyPEM}), label); err == nil {
		t.Fatal("a labeled file missing from the container must fail closed")
	}
	if _, err := secretsFromFilesArchive(archive(map[string]string{"server.key": strings.Repeat("x", maxFileBytes+1), "server.crt": "c"}), label); err == nil {
		t.Fatal("oversize file accepted")
	}
	if _, err := secretsFromFilesArchive(archive(nil), "not json"); err == nil {
		t.Fatal("bad label accepted")
	}
	if got, err := secretsFromFilesArchive(archive(nil), filesLabel(nil)); err == nil || got != nil {
		// An empty label is never written; the runtime skips the read entirely.
		t.Logf("empty label: %v %v", got, err)
	}
}
