package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// validateConfigFiles checks RunContainer.config_files: the same limits the panel enforces
// (an agent must not trust the stream blindly), and no file under a volume mount, where the
// volume would hide it. Errors name paths and sizes, never content.
func validateConfigFiles(req *agentpb.RunContainer) error {
	files := make([]core.ServiceFile, 0, len(req.GetConfigFiles()))
	for _, f := range req.GetConfigFiles() {
		if err := core.ValidateServiceFile(f.GetPath(), int(f.GetMode()), int(f.GetUid()), int(f.GetGid()), len(f.GetContent())); err != nil {
			return invalid("config file %q: %v", f.GetPath(), err)
		}
		files = append(files, core.ServiceFile{Path: f.GetPath(), Size: len(f.GetContent())})
		for _, v := range req.GetVolumes() {
			if m := v.GetMountPath(); core.PathsOverlap(f.GetPath(), m) {
				return invalid("config file %q overlaps the volume mounted at %s, which would hide or conflict with it", f.GetPath(), m)
			}
		}
		if len(req.GetFiles()) > 0 && core.PathsOverlap(f.GetPath(), FilesDir) {
			return invalid("config file %q must not overlap container TLS files (%s)", f.GetPath(), FilesDir)
		}
	}
	if err := core.ValidateServiceFileSet(files); err != nil {
		return invalid("%v", err)
	}
	return nil
}

// validateEntrypoint bounds the entrypoint argv. It is exec form and never reaches a shell.
func validateEntrypoint(req *agentpb.RunContainer) error {
	ep := req.GetEntrypoint()
	if len(ep) > 64 {
		return invalid("entrypoint has too many arguments")
	}
	for i, a := range ep {
		if len(a) > 4096 || strings.ContainsRune(a, 0) {
			return invalid("entrypoint arguments must be under 4 KiB and contain no NUL")
		}
		if i == 0 && a == "" {
			return invalid("entrypoint program must not be empty")
		}
	}
	return nil
}

// configFilesArchive is the tar stream of the files, with their owners and modes, for
// CopyToContainer at "/". It has no directory entries: the engine creates missing parents
// (root-owned, 0755) and leaves existing ones, such as /etc, as they are.
func configFilesArchive(files []*agentpb.ContainerFile) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	mod := time.Unix(0, 0)
	for _, f := range files {
		mode := int64(f.GetMode())
		if mode == 0 {
			mode = core.DefaultServiceFileMode
		}
		h := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     strings.TrimPrefix(path.Clean(f.GetPath()), "/"),
			Mode:     mode,
			Size:     int64(len(f.GetContent())),
			Uid:      int(f.GetUid()),
			Gid:      int(f.GetGid()),
			ModTime:  mod,
		}
		if err := tw.WriteHeader(h); err != nil {
			return nil, fmt.Errorf("write config file archive: %w", err)
		}
		if _, err := tw.Write(f.GetContent()); err != nil {
			return nil, fmt.Errorf("write config file archive: %w", err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("write config file archive: %w", err)
	}
	return &buf, nil
}

// copyConfigFiles writes the service's config files into the stopped container before it
// starts: the engine's archive API, no host path, no shell. It is a no-op without files.
func (r *Runtime) copyConfigFiles(ctx context.Context, id string, files []*agentpb.ContainerFile) error {
	if len(files) == 0 {
		return nil
	}
	tarball, err := configFilesArchive(files)
	if err != nil {
		return err
	}
	// CopyUIDGID stays false: with it the daemon replaces every owner in the archive with the
	// container's user (Config.User, the run-as user or the image's USER), resolved from the
	// host's passwd on older engines, which would discard the file's declared uid/gid and
	// could fail the start for a USER the host does not know. The tar headers carry the owner.
	if _, err := r.cli.CopyToContainer(ctx, id, client.CopyToContainerOptions{
		DestinationPath: "/", Content: tarball,
	}); err != nil {
		// The engine's message may quote a path; it never holds content.
		return fmt.Errorf("copy config files into container: %w", err)
	}
	return nil
}
