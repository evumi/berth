package deploy

import (
	"context"
	"errors"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
)

type registrySecretOpener interface {
	OpenOrgSecret(context.Context, string, string, string, []byte, []byte) ([]byte, error)
}

func (r *run) loadRemoteRegistry(ctx context.Context) error {
	a := r.svc.Build.Actions
	if a == nil || a.RegistryCredentialID == "" {
		return nil
	}
	// Never send a registry's password to an image hosted somewhere else, including when
	// rolling back after the service's image repository configuration changed.
	cred, err := r.os.RegistryCredential(ctx, a.RegistryCredentialID)
	if err != nil {
		return errors.New("the configured registry credential is unavailable")
	}
	host, _, ok := strings.Cut(r.image, "/")
	if !ok || !strings.EqualFold(host, cred.Server) {
		return errors.New("the image registry does not match the pull credential")
	}
	opener, ok := r.o.secrets.(registrySecretOpener)
	if !ok {
		return errors.New("registry credential decryption is unavailable")
	}
	sealed, err := r.os.RegistryCredentialSecret(ctx, cred.ID)
	if err != nil {
		return err
	}
	password, err := opener.OpenOrgSecret(ctx, r.dep.OrgID, "registry-credential", cred.ID, sealed.Cipher, sealed.Nonce)
	if err != nil {
		return errors.New("could not decrypt the registry credential")
	}
	r.pullAuth = &agentpb.RegistryAuth{Server: cred.Server, Username: cred.Username, Password: string(password)}
	r.red = r.red.Add(string(password))
	return nil
}
