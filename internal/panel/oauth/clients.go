package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/store"
)

// Three kinds of client sign in here: the Berth CLI (built in), clients whose client_id is
// the https URL of their metadata document (CIMD, preferred by MCP), and clients that
// registered themselves (RFC 7591, ids "bdc_..."). Only the CLI may get a general API token;
// the others are third parties limited to /mcp (see scopes.go and resourceFor).

// ClientKind says how a client is known.
type ClientKind string

const (
	ClientCLI        ClientKind = "cli"
	ClientMetadata   ClientKind = "metadata"
	ClientRegistered ClientKind = "registered"
)

// RegisteredPrefix starts the id of every dynamically registered client.
const RegisteredPrefix = "bdc_"

const (
	cliClientName = "Berth CLI"
	// maxClientName bounds a name a client chooses for itself.
	maxClientName = 80
	maxRedirects  = 10
	maxURILen     = 512

	metadataTimeout  = 5 * time.Second
	maxMetadataBytes = 16 << 10
	// A document is cached for its max-age within these bounds, 1h without one.
	minMetadataTTL     = 5 * time.Minute
	maxMetadataTTL     = 24 * time.Hour
	defaultMetadataTTL = time.Hour
	// failedMetadataTTL spaces out fetches of a document that failed.
	failedMetadataTTL = time.Minute
	// staleMetadataTTL keeps a known document usable while its host is down, so refresh
	// tokens of a client keep working through a short outage.
	staleMetadataTTL = 7 * 24 * time.Hour
	maxCachedClients = 1000
)

// ClientInfo is what people are shown about a client.
type ClientInfo struct {
	ID   string     `json:"id"`
	Name string     `json:"name"`
	Kind ClientKind `json:"kind"`
	// Verified is false for a registered client: anyone can register any name.
	Verified bool `json:"verified"`
	// Host is the host serving a metadata document client's client_id.
	Host string `json:"host,omitempty"`
	// URI is the client's home page as the client states it.
	URI string `json:"uri,omitempty"`
}

var errUnknownClient = fmt.Errorf("oauth client: %w", core.ErrNotFound)

type clientRegistry struct {
	store Store
	http  *http.Client
	now   func() time.Time

	mu       sync.Mutex
	cache    map[string]*metadataEntry
	inflight map[string]chan struct{}
}

type metadataEntry struct {
	client  publicClient
	info    ClientInfo
	ok      bool
	err     error
	fetched time.Time
	expires time.Time
}

// MetadataHTTPClient fetches client metadata documents: public addresses only (not the panel
// host itself), no redirects, no proxy, bounded in time.
func MetadataHTTPClient() *http.Client {
	d := &net.Dialer{Timeout: metadataTimeout, Control: outbound.PublicGuard{}.Control}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                  nil,
			DialContext:            d.DialContext,
			TLSHandshakeTimeout:    metadataTimeout,
			ResponseHeaderTimeout:  metadataTimeout,
			MaxResponseHeaderBytes: 16 << 10,
			MaxIdleConns:           10,
			IdleConnTimeout:        30 * time.Second,
		},
		Timeout:       metadataTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func newClientRegistry(st Store, hc *http.Client, now func() time.Time) *clientRegistry {
	if hc == nil {
		hc = MetadataHTTPClient()
	}
	return &clientRegistry{store: st, http: hc, now: now, cache: map[string]*metadataEntry{}, inflight: map[string]chan struct{}{}}
}

// client resolves a client_id, fetching a metadata document if needed.
func (r *clientRegistry) client(ctx context.Context, id string) (publicClient, ClientInfo, error) {
	switch {
	case id == ClientID:
		return cliClient, ClientInfo{ID: id, Name: cliClientName, Kind: ClientCLI, Verified: true}, nil
	case strings.HasPrefix(id, "https://"):
		return r.metadata(ctx, id)
	case strings.HasPrefix(id, RegisteredPrefix) && len(id) <= 64:
		c, err := r.store.OAuthClient(ctx, id)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return publicClient{}, ClientInfo{}, errUnknownClient
			}
			return publicClient{}, ClientInfo{}, err
		}
		return publicClient{id: c.ID, redirects: c.RedirectURIs}, registeredInfo(c), nil
	}
	return publicClient{}, ClientInfo{}, errUnknownClient
}

func registeredInfo(c *store.OAuthClient) ClientInfo {
	name := c.Name
	if name == "" {
		name = "Unnamed client"
	}
	return ClientInfo{ID: c.ID, Name: name, Kind: ClientRegistered, URI: c.ClientURI}
}

