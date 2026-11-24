package updates

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// Check errors, as error_code in the status.
const (
	CodeNotFound        = "not_found"
	CodeRateLimited     = "rate_limited"
	CodeNetwork         = "network"
	CodeInvalidManifest = "invalid_manifest"
)

// CheckError is a failed check with a code the UI translates. Messages never contain the token.
type CheckError struct {
	Code string
	Msg  string
}

func (e *CheckError) Error() string { return e.Msg }

// ErrPublishing means a required published asset is not available yet.
var ErrPublishing = errors.New("the release is still being published")

// Release is the public release metadata the updater uses.
type Release struct {
	Tag         string
	Body        string
	HTMLURL     string
	PublishedAt time.Time
	Prerelease  bool
	Draft       bool
	Assets      map[string]Asset
}

// Asset is a release asset, downloaded from its versioned public path.
type Asset struct {
	PublicTag string
	Name      string
	Size      int64
}

type Client struct {
	ReleaseURL          string
	HTTP                *http.Client
	UserAgent           string
	downloadIdleTimeout time.Duration // zero uses the production default; overridden by tests
}

// maxMeta caps JSON metadata responses.
const maxMeta = 8 << 20

// url.Error includes the final redirect URL, which can contain a private asset's
// signed query. Classify failures without returning transport-controlled strings.
func safeRequestError(service string, err error) *CheckError {
	message := "network request failed; check the panel's network and proxy settings"
	var ne net.Error
	var dns *net.DNSError
	switch {
	case errors.Is(err, context.Canceled):
		message = "request cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		message = "request timed out"
	case errors.As(err, &dns):
		message = "DNS lookup failed"
	}
	return &CheckError{Code: CodeNetwork, Msg: service + ": " + message}
}

var errNotFound = errors.New("not found")

// IsNotFound reports whether a release lookup failed because the release does not exist (as
// opposed to the source being unreachable or answering with something unusable).
func IsNotFound(err error) bool { return errors.Is(err, errNotFound) }

// NewHTTPClient bounds requests; publicRequest enforces HTTPS and same-origin redirects.
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
			}
			return nil
		},
	}
}

// Release fetches immutable version metadata from the public source.
func (c *Client) Release(ctx context.Context, tag string) (*Release, error) {
	return c.publicManifest(ctx, tag+"/release.json", tag)
}
