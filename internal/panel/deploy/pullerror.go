package deploy

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// pullFailure is why a registry refused a pull.
type pullFailure int

const (
	pullOther    pullFailure = iota
	pullDenied               // 401/403, unauthorized, denied, authentication required
	pullNotFound             // manifest unknown, name unknown: a private image looks like this on some registries
)

var (
	// Standalone status codes only, so a digest or a port never matches.
	statusDeniedRe = regexp.MustCompile(`\b40[13]\b`)
	// Docker: "manifest for ghcr.io/o/a:1 not found". A bare "not found" is too broad (a node).
	manifestNotFoundRe = regexp.MustCompile(`manifest for \S+ not found`)
	// "permission denied" is the OS (a socket or a file), "permission_denied" is a registry.
	osDenied = strings.NewReplacer("permission denied", "")
)

// classifyPullError reads the text an engine gives for a failed pull. Docker says
// "denied: requested access to the resource is denied" or "unauthorized: authentication
// required"; Podman says "reading manifest …: unauthorized" or "invalid status code from
// registry 403 (Forbidden)". The text is not a contract, so anything unknown is pullOther and
// keeps the raw message.
func classifyPullError(msg string) pullFailure {
	m := osDenied.Replace(strings.ToLower(msg))
	for _, s := range []string{"unauthorized", "denied", "authentication required", "forbidden", "insufficient_scope",
		"incorrect username or password", "requires authentication", "may require 'docker login'", "no basic auth credentials"} {
		if strings.Contains(m, s) {
			return pullDenied
		}
	}
	if statusDeniedRe.MatchString(m) {
		return pullDenied
	}
	for _, s := range []string{"manifest unknown", "name unknown", "repository does not exist"} {
		if strings.Contains(m, s) {
			return pullNotFound
		}
	}
	if manifestNotFoundRe.MatchString(m) || strings.Contains(m, "registry 404") {
		return pullNotFound
	}
	return pullOther
}

// pullError is a pull that failed, with words for the person who has to fix it. The registry
// host, the access hint and the raw engine text are all it carries: never a credential.
type pullError struct {
	msg string
	err error
}

func (e *pullError) Error() string { return e.msg }
func (e *pullError) Unwrap() error { return e.err }

// The web console finds this error by the phrases "the registry <host> refused access" and
// "the registry <host> did not find" (registryPullError in the deployment page): keep them.
const (
	pullDeniedPhrase   = "refused access"
	pullNotFoundPhrase = "did not find"
)

const registrySettings = "Settings → Registry credentials"

// registryPullError wraps a failed pull of image. credentialUsed says whether the run sent a
// registry credential. Other failures (a network error, a timeout) keep the plain wording.
func registryPullError(ctx context.Context, image, nodeID string, credentialUsed bool, err error) error {
	plain := fmt.Errorf("could not pull %s on node %s: %w", image, nodeID, err)
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		return plain
	}
	kind := classifyPullError(err.Error())
	if kind == pullOther {
		return plain
	}
	host := "docker.io"
	if h, ok := core.ImageRegistryHost(image); ok {
		host = strings.ToLower(h)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "could not pull %s on node %s: the registry %s ", image, nodeID, host)
	if kind == pullDenied {
		b.WriteString(pullDeniedPhrase)
	} else {
		b.WriteString(pullNotFoundPhrase + " the image")
	}
	if credentialUsed {
		fmt.Fprintf(&b, " and the credential Berth sent for %s was not accepted for it. ", host)
	} else {
		fmt.Fprintf(&b, ", and no registry credential was used for %s. ", host)
	}
	b.WriteString(registryHint(host, kind, credentialUsed))
	raw := strings.TrimSpace(err.Error())
	if len(raw) > 400 {
		raw = raw[:400] + "…"
	}
	fmt.Fprintf(&b, " Registry said: %s", raw)
	return &pullError{msg: b.String(), err: err}
}

func registryHint(host string, kind pullFailure, used bool) string {
	switch {
	case host == "ghcr.io" && used:
		return "ghcr.io accepts a classic personal access token with read:packages (a GitHub App token does not work), and the GitHub user must be able to read the package; for an organization with SAML SSO, authorize the token for it. Update the credential in " + registrySettings + "."
	case host == "ghcr.io":
		return "ghcr.io needs a classic personal access token with read:packages for a private image (a GitHub App token does not work). Add one in " + registrySettings + " (user: the GitHub username), then choose it on the service."
	case used:
		return "Check the username and password or token in " + registrySettings + " and that the account can read this image."
	case kind == pullNotFound:
		return "Check the image name and tag; a private image also shows up as not found without a credential. Add one for " + host + " in " + registrySettings + " if it is private."
	default:
		return "If the image is private, add a credential for " + host + " in " + registrySettings + ", then choose it on the service."
	}
}
