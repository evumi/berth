// Package mesh drives the node mesh: a self-hosted Headscale reached only through its REST API
// (/api/v1, API key), and the panel-side join flow that puts every node into the tailnet.
//
// Endpoints and field names follow the Headscale v0.29 OpenAPI document
// (gen/openapiv2/headscale/v1/headscale.swagger.json). gRPC is not used (removed in 0.30).
package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Client is a minimal Headscale REST client. It is safe for concurrent use.
type Client struct {
	base   *url.URL
	apiKey atomic.Pointer[string]
	hc     *http.Client
}

// NewClient returns a client for the Headscale server at baseURL (e.g. http://127.0.0.1:8085).
// hc may be nil.
func NewClient(baseURL, apiKey string, hc *http.Client) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, errors.New("mesh: headscale URL must be an http(s) URL without credentials")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	c := &Client{base: u, hc: hc}
	if err := c.SetAPIKey(apiKey); err != nil {
		return nil, err
	}
	return c, nil
}

// SetAPIKey replaces the key every later request uses (key rotation).
func (c *Client) SetAPIKey(key string) error {
	if key == "" || strings.ContainsAny(key, "\r\n ") {
		return errors.New("mesh: a headscale API key is required")
	}
	c.apiKey.Store(&key)
	return nil
}

// APIError is a non-2xx answer. Message comes from Headscale and never contains the API key
// (Headscale does not echo it); it may contain the request path.
type APIError struct {
	Status  int
	Code    int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("headscale: HTTP %d: %s", e.Status, e.Message)
}

// User is v1User.
type User struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// PreAuthKey is v1PreAuthKey (the fields Berth reads).
type PreAuthKey struct {
	ID         string    `json:"id"`
	Key        string    `json:"key"`
	Reusable   bool      `json:"reusable"`
	Ephemeral  bool      `json:"ephemeral"`
	Used       bool      `json:"used"`
	Expiration time.Time `json:"expiration"`
	ACLTags    []string  `json:"aclTags"`
	User       *User     `json:"user,omitempty"`
}

// Node is v1Node (the fields Berth reads).
type Node struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	GivenName   string    `json:"givenName"`
	IPAddresses []string  `json:"ipAddresses"`
	Online      bool      `json:"online"`
	LastSeen    time.Time `json:"lastSeen"`
	Tags        []string  `json:"tags"`
	User        *User     `json:"user,omitempty"`
}

// HasIP reports whether ip is one of the node's tailnet addresses.
func (n Node) HasIP(ip string) bool {
	return slices.Contains(n.IPAddresses, ip)
}

// IPv4 returns the node's first IPv4 tailnet address.
func (n Node) IPv4() string {
	for _, a := range n.IPAddresses {
		if !strings.Contains(a, ":") {
			return a
		}
	}
	return ""
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	u := *c.base
	u.Path = c.base.Path + path
	u.RawQuery = query.Encode()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+*c.apiKey.Load())
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// url.Error carries the URL only (the key is in a header).
		return fmt.Errorf("headscale: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("headscale: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		ae := &APIError{Status: resp.StatusCode}
		var g struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &g) == nil && g.Message != "" {
			ae.Code, ae.Message = g.Code, g.Message
		} else {
			ae.Message = strings.TrimSpace(string(data))
		}
		if len(ae.Message) > 300 {
			ae.Message = ae.Message[:300]
		}
		return ae
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("headscale: decode %s %s: %w", method, path, err)
	}
	return nil
}

// Users lists users, filtered by name when name is not empty (GET /api/v1/user?name=).
func (c *Client) Users(ctx context.Context, name string) ([]User, error) {
	q := url.Values{}
	if name != "" {
		q.Set("name", name)
	}
	var out struct {
		Users []User `json:"users"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/user", q, nil, &out); err != nil {
		return nil, err
	}
	return out.Users, nil
}

// EnsureUser returns the user called name, creating it the first time (POST /api/v1/user).
func (c *Client) EnsureUser(ctx context.Context, name string) (User, error) {
	us, err := c.Users(ctx, name)
	if err != nil {
		return User{}, err
	}
	for _, u := range us {
		if u.Name == name {
			return u, nil
		}
	}
	var out struct {
		User User `json:"user"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/user", nil, map[string]any{"name": name}, &out); err != nil {
		// Lost a race with another creator: read it back.
		if us, lerr := c.Users(ctx, name); lerr == nil {
			for _, u := range us {
				if u.Name == name {
					return u, nil
				}
			}
		}
		return User{}, err
	}
	if out.User.ID == "" {
		return User{}, errors.New("headscale: create user returned no id")
	}
	return out.User, nil
}

