// Package deploy is the orchestrator: it drives deployments through
// queued → building → starting → healthy → switching → live (docs/ARCHITECTURE.md §3), streams
// their progress, serves container logs, and keeps routes in sync with live instances.
package deploy

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"net/url"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// Agents is the agent connection layer (agentsrv.Registry in production).
type Agents interface {
	// Send delivers cmd and waits for its result. It assigns cmd.RequestId when empty.
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	// Subscribe receives LogChunks whose stream_id is streamID (a Build or StreamLogs request id).
	Subscribe(streamID string) (<-chan *agentpb.LogChunk, func())
	// Connected reports whether the node's agent has a live stream now (agentsrv.Registry).
	// Required, not optional: every wrapper in the production chain must pass it through, or
	// the orchestrator takes away nodes for connected ones (failover, cleanup, the forwarder).
	Connected(nodeID string) bool
}

// Placer picks nodes (scheduler.Scheduler in production).
type Placer interface {
	// BuildNode prefers nodes with the builder role. opts.NeedWorker restricts it to workers,
	// for images that must run where they were built (no registry).
	BuildNode(ctx context.Context, opts scheduler.BuildOpts) (core.Node, error)
	// Place returns one node per replica. only, when non-empty, restricts candidates.
	Place(ctx context.Context, replicas, memMB int, only []string) ([]core.Node, error)
}

// ReservingPlacer holds CPU across selection and instance creation. It is optional for
// standalone embedders; the production scheduler always implements it.
type ReservingPlacer interface {
	ReservePlace(context.Context, int, core.Resources, []string, []string, bool) ([]core.Node, func(string, func() error) (bool, error), error)
}

// DiskPlacer knows each node's disk from its last heartbeat (the production scheduler
// implements it). Without one placement does not look at disks and no disk warning is raised.
type DiskPlacer interface {
	// LowDisk reports whether the node's free disk is below the placement threshold, with the
	// figures (total 0: the agent reports none, never low).
	LowDisk(nodeID string) (totalMB, freeMB int, low bool)
}

// ArchPlacer knows worker architectures (the production scheduler implements it). Without one
// builds are native and placement ignores architecture.
type ArchPlacer interface {
	WorkerArchs(ctx context.Context) ([]string, error)
	// ArchNodes is nil when every worker runs arch, else the ones that do.
	ArchNodes(ctx context.Context, arch string) ([]string, error)
}

// Router renders and pushes routes (routing.Refresher in production).
type Router interface {
	RefreshRoutes(ctx context.Context) error
	RefreshNode(ctx context.Context, nodeID string) error
	// Converge pushes the current routes to every ingress node that has not confirmed them.
	Converge(ctx context.Context) error
}

// SecretResolver is the slice of internal/panel/secrets the orchestrator needs; *secrets.Box
// satisfies it. Resolve and
// ResolveBuild return the plain variables and the list of values to redact (each value, which
// the agent also matches in base64 and URL-encoded form).
type SecretResolver interface {
	Resolve(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, []string, error)
	ResolveBuild(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, []string, error)
	// Certificate private keys, encrypted with the master key (AAD = cert id).
	SealCertKey(certID string, keyPEM []byte) (cipherText, nonce []byte, err error)
	OpenCertKey(certID string, cipherText, nonce []byte) ([]byte, error)
}

// ServiceFileResolver is implemented by the SecretResolver that can decrypt a service's config
// files (*secrets.Box). A resolver without it has no files to give; a service that has files
// is then refused rather than started without them.
type ServiceFileResolver interface {
	ResolveServiceFiles(ctx context.Context, os store.OrgStore, envID, serviceID string) ([]core.ServiceFileContent, error)
}

// ImageRegistry is the panel's private registry (P1, internal/panel/registry). With one, builds
// push to it and instances of built images can run on any worker; without one (nil), built
// images stay in the build node's Docker store (P0).
type ImageRegistry interface {
	// ImageRef is the push target <registry>/<org>/<service>:<deployment>; "" while the
	// registry is not ready (the build then falls back to a local image).
	ImageRef(orgID, serviceID, deploymentID string) string
	// Auth is the credential agents use to push and pull.
	Auth() *agentpb.RegistryAuth
	// Owns reports whether image lives in this registry.
	Owns(image string) bool
}

