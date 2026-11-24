// Package registrycheck answers one question for the new-service wizard: can an image be pulled
// without credentials? It speaks the standard registry token flow anonymously (GET /v2/, an
// anonymous token for repository:<name>:pull, HEAD on the manifest) and never sends a stored
// credential, so the result is the same for every org.
//
// The image name is user input, so every request goes through outbound.Client: https only, no
// redirects, and internal addresses are refused after DNS resolution.
package registrycheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"

	"github.com/evumi/berth/internal/panel/outbound"
)

// Visibility is what an anonymous pull would get.
type Visibility string

const (
	Public  Visibility = "public"  // the manifest was served without credentials
	Private Visibility = "private" // the registry asked for credentials
	Unknown Visibility = "unknown" // could not tell; Result.Reason says why
)

// Reasons for Unknown.
const (
	ReasonBlocked     = "blocked_address" // the host resolves to an internal address
	ReasonUnreachable = "unreachable"
	ReasonTimeout     = "timeout"
	ReasonNotFound    = "not_found" // 404: a missing image and a private one look alike on some registries
	ReasonUnsupported = "unsupported"
)

// Result is one check. Host is the registry as the image names it (docker.io for Docker Hub).
type Result struct {
	Host   string
	Public Visibility
	Reason string
}

// ErrInvalidImage is returned for a reference that is not a valid image name.
var ErrInvalidImage = errors.New("not a valid image reference")

const (
	maxBody    = 64 << 10
	cacheTTL   = 30 * time.Second
	cacheLimit = 256
)

// Checker runs anonymous registry probes. The zero value is not usable; call New.
type Checker struct {
	// HTTP must refuse internal addresses and redirects (outbound.Client does).
	HTTP *http.Client
	// Timeout bounds the whole check.
	Timeout time.Duration
	// Now is the clock for the cache; nil is time.Now.
	Now func() time.Time

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	res Result
	at  time.Time
}

// New returns a Checker with short timeouts that only reaches public addresses.
func New() *Checker {
	return NewWith(outbound.Client(outbound.Options{Timeout: 4 * time.Second, NoRedirects: true}), 8*time.Second)
}

// NewWith is New with an explicit client, for tests that serve from loopback.
func NewWith(c *http.Client, timeout time.Duration) *Checker {
	return &Checker{HTTP: c, Timeout: timeout}
}

// Host is the registry host an image names: docker.io for Docker Hub, otherwise the first path
// component. It fails for a reference that does not parse.
func Host(image string) (string, error) {
	named, err := parse(image)
	if err != nil {
		return "", err
	}
	return reference.Domain(named), nil
}

func parse(image string) (reference.Named, error) {
	if image == "" || len(image) > 512 || strings.ContainsFunc(image, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return nil, ErrInvalidImage
	}
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidImage, err)
	}
	return named, nil
}

