package secrets

import (
	"context"
	"fmt"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// ServiceFileAAD binds a config file's ciphertext to its row, domain-separated from variables:
// org|project|environment|service|path.
func ServiceFileAAD(f *core.ServiceFile) []byte {
	return []byte("berth-service-file|" + strings.Join([]string{f.OrgID, f.ProjectID, f.EnvironmentID, f.ServiceID, f.Path}, "|"))
}

// EncryptServiceFile sets f.Ciphertext, f.Nonce and f.Size from content (no digest of the content is kept). The
// identifying fields are part of the AAD and must be final.
func (b *Box) EncryptServiceFile(ctx context.Context, f *core.ServiceFile, content []byte) error {
	if f.OrgID == "" || f.ProjectID == "" || f.EnvironmentID == "" || f.ServiceID == "" || f.Path == "" {
		return fmt.Errorf("secrets: service file %s: org, project, environment, service and path required: %w", f.Path, core.ErrInvalid)
	}
	a, err := b.dek(ctx, f.OrgID)
	if err != nil {
		return err
	}
	nonce, ct, err := seal(a, content, ServiceFileAAD(f))
	if err != nil {
		return err
	}
	f.Nonce, f.Ciphertext, f.Size = nonce, ct, len(content)
	return nil
}

// DecryptServiceFile returns a config file's content. Only deployment (ResolveServiceFiles)
// and server-side copies need it; nothing returns it to a client.
func (b *Box) DecryptServiceFile(ctx context.Context, f *core.ServiceFile) ([]byte, error) {
	a, err := b.dek(ctx, f.OrgID)
	if err != nil {
		return nil, err
	}
	pt, err := open(a, f.Nonce, f.Ciphertext, ServiceFileAAD(f))
	if err != nil {
		return nil, fmt.Errorf("service file %s (%s): %w", f.Path, f.ID, err)
	}
	return pt, nil
}

// ResolveServiceFiles decrypts the files of one service in one environment, ordered by path.
func (b *Box) ResolveServiceFiles(ctx context.Context, os store.OrgStore, envID, serviceID string) ([]core.ServiceFileContent, error) {
	files, err := os.ServiceFiles(ctx, envID, serviceID)
	if err != nil {
		return nil, err
	}
	out := make([]core.ServiceFileContent, 0, len(files))
	for _, f := range files {
		c, err := b.DecryptServiceFile(ctx, &f)
		if err != nil {
			return nil, err
		}
		out = append(out, core.ServiceFileContent{File: f, Content: c})
	}
	return out, nil
}
