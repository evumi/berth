package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"path"
	"strings"

	"github.com/klauspost/compress/gzip"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/staticbundle"
)

// SandboxPublishStatic exports a single file or the contents of a directory.
// The worker gets no panel credentials or upload token.
func (r *Runtime) SandboxPublishStatic(ctx context.Context, sandboxID, orgID, name string, dst io.Writer) (bool, error) {
	if !sandboxIDRE.MatchString(sandboxID) || !sandboxIDRE.MatchString(orgID) {
		return false, invalid("invalid sandbox or org")
	}
	clean, err := validateSandboxFilePath("read", name)
	if err != nil || !sandboxPathUnderHome(clean) {
		return false, invalid("invalid artifact path")
	}
	ins, err := r.runningSandboxContainer(ctx, sandboxID, orgID)
	if err != nil {
		return false, err
	}
	return exportArtifact(ctx, r.cli, ins.ID, clean, dst, r.sandboxRedactor(sandboxID, ins, nil))
}

func exportArtifact(ctx context.Context, cli ExecClient, id, clean string, dst io.Writer, red *redact.Redactor) (bool, error) {
	canon, typ, exists, err := resolveSandboxCanonicalPath(ctx, cli, id, clean)
	if err != nil || !exists || canon != clean || !sandboxPathUnderHome(canon) {
		return false, invalid("artifact path must exist inside the workspace without links")
	}
	directory := typ == "directory"
	if !directory {
		if !isRegularFileType(typ) {
			return false, invalid("expected an ordinary file or directory")
		}
		links, code, err := execIO(ctx, cli, id, SandboxUser, []string{"stat", "-c", "%h", "--", clean}, nil, 64)
		if err != nil || code != 0 || strings.TrimSpace(string(links)) != "1" {
			return false, invalid("artifact file must not have hard links")
		}
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(clean, SandboxHomeDir), "/")
	if rel != "" {
		if _, err := staticbundle.CleanPath(rel); err != nil {
			return false, invalid("invalid artifact path")
		}
	}
	top, _, nested := strings.Cut(rel, "/")
	if top == "" {
		top = "."
	}
	// Minimal images without find -execdir keep the bounded top-level
	// export. Never hand tar a multi-component path through mutable parents.
	argv := []string{"tar", "-cf", "-", "-C", SandboxHomeDir, "--", top}
	if nested {
		// Probe the exact syntax without descending or executing a command.
		probe := []string{"find", "-P", "--", SandboxHomeDir, "-prune", "-o", "-execdir", "true", "{}", "+"}
		_, code, err := execIO(ctx, cli, id, SandboxUser, probe, nil, 1024)
		if err != nil {
			return false, err
		}
		if code == 0 {
			argv = artifactFindCommand(clean, top)
			rel = path.Base(rel)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := execStreamOutLimited(ctx, cli, id, SandboxUser, argv, pw, core.MaxSandboxStreamFileBytes, nil)
		_ = pw.CloseWithError(err)
		done <- err
	}()
	err = filterArtifactTar(pr, dst, rel, directory, red)
	if err == nil {
		// GNU tar pads to its blocking factor past the two end records.
		_, err = io.Copy(io.Discard, pr)
	}
	_ = pr.Close()
	cancel()
	return directory, errors.Join(err, <-done)
}

// find walks from a single child of the fixed mount without following links.
// Only descend through exact ancestors, then run tar from the open parent
// directory. The stream limits apply to the selection, even for a tiny dist
// directory next to a very large node_modules.
func artifactFindCommand(clean, top string) []string {
	escape := strings.NewReplacer("*", "\\*", "?", "\\?", "[", "\\[", "]", "\\]")
	start := SandboxHomeDir + "/" + top
	argv := []string{"find", "-P", "--", start, "-path", escape.Replace(clean),
		"-prune", "-execdir", "tar", "-cf", "-", "--", "{}", "+", "-o"}
	for p := path.Dir(clean); len(p) >= len(start); p = path.Dir(p) {
		argv = append(argv, "!", "-path", escape.Replace(p))
	}
	return append(argv, "-prune")
}

func filterArtifactTar(src io.Reader, dst io.Writer, root string, directory bool, red *redact.Redactor) error {
	tr := tar.NewReader(src)
	lim := &streamLimitWriter{w: dst, max: staticbundle.MaxBundleBytes}
	var gz *gzip.Writer
	var tw *tar.Writer
	if directory {
		gz, _ = gzip.NewWriterLevel(lim, gzip.BestSpeed)
		tw = tar.NewWriter(gz)
	}
	seen := make(map[string]bool)
	var total int64
	for n := 0; ; n++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if n >= sandboxStreamMaxTarEntries {
			return invalid("too many sandbox entries")
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		if (h.Name == "./" || name == ".") && h.Typeflag == tar.TypeDir {
			continue
		}
		if name == "" || path.Clean(name) != name || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return invalid("invalid archive path")
		}
		if root != "" && name != root && !strings.HasPrefix(name, root+"/") {
			continue
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA {
			return invalid("artifact contains a link or special file")
		}
		if !directory && name != root || directory && name == root {
			return invalid("artifact changed while being exported")
		}
		if directory {
			name = strings.TrimPrefix(name, root+"/")
		}
		if _, err := staticbundle.CleanPath(name); err != nil || seen[name] || red != nil && red.String(name) != name {
			return invalid("invalid or duplicate artifact entry")
		}
		if h.Size < 0 || h.Size > staticbundle.MaxFileBytes || len(seen) >= staticbundle.MaxFiles || total+h.Size > staticbundle.MaxBundleBytes {
			return invalid("artifact exceeds static file limits")
		}
		seen[name] = true
		total += h.Size
		// Never copy PAX records, uid/gid, names, or other metadata from a sandbox.
		hdr := &tar.Header{Name: name, Mode: 0644, Typeflag: tar.TypeReg, Size: h.Size}
		var out io.Writer = lim
		var reader io.Reader = tr
		if red != nil && !red.Empty() {
			if directory && h.Size > sandboxStreamTarRedactMemCap {
				if err := writeRedactedLargeTarEntry(tw, hdr, tr, red); err != nil {
					return err
				}
				continue
			}
			if !directory {
				rw := &redactStreamWriter{st: redact.NewStream(red), dst: out}
				if _, err := io.Copy(rw, tr); err != nil {
					return err
				}
				if err := rw.Flush(); err != nil {
					return err
				}
				continue
			}
			data, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			data = red.Redact(data)
			hdr.Size = int64(len(data))
			reader = bytes.NewReader(data)
		}
		if directory {
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			out = tw
		}
		if _, err := io.Copy(out, reader); err != nil {
			return err
		}
	}
	if len(seen) == 0 {
		return invalid("empty artifact")
	}
	if directory {
		if err := tw.Close(); err != nil {
			return err
		}
		return gz.Close()
	}
	return nil
}