// Check probes image. Network problems are an Unknown result, never an error; only a bad
// reference is.
func (c *Checker) Check(ctx context.Context, image string) (Result, error) {
	named, err := parse(image)
	if err != nil {
		return Result{}, err
	}
	host := reference.Domain(named)
	name := reference.Path(named)
	ref := "latest"
	switch v := named.(type) {
	case reference.Canonical:
		ref = v.Digest().String()
	case reference.Tagged:
		ref = v.Tag()
	}
	key := host + "/" + name + ":" + ref
	if r, ok := c.cached(key); ok {
		return r, nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	res := c.probe(ctx, host, name, ref)
	if res.Public != Unknown || res.Reason == ReasonNotFound {
		c.store(key, res)
	}
	return res, nil
}

func (c *Checker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Checker) cached(key string) (Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.cache[key]
	if !ok || c.now().Sub(e.at) > cacheTTL {
		return Result{}, false
	}
	return e.res, true
}

func (c *Checker) store(key string, r Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil || len(c.cache) >= cacheLimit {
		c.cache = make(map[string]cached)
	}
	c.cache[key] = cached{res: r, at: c.now()}
}

// apiHost is where the registry API lives: Docker Hub answers on registry-1.docker.io.
func apiHost(host string) string {
	if host == "docker.io" {
		return "registry-1.docker.io"
	}
	return host
}

func (c *Checker) probe(ctx context.Context, host, name, ref string) Result {
	res := Result{Host: host, Public: Unknown}
	if u, err := url.Parse("https://" + apiHost(host)); err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" {
		res.Reason = ReasonUnsupported
		return res
	}
	base := "https://" + apiHost(host)

	// 1. The ping tells which auth scheme the registry wants.
	ping, err := c.do(ctx, http.MethodGet, base+"/v2/", "")
	if err != nil {
		res.Reason = reasonFor(err)
		return res
	}
	var token string
	switch ping.status {
	case http.StatusOK:
		// An open registry: no token needed.
	case http.StatusUnauthorized:
		ch := parseChallenge(ping.header.Values("Www-Authenticate"))
		switch {
		case ch.scheme == "bearer" && ch.params["realm"] != "":
			tok, status, err := c.token(ctx, ch, name)
			if err != nil {
				res.Reason = reasonFor(err)
				return res
			}
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				res.Public = Private
				return res
			}
			if status != http.StatusOK {
				res.Reason = ReasonUnsupported
				return res
			}
			token = tok
		case ch.scheme == "basic":
			res.Public = Private // credentials before any repository can be read
			return res
		default:
			res.Reason = ReasonUnsupported
			return res
		}
	default:
		res.Reason = ReasonUnsupported
		return res
	}

	// 2. HEAD the manifest with whatever the token allows.
	m, err := c.do(ctx, http.MethodHead, base+"/v2/"+name+"/manifests/"+ref, token)
	if err != nil {
		res.Reason = reasonFor(err)
		return res
	}
	switch m.status {
	case http.StatusOK:
		res.Public = Public
	case http.StatusUnauthorized, http.StatusForbidden:
		res.Public = Private
	case http.StatusNotFound:
		res.Reason = ReasonNotFound
	default:
		res.Reason = ReasonUnsupported
	}
	return res
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func (c *Checker) do(ctx context.Context, method, rawURL, bearer string) (*response, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "berth-registry-check")
	req.Header.Set("Accept", strings.Join([]string{
		"application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.docker.distribution.manifest.v2+json",
	}, ", "))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := outbound.ReadLimited(resp.Body, maxBody)
	return &response{status: resp.StatusCode, header: resp.Header, body: body}, nil
}

// token asks the realm for an anonymous pull token. The realm comes from the registry's
// response, so it gets the same https and address rules as the registry itself.
func (c *Checker) token(ctx context.Context, ch challenge, name string) (string, int, error) {
	u, err := url.Parse(ch.params["realm"])
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return "", 0, errUnsupported
	}
	q := u.Query()
	if s := ch.params["service"]; s != "" {
		q.Set("service", s)
	}
	q.Set("scope", "repository:"+name+":pull")
	u.RawQuery = q.Encode()
	r, err := c.do(ctx, http.MethodGet, u.String(), "")
	if err != nil {
		return "", 0, err
	}
	if r.status != http.StatusOK {
		return "", r.status, nil
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(r.body, &body) != nil {
		return "", 0, errUnsupported
	}
	return cmpFirst(body.Token, body.AccessToken), r.status, nil
}

func cmpFirst(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

var errUnsupported = errors.New("unsupported registry response")

func reasonFor(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, outbound.ErrPrivateAddress):
		return ReasonBlocked
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout():
		return ReasonTimeout
	case errors.Is(err, errUnsupported):
		return ReasonUnsupported
	}
	return ReasonUnreachable
}

type challenge struct {
	scheme string // lower-case: bearer or basic
	params map[string]string
}

// parseChallenge reads the first Bearer (or else Basic) WWW-Authenticate value:
// `Bearer realm="https://…",service="ghcr.io",scope="…"`.
func parseChallenge(values []string) challenge {
	var basic *challenge
	for _, v := range values {
		scheme, rest, _ := strings.Cut(strings.TrimSpace(v), " ")
		ch := challenge{scheme: strings.ToLower(scheme), params: map[string]string{}}
		for rest = strings.TrimSpace(rest); rest != ""; {
			k, after, ok := strings.Cut(rest, "=")
			if !ok {
				break
			}
			k = strings.ToLower(strings.TrimSpace(k))
			after = strings.TrimSpace(after)
			var val string
			if strings.HasPrefix(after, `"`) {
				end := strings.Index(after[1:], `"`)
				if end < 0 {
					break
				}
				val, rest = after[1:1+end], after[2+end:]
			} else {
				val, rest, _ = strings.Cut(after, ",")
				rest = "," + rest
			}
			ch.params[k] = strings.TrimSpace(val)
			rest = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), ","))
		}
		switch ch.scheme {
		case "bearer":
			return ch
		case "basic":
			if basic == nil {
				basic = &ch
			}
		}
	}
	if basic != nil {
		return *basic
	}
	return challenge{}
}