// CreatePreAuthKey creates a one-time (reusable=false), non-ephemeral key for userID that
// expires at expires and tags the node that uses it (POST /api/v1/preauthkey).
func (c *Client) CreatePreAuthKey(ctx context.Context, userID string, tags []string, expires time.Time) (PreAuthKey, error) {
	body := map[string]any{
		"user":       userID,
		"reusable":   false,
		"ephemeral":  false,
		"expiration": expires.UTC().Format(time.RFC3339),
		"aclTags":    tags,
	}
	var out struct {
		PreAuthKey PreAuthKey `json:"preAuthKey"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/preauthkey", nil, body, &out); err != nil {
		return PreAuthKey{}, err
	}
	if out.PreAuthKey.Key == "" {
		return PreAuthKey{}, errors.New("headscale: create pre-auth key returned no key")
	}
	return out.PreAuthKey, nil
}

// ListNodes returns every node (GET /api/v1/node).
func (c *Client) ListNodes(ctx context.Context) ([]Node, error) {
	var out struct {
		Nodes []Node `json:"nodes"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/node", nil, nil, &out); err != nil {
		return nil, err
	}
	return out.Nodes, nil
}

// DeleteNode removes a node from the tailnet (DELETE /api/v1/node/{id}).
func (c *Client) DeleteNode(ctx context.Context, id string) error {
	if id == "" || strings.ContainsAny(id, "/?#") {
		return errors.New("headscale: invalid node id")
	}
	return c.do(ctx, http.MethodDelete, "/api/v1/node/"+url.PathEscape(id), nil, nil, nil)
}

// Policy returns the current policy document, or "" when none is stored yet
// (GET /api/v1/policy; policy.mode must be "database").
func (c *Client) Policy(ctx context.Context) (string, error) {
	var out struct {
		Policy string `json:"policy"`
	}
	err := c.do(ctx, http.MethodGet, "/api/v1/policy", nil, nil, &out)
	var ae *APIError
	if errors.As(err, &ae) && strings.Contains(strings.ToLower(ae.Message), "policy not found") {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return out.Policy, nil
}

// SetPolicy replaces the policy document (PUT /api/v1/policy). Headscale validates it and
// rejects an invalid document with an error, keeping the previous one.
func (c *Client) SetPolicy(ctx context.Context, policy string) error {
	return c.do(ctx, http.MethodPut, "/api/v1/policy", nil, map[string]any{"policy": policy}, nil)
}

// APIKey is v1ApiKey. Prefix is how Headscale names a key without showing it
// ("hskey-api-<12 characters>-***").
type APIKey struct {
	ID         string    `json:"id"`
	Prefix     string    `json:"prefix"`
	Expiration time.Time `json:"expiration"`
}

// Names reports whether k is the key with this plain text.
func (k APIKey) Names(plain string) bool {
	prefix := strings.TrimSuffix(k.Prefix, "***")
	return len(prefix) >= 4 && strings.HasPrefix(plain, prefix)
}

// APIKeys lists the API keys, without their secrets (GET /api/v1/apikey).
func (c *Client) APIKeys(ctx context.Context) ([]APIKey, error) {
	var out struct {
		APIKeys []APIKey `json:"apiKeys"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/apikey", nil, nil, &out); err != nil {
		return nil, err
	}
	return out.APIKeys, nil
}

// CreateAPIKey returns the plain text of a new API key (POST /api/v1/apikey).
func (c *Client) CreateAPIKey(ctx context.Context, expires time.Time) (string, error) {
	var out struct {
		APIKey string `json:"apiKey"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/apikey", nil, map[string]any{"expiration": expires.UTC().Format(time.RFC3339)}, &out); err != nil {
		return "", err
	}
	if out.APIKey == "" {
		return "", errors.New("headscale: create API key returned no key")
	}
	return out.APIKey, nil
}

// ExpireAPIKey ends a key's validity now (POST /api/v1/apikey/expire).
func (c *Client) ExpireAPIKey(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/api/v1/apikey/expire", nil, map[string]any{"id": id}, nil)
}

// Healthy asks GET /health.
func (c *Client) Healthy(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/health", nil, nil, nil)
}

// Version is Headscale's version as it reports it, e.g. "v0.29.6+dirty" (GET /version).
func (c *Client) Version(ctx context.Context) (string, error) {
	var out struct {
		Version string `json:"version"`
	}
	if err := c.do(ctx, http.MethodGet, "/version", nil, nil, &out); err != nil {
		return "", err
	}
	return out.Version, nil
}

// PublicKey is Headscale's noise public key, which every node pins ("mkey:<hex>"). v names
// the client capability the answer depends on; 113 is the oldest Headscale 0.29 serves.
func (c *Client) PublicKey(ctx context.Context) (string, error) {
	var out struct {
		PublicKey string `json:"publicKey"`
	}
	if err := c.do(ctx, http.MethodGet, "/key", url.Values{"v": {"113"}}, nil, &out); err != nil {
		return "", err
	}
	if out.PublicKey == "" {
		return "", errors.New("headscale: /key returned no key")
	}
	return out.PublicKey, nil
}
