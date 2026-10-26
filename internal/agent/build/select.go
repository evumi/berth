package build

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/evumi/berth/internal/gitsrc"
)

// Builder names reported in BuildResult.builder.
const (
	KindDockerfile = "dockerfile"
	KindRailpack   = "railpack"
)

type selection struct {
	Kind string
	// For KindDockerfile: the directory holding the Dockerfile and its file name.
	DockerfileDir  string
	DockerfileName string
}

// selectBuilder picks the frontend: an explicit dockerfile path (relative to the build context
// directory, but never outside the repository), else <context>/Dockerfile, else Railpack.
func selectBuilder(root, contextDir, dockerfilePath string) (selection, error) {
	if dockerfilePath == "" {
		p := filepath.Join(contextDir, "Dockerfile")
		if _, err := os.Lstat(p); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return selection{Kind: KindRailpack}, nil
			}
			return selection{}, fmt.Errorf("build: stat Dockerfile: %w", err)
		}
		dockerfilePath = "Dockerfile"
	}
	ctxRel, err := filepath.Rel(root, contextDir)
	if err != nil {
		return selection{}, fmt.Errorf("build: context dir: %w", err)
	}
	df := strings.ReplaceAll(dockerfilePath, "\\", "/")
	if strings.HasPrefix(df, "/") {
		return selection{}, fmt.Errorf("build: dockerfile path: %w: %q is absolute", gitsrc.ErrPathEscape, dockerfilePath)
	}
	// ".." may climb out of the context dir, but the joined path must stay in the repository.
	rel, err := gitsrc.CleanRelPath(path.Join(filepath.ToSlash(ctxRel), df))
	if err != nil {
		return selection{}, fmt.Errorf("build: dockerfile path: %w", err)
	}
	resolved, err := gitsrc.JoinWithin(root, rel)
	if err != nil {
		return selection{}, fmt.Errorf("build: dockerfile %q: %w", dockerfilePath, err)
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return selection{}, fmt.Errorf("build: dockerfile %q: %w", dockerfilePath, err)
	}
	if !fi.Mode().IsRegular() {
		return selection{}, fmt.Errorf("build: dockerfile %q is not a regular file", dockerfilePath)
	}
	return selection{
		Kind:           KindDockerfile,
		DockerfileDir:  filepath.Dir(resolved),
		DockerfileName: filepath.Base(resolved),
	}, nil
}