// info describes a client without fetching anything: a metadata document client that is not
// cached is named by its host.
func (r *clientRegistry) info(ctx context.Context, id string) ClientInfo {
	switch {
	case id == ClientID:
		return ClientInfo{ID: id, Name: cliClientName, Kind: ClientCLI, Verified: true}
	case strings.HasPrefix(id, "https://"):
		r.mu.Lock()
		e := r.cache[id]
		r.mu.Unlock()
		if e != nil && e.ok {
			return e.info
		}
		host := ""
		if u, err := url.Parse(id); err == nil {
			host = u.Host
		}
		return ClientInfo{ID: id, Name: host, Kind: ClientMetadata, Verified: true, Host: host}
	case strings.HasPrefix(id, RegisteredPrefix):
		if c, err := r.store.OAuthClient(ctx, id); err == nil {
			return registeredInfo(c)
		}
		return ClientInfo{ID: id, Name: "Removed client", Kind: ClientRegistered}
	}
	return ClientInfo{ID: id, Name: id}
}

// metadata returns a client from its metadata document, cached. One fetch per client_id runs
// at a time; the others wait for it.
func (r *clientRegistry) metadata(ctx context.Context, id string) (publicClient, ClientInfo, error) {
	for {
		r.mu.Lock()
		t := r.now()
		e := r.cache[id]
		if e != nil && t.Before(e.expires) {
			r.mu.Unlock()
			if !e.ok {
				return publicClient{}, ClientInfo{}, e.err
			}
			return e.client, e.info, nil
		}
		wait, busy := r.inflight[id]
		if !busy {
			done := make(chan struct{})
			r.inflight[id] = done
			r.mu.Unlock()
			c, info, ttl, err := r.fetch(ctx, id)
			r.mu.Lock()
			delete(r.inflight, id)
			close(done)
			t = r.now()
			r.storeLocked(id, e, c, info, ttl, err, t)
			r.mu.Unlock()
			if err != nil {
				// A document fetched before still works while its host is down.
				if e != nil && e.ok && t.Sub(e.fetched) < staleMetadataTTL {
					return e.client, e.info, nil
				}
				return publicClient{}, ClientInfo{}, err
			}
			return c, info, nil
		}
		r.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return publicClient{}, ClientInfo{}, ctx.Err()
		}
	}
}

func (r *clientRegistry) storeLocked(id string, old *metadataEntry, c publicClient, info ClientInfo, ttl time.Duration, err error, t time.Time) {
	if err != nil {
		if old != nil && old.ok && t.Sub(old.fetched) < staleMetadataTTL {
			old.expires = t.Add(failedMetadataTTL)
			return
		}
		r.putLocked(id, &metadataEntry{err: err, fetched: t, expires: t.Add(failedMetadataTTL)}, t)
		return
	}
	r.putLocked(id, &metadataEntry{client: c, info: info, ok: true, fetched: t, expires: t.Add(ttl)}, t)
}

func (r *clientRegistry) putLocked(id string, e *metadataEntry, t time.Time) {
	if _, ok := r.cache[id]; !ok && len(r.cache) >= maxCachedClients {
		for k, old := range r.cache {
			if !t.Before(old.expires) && (!old.ok || t.Sub(old.fetched) >= staleMetadataTTL) {
				delete(r.cache, k)
			}
		}
		if len(r.cache) >= maxCachedClients {
			// Still full: drop the oldest fetch.
			oldest := ""
			for k, old := range r.cache {
				if oldest == "" || old.fetched.Before(r.cache[oldest].fetched) {
					oldest = k
				}
			}
			delete(r.cache, oldest)
		}
	}
	r.cache[id] = e
}

