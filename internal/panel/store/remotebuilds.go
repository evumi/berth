package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// RemoteBuildStore is the org-scoped part of GitHub Actions builds (embedded in OrgStore).
type RemoteBuildStore interface {
	// CreateRemoteBuild inserts b for a deployment of this org (core.ErrNotFound otherwise);
	// core.ErrConflict when the deployment already has one.
	CreateRemoteBuild(ctx context.Context, b *core.RemoteBuild) error
	RemoteBuild(ctx context.Context, id string) (*core.RemoteBuild, error)
	RemoteBuildForDeployment(ctx context.Context, deploymentID string) (*core.RemoteBuild, error)
	// RemoteBuildByRun finds the build a workflow run belongs to.
	RemoteBuildByRun(ctx context.Context, repoID, runID int64) (*core.RemoteBuild, error)
	// UpdateRemoteBuild writes the fields a build gains after it was created (repo, dispatch
	// ref, run, runner, digest, built sha, status, error, deadline) while the stored status is
	// still from (CAS; core.ErrConflict otherwise). Identity and binding fields never change.
	UpdateRemoteBuild(ctx context.Context, b *core.RemoteBuild, from core.RemoteBuildStatus) error

	// Registry credentials. The password is sealed by the caller with the credential's ID in
	// the AAD, so c.ID must be set before CreateRegistryCredential.
	CreateRegistryCredential(ctx context.Context, c *core.RegistryCredential, sealed SealedSecret) error
	RegistryCredentials(ctx context.Context) ([]core.RegistryCredential, error)
	RegistryCredential(ctx context.Context, id string) (*core.RegistryCredential, error)
	RegistryCredentialSecret(ctx context.Context, id string) (SealedSecret, error)
	// UpdateRegistryCredential writes name, server, username and, when sealed is set, the
	// password and last4.
	UpdateRegistryCredential(ctx context.Context, c *core.RegistryCredential, sealed *SealedSecret) error
	// DeleteRegistryCredential is core.ErrConflict while a service of the org still uses it.
	DeleteRegistryCredential(ctx context.Context, id string) error
}

// SealedSecret is a value sealed by secrets.Box.SealOrgSecret.
type SealedSecret struct {
	Cipher []byte
	Nonce  []byte
}

// RemoteBuildSystemStore holds the lookups of requests and loops that arrive without an org
// (embedded in SystemStore). Callers reload the build through Org(orgID).
type RemoteBuildSystemStore interface {
	// RemoteBuildOrg is the org of a build (core.ErrNotFound), for the OIDC callback.
	RemoteBuildOrg(ctx context.Context, id string) (string, error)
	// OpenRemoteBuilds lists (orgID, buildID) of builds that are waiting or artifact_ready.
	OpenRemoteBuilds(ctx context.Context) ([][2]string, error)
	// UseBuildToken records an accepted OIDC token id until expires; core.ErrConflict when it
	// was seen before (a replay). Expired ids are pruned on the way.
	UseBuildToken(ctx context.Context, jti string, expires, now time.Time) error
}
