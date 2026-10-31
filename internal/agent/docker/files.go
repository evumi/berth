package docker

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// FilesDir is the only directory RunContainer.files may write to: database TLS material.
const FilesDir = "/etc/berth-tls"

// maxFileBytes bounds one file; a TLS key or certificate is far below it.
const maxFileBytes = 64 << 10

// ValidateFiles exposes validateFiles to dbcontrol's external_tls_rotate, which writes files
// into an already-running container (CopyToContainer) under the same rules RunContainer.files
// enforces at create time: paths confined to FilesDir, one level deep, 1..64 KiB each.
func ValidateFiles(files []*agentpb.ContainerFile) error { return validateFiles(files) }

// FilesArchive exposes filesArchive to dbcontrol's external_tls_rotate.
func FilesArchive(files []*agentpb.ContainerFile) (*bytes.Buffer, error) { return filesArchive(files) }

func validateFiles(files []*agentpb.ContainerFile) error {
	seen := map[string]bool{}
	for _, f := range files {
		p := f.GetPath()
		if !path.IsAbs(p) || path.Clean(p) != p || !strings.HasPrefix(p, FilesDir+"/") || strings.ContainsAny(p, "\x00") || strings.Contains(strings.TrimPrefix(p, FilesDir+"/"), "/") {
			return invalid("file path %q must be a clean absolute path under %s/", p, FilesDir)
		}
		if seen[p] {
			return invalid("duplicate file path %q", p)
		}
		seen[p] = true
		if len(f.GetContent()) == 0 || len(f.GetContent()) > maxFileBytes {
			return invalid("file %q must be between 1 and %d bytes", p, maxFileBytes)
		}
		if m := f.GetMode(); m < 0 || m > 0o777 {
			return invalid("file %q mode %o", p, m)
		}
		if f.GetUid() < 0 || f.GetGid() < 0 {
			return invalid("file %q owner", p)
		}
	}
	return nil
}

// filesArchive is a tar stream that creates FilesDir and the files with their owners, for
// CopyToContainer at "/" with CopyUIDGID. The content is never part of an error.
func filesArchive(files []*agentpb.ContainerFile) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	mod := time.Unix(0, 0)
	dir := strings.TrimPrefix(FilesDir, "/") + "/"
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: dir, Mode: 0o755, ModTime: mod}); err != nil {
		return nil, err
	}
	for _, f := range files {
		h := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     strings.TrimPrefix(f.GetPath(), "/"),
			Mode:     int64(f.GetMode()),
			Size:     int64(len(f.GetContent())),
			Uid:      int(f.GetUid()),
			Gid:      int(f.GetGid()),
			ModTime:  mod,
		}
		if err := tw.WriteHeader(h); err != nil {
			return nil, fmt.Errorf("write file archive: %w", err)
		}
		if _, err := tw.Write(f.GetContent()); err != nil {
			return nil, fmt.Errorf("write file archive: %w", err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("write file archive: %w", err)
	}
	return &buf, nil
}

// filesLabel is the LabelFiles value: the paths of the container's files (never their
// content), so an agent that restarts knows which files to read back for log redaction.
func filesLabel(files []*agentpb.ContainerFile) string {
	if len(files) == 0 {
		return ""
	}
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.GetPath())
	}
	b, _ := json.Marshal(paths)
	return string(b)
}

// fileSecrets is what the redactor gets for the container's files: each content as one value,
// so its lines (a PEM key's base64 rows), whole value and encodings are masked like an env
// value's (rule 5).
func fileSecrets(files []*agentpb.ContainerFile) []string {
	var out []string
	for _, f := range files {
		if c := f.GetContent(); len(c) > 0 {
			out = append(out, string(c))
		}
	}
	return out
}

// secretsFromFilesArchive reads the labeled files out of a CopyFromContainer tar of FilesDir:
// the redaction set of a container the agent did not start in this process. Every labeled
// path must be present, otherwise redaction would be incomplete and the caller fails closed.
func secretsFromFilesArchive(r io.Reader, label string) ([]string, error) {
	var paths []string
	if err := json.Unmarshal([]byte(label), &paths); err != nil {
		return nil, fmt.Errorf("container files label: %w", err)
	}
	want := map[string]bool{}
	for _, p := range paths {
		want[p] = true
	}
	tr := tar.NewReader(r)
	var out []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read container files: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		// The archive is rooted at FilesDir's base name ("berth-tls/server.key").
		p := path.Join(path.Dir(FilesDir), h.Name)
		if !want[p] {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(tr, maxFileBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read container file: %w", err)
		}
		if len(b) > maxFileBytes {
			return nil, fmt.Errorf("container file %s larger than %d bytes", p, maxFileBytes)
		}
		if len(b) > 0 {
			out = append(out, string(b))
		}
		delete(want, p)
	}
	if len(want) > 0 {
		return nil, fmt.Errorf("container files missing from %s: %d", FilesDir, len(want))
	}
	return out, nil
}