// metadataDocument is the part of a client metadata document (RFC 7591 names) Berth reads.
type metadataDocument struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	ClientURI               string   `json:"client_uri"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// validateClientIDURL checks a client_id that names a metadata document.
func validateClientIDURL(id string) (*url.URL, error) {
	if len(id) > maxURILen {
		return nil, errors.New("client_id is too long")
	}
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || strings.Contains(id, "#") {
		return nil, errors.New("client_id must be an https URL without credentials or fragment")
	}
	if u.Path == "" || u.Path == "/" {
		return nil, errors.New("client_id URL must have a path")
	}
	for seg := range strings.SplitSeq(u.Path, "/") {
		if seg == "." || seg == ".." {
			return nil, errors.New("client_id URL must not contain dot segments")
		}
	}
	return u, nil
}

func (r *clientRegistry) fetch(ctx context.Context, id string) (publicClient, ClientInfo, time.Duration, error) {
	fail := func(format string, args ...any) (publicClient, ClientInfo, time.Duration, error) {
		return publicClient{}, ClientInfo{}, 0, fmt.Errorf(format+": %w", append(args, core.ErrNotFound)...)
	}
	u, err := validateClientIDURL(id)
	if err != nil {
		return fail("%s", err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return fail("client metadata")
	}
	req.Header.Set("Accept", "application/json")
	res, err := r.http.Do(req)
	if err != nil {
		return fail("client metadata unreachable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fail("client metadata: HTTP %d", res.StatusCode)
	}
	body, err := outbound.ReadLimited(res.Body, maxMetadataBytes)
	if err != nil {
		return fail("client metadata: %v", err)
	}
	var doc metadataDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return fail("client metadata is not JSON")
	}
	if doc.ClientID != id {
		return fail("client metadata names another client_id")
	}
	if err := checkClientMetadata(doc.TokenEndpointAuthMethod, doc.GrantTypes, doc.ResponseTypes); err != nil {
		return fail("client metadata: %v", err)
	}
	redirects, err := checkRedirectURIs(doc.RedirectURIs)
	if err != nil {
		return fail("client metadata: %v", err)
	}
	name := cleanClientName(doc.ClientName)
	if name == "" {
		name = u.Host
	}
	return publicClient{id: id, redirects: redirects},
		ClientInfo{ID: id, Name: name, Kind: ClientMetadata, Verified: true, Host: u.Host, URI: cleanClientURI(doc.ClientURI)},
		cacheTTL(res.Header.Get("Cache-Control")), nil
}

// cacheTTL reads max-age, bounded; no-store and no-cache still cache for the minimum, since
// every sign-in and refresh would otherwise fetch.
func cacheTTL(cc string) time.Duration {
	for part := range strings.SplitSeq(cc, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(strings.ToLower(part)), "=")
		switch k {
		case "no-store", "no-cache":
			return minMetadataTTL
		case "max-age":
			if n, err := strconv.Atoi(v); err == nil {
				return min(max(time.Duration(n)*time.Second, minMetadataTTL), maxMetadataTTL)
			}
		}
	}
	return defaultMetadataTTL
}

// checkClientMetadata accepts public authorization-code clients only.
func checkClientMetadata(authMethod string, grants, responses []string) error {
	if authMethod != "" && authMethod != "none" {
		return errors.New("only public clients (token_endpoint_auth_method none) are supported")
	}
	if len(grants) > 0 && !slices.Contains(grants, "authorization_code") {
		return errors.New("grant_types must include authorization_code")
	}
	for _, g := range grants {
		if g != "authorization_code" && g != "refresh_token" {
			return errors.New("unsupported grant type " + clip(g, 40))
		}
	}
	for _, rt := range responses {
		if rt != "code" {
			return errors.New("unsupported response type " + clip(rt, 40))
		}
	}
	return nil
}

// redirectURIError says which redirect URI is not acceptable (RFC 7591 invalid_redirect_uri).
type redirectURIError struct{ msg string }

func (e *redirectURIError) Error() string { return e.msg }

// checkRedirectURIs allows https, or http on a loopback host (RFC 8252); no fragments, no
// credentials, no custom schemes.
func checkRedirectURIs(uris []string) ([]string, error) {
	if len(uris) == 0 {
		return nil, &redirectURIError{"redirect_uris is required"}
	}
	if len(uris) > maxRedirects {
		return nil, &redirectURIError{"at most 10 redirect_uris"}
	}
	out := make([]string, 0, len(uris))
	for _, s := range uris {
		if len(s) > maxURILen {
			return nil, &redirectURIError{"redirect URI is too long"}
		}
		u, err := url.Parse(s)
		if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || strings.Contains(s, "#") {
			return nil, &redirectURIError{"redirect URI must be absolute, without credentials or fragment"}
		}
		switch u.Scheme {
		case "https":
		case "http":
			if !isLoopbackHost(u.Hostname()) {
				return nil, &redirectURIError{"an http redirect URI must use a loopback host"}
			}
		default:
			return nil, &redirectURIError{"redirect URI must be https or http on a loopback host"}
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func cleanClientName(s string) string {
	return clip(SanitizeDeviceName(s), maxClientName)
}

// cleanClientURI keeps an https home page and drops anything else.
func cleanClientURI(s string) string {
	if len(s) > maxURILen {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return ""
	}
	return u.String()
}
