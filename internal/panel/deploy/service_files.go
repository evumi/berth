package deploy

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// loadConfigFiles decrypts the service's files of this environment for the start command.
// A service that has files is never started without them: a resolver that cannot decrypt them
// fails the deployment. Errors name paths, never content.
func (r *run) loadConfigFiles(ctx context.Context, svc *core.Service, env *core.Environment) ([]*agentpb.ContainerFile, error) {
	out, err := r.decryptConfigFiles(ctx, svc, env)
	if len(out) > 0 {
		r.logf(ctx, "Writing %d config files into the container before it starts.", len(out))
	}
	return out, err
}

// decryptConfigFiles is loadConfigFiles without the deployment log line (command jobs of a
// running deployment must not write into its log).
func (r *run) decryptConfigFiles(ctx context.Context, svc *core.Service, env *core.Environment) ([]*agentpb.ContainerFile, error) {
	if res, ok := r.o.secrets.(ServiceFileResolver); ok {
		files, err := res.ResolveServiceFiles(ctx, r.os, env.ID, svc.ID)
		if err != nil {
			return nil, fmt.Errorf("could not decrypt the service's config files: %w", err)
		}
		if len(files) == 0 {
			return nil, nil
		}
		out := make([]*agentpb.ContainerFile, 0, len(files))
		for _, f := range files {
			out = append(out, &agentpb.ContainerFile{Path: f.File.Path, Content: f.Content, Mode: int32(f.File.Mode), Uid: int32(f.File.UID), Gid: int32(f.File.GID)})
		}
		return out, nil
	}
	stored, err := r.os.ServiceFiles(ctx, env.ID, svc.ID)
	if err != nil {
		return nil, fmt.Errorf("could not load the service's config files: %w", err)
	}
	if len(stored) == 0 {
		return nil, nil
	}
	return nil, fmt.Errorf("the service has %d config files but this panel cannot decrypt them", len(stored))
}