// GitTokenSource returns the clone token for a git service ("" for public repositories).
// P0 uses StaticGitToken; P1 mints GitHub App installation tokens.
type GitTokenSource interface {
	GitToken(ctx context.Context, svc *core.Service) (string, error)
}

// GitCloneSource is a GitTokenSource that also decides the URL to clone (github.GitTokens:
// GitHub App services clone GitHub's clone_url for their repository id, so the installation
// token never goes to a URL stored with the service).
type GitCloneSource interface {
	GitClone(ctx context.Context, svc *core.Service) (cloneURL, token string, err error)
}

// GitCloneHints is an optional GitCloneSource extension for self-hosted forges: the ref on
// the repository that holds a pull request's head (fetched when the server refuses an
// arbitrary commit), and the one private host the clone may reach (a platform-trusted host).
type GitCloneHints interface {
	GitCloneHints(ctx context.Context, svc *core.Service, env *core.Environment) (fetchRef, privateHost string)
}

// GitBuildCredentials is an optional GitCloneSource extension that mints credentials for one
// build (a read-only GitLab deploy token) instead of handing out a long-lived token. release
// (may be nil) is called once the build is over, successful or not; user is the basic auth
// username ("": the default). ok reports that the credentials are returned (minted, or the
// long-lived ones when minting was refused); ok false leaves the build to GitClone.
type GitBuildCredentials interface {
	GitBuildCredentials(ctx context.Context, svc *core.Service, deploymentID string) (cloneURL, user, token string, release func(), ok bool, err error)
}

// StaticGitToken is one token for every repository; empty means anonymous clones.
type StaticGitToken string

func (t StaticGitToken) GitToken(context.Context, *core.Service) (string, error) {
	return string(t), nil
}

// ScopedGitToken is the operator's static clone token (BERTH_GIT_TOKEN), handed out only for
// repositories on an allow-listed host (exact match) in an allow-listed org. Anything else,
// including a service whose GitHub App link was removed, clones anonymously, so a tenant
// cannot point repo_url at a host it controls and receive the token.
type ScopedGitToken struct {
	Token string
	Hosts map[string]bool // lowercase host[:port]
	Orgs  map[string]bool
}

// NewScopedGitToken builds the source from comma-separated lists. With no token, no hosts or
// no orgs it never returns a token (opt-in).
func NewScopedGitToken(token, hosts, orgs string) ScopedGitToken {
	s := ScopedGitToken{Token: strings.TrimSpace(token), Hosts: map[string]bool{}, Orgs: map[string]bool{}}
	for h := range strings.SplitSeq(hosts, ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			s.Hosts[h] = true
		}
	}
	for o := range strings.SplitSeq(orgs, ",") {
		if o = strings.TrimSpace(o); o != "" {
			s.Orgs[o] = true
		}
	}
	return s
}

// Enabled reports whether the token can be handed out at all.
func (s ScopedGitToken) Enabled() bool {
	return s.Token != "" && len(s.Hosts) > 0 && len(s.Orgs) > 0
}

func (s ScopedGitToken) GitToken(_ context.Context, svc *core.Service) (string, error) {
	if !s.Enabled() || svc == nil || !s.Orgs[svc.OrgID] {
		return "", nil
	}
	u, err := url.Parse(svc.Source.RepoURL)
	if err != nil || u.Scheme != "https" || u.User != nil || !s.Hosts[strings.ToLower(u.Host)] {
		return "", nil
	}
	return s.Token, nil
}

var idEnc = base32.StdEncoding.WithPadding(base32.NoPadding)

// newID returns prefix + 20 lowercase base32 characters, safe for Docker names and tags.
func newID(prefix string) string {
	b := make([]byte, 13)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + strings.ToLower(idEnc.EncodeToString(b)[:20])
}
