// Package hetzner implements cloudprov.Provider for the Hetzner Cloud REST API v1.
// Hetzner bills servers hourly (with a monthly cap); Capabilities declares BillingHour.
package hetzner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
)

const defaultBaseURL = "https://api.hetzner.cloud/v1"

type config struct {
	SSHKeys      []string `json:"ssh_keys,omitempty"`
	Networks     []int64  `json:"networks,omitempty"`
	FirewallIDs  []int64  `json:"firewalls,omitempty"`
	DefaultImage string   `json:"default_image,omitempty"`
}

type credJSON struct {
	APIToken string `json:"api_token"`
	Token    string `json:"token"`
}

// Provider drives Hetzner Cloud servers via REST API v1.
type Provider struct {
	cfg     config
	token   string
	http    *http.Client
	baseURL string
}

// New constructs a Hetzner Cloud provider. credentials may be a raw API token or JSON {"api_token":"..."}.
func New(configJSON string, credentials []byte, httpClient *http.Client) (cloudprov.Provider, error) {
	var cfg config
	if strings.TrimSpace(configJSON) != "" {
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("hetzner: invalid config_json: %w", err)
		}
	}
	raw := strings.TrimSpace(string(credentials))
	tok := raw
	if strings.HasPrefix(raw, "{") {
		var c credJSON
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return nil, fmt.Errorf("%w: invalid hetzner credentials JSON", cloudprov.ErrInvalidCredentials)
		}
		tok = strings.TrimSpace(c.APIToken)
		if tok == "" {
			tok = strings.TrimSpace(c.Token)
		}
	}
	if tok == "" {
		return nil, fmt.Errorf("%w: api_token is required", cloudprov.ErrInvalidCredentials)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Provider{cfg: cfg, token: tok, http: httpClient, baseURL: defaultBaseURL}, nil
}

func (p *Provider) Kind() core.CloudProviderKind { return core.CloudProviderHetzner }

func (p *Provider) Capabilities() cloudprov.Capabilities {
	return cloudprov.Capabilities{
		BillingUnit:        core.BillingHour,
		MinBillableSeconds: 3600,
		SupportsSpot:       false,
		SupportsLabels:     true,
		SupportsUserData:   true,
		SupportsNestedVirt: false,
	}
}

func (p *Provider) Validate(ctx context.Context) error {
	var out struct {
		Locations []struct {
			Name string `json:"name"`
		} `json:"locations"`
	}
	return p.do(ctx, http.MethodGet, "/locations", nil, &out)
}

func (p *Provider) CreateInstance(ctx context.Context, req cloudprov.CreateInstanceRequest) (cloudprov.Instance, error) {
	if req.Name == "" || req.InstanceType == "" {
		return cloudprov.Instance{}, errors.New("hetzner: name and instance_type (server_type) are required")
	}
	image := strings.TrimSpace(req.ImageRef)
	if image == "" {
		image = p.cfg.DefaultImage
	}
	if image == "" {
		image = "ubuntu-24.04"
	}
	body := map[string]any{
		"name":               sanitizeDNS(req.Name),
		"server_type":        req.InstanceType,
		"image":              image,
		"start_after_create": true,
		"labels":             sanitizeLabels(req.Labels),
	}
	if req.Region != "" {
		body["location"] = req.Region
	}
	if req.UserData != "" {
		body["user_data"] = req.UserData
	}
	if len(p.cfg.SSHKeys) > 0 {
		body["ssh_keys"] = p.cfg.SSHKeys
	}
	networks := p.cfg.Networks
	if ns := int64SliceFromAny(req.ProviderConfig["networks"]); len(ns) > 0 {
		networks = ns
	}
	if len(networks) > 0 {
		body["networks"] = networks
	}
	fwIDs := p.cfg.FirewallIDs
	if fs := int64SliceFromAny(req.ProviderConfig["firewalls"]); len(fs) > 0 {
		fwIDs = fs
	}
	if len(fwIDs) > 0 {
		fws := make([]map[string]int64, len(fwIDs))
		for i, id := range fwIDs {
			fws[i] = map[string]int64{"firewall": id}
		}
		body["firewalls"] = fws
	}
	var resp struct {
		Server hcloudServer `json:"server"`
	}
	if err := p.do(ctx, http.MethodPost, "/servers", body, &resp); err != nil {
		return cloudprov.Instance{}, err
	}
	return resp.Server.toNormalized(), nil
}

func (p *Provider) GetInstance(ctx context.Context, providerInstanceID string) (cloudprov.Instance, error) {
	var resp struct {
		Server hcloudServer `json:"server"`
	}
	if err := p.do(ctx, http.MethodGet, "/servers/"+url.PathEscape(providerInstanceID), nil, &resp); err != nil {
		return cloudprov.Instance{}, err
	}
	return resp.Server.toNormalized(), nil
}

func (p *Provider) ListInstances(ctx context.Context, labels map[string]string) ([]cloudprov.Instance, error) {
	clean := sanitizeLabels(labels)
	var selector string
	if len(clean) > 0 {
		keys := make([]string, 0, len(clean))
		for k := range clean {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+"=="+clean[k])
		}
		selector = strings.Join(parts, ",")
	}
	out := []cloudprov.Instance{}
	nextPage := 1
	for iter := 0; iter < 20 && nextPage > 0; iter++ {
		q := url.Values{
			"per_page": {"50"},
			"page":     {strconv.Itoa(nextPage)},
		}
		if selector != "" {
			q.Set("label_selector", selector)
		}
		var resp struct {
			Servers []hcloudServer `json:"servers"`
			Meta    struct {
				Pagination struct {
					NextPage *int `json:"next_page"`
				} `json:"pagination"`
			} `json:"meta"`
		}
		if err := p.do(ctx, http.MethodGet, "/servers?"+q.Encode(), nil, &resp); err != nil {
			return nil, err
		}
		for _, s := range resp.Servers {
			norm := s.toNormalized()
			if matchAllLabels(norm.Labels, clean) {
				out = append(out, norm)
			}
		}
		if resp.Meta.Pagination.NextPage == nil || *resp.Meta.Pagination.NextPage <= nextPage {
			break
		}
		nextPage = *resp.Meta.Pagination.NextPage
	}
	return out, nil
}

func (p *Provider) DeleteInstance(ctx context.Context, providerInstanceID string) error {
	err := p.do(ctx, http.MethodDelete, "/servers/"+url.PathEscape(providerInstanceID), nil, nil)
	if errors.Is(err, cloudprov.ErrNotFound) {
		return nil
	}
	return err
}

func (p *Provider) ListRegions(ctx context.Context) ([]cloudprov.RegionOption, error) {
	var resp struct {
		Locations []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"locations"`
	}
	if err := p.do(ctx, http.MethodGet, "/locations", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]cloudprov.RegionOption, 0, len(resp.Locations))
	for _, l := range resp.Locations {
		label := l.Name
		if l.Description != "" {
			label = l.Description
		}
		out = append(out, cloudprov.RegionOption{ID: l.Name, Name: label})
	}
	return out, nil
}

func (p *Provider) ListInstanceTypes(ctx context.Context, region string) ([]cloudprov.InstanceTypeOption, error) {
	out := []cloudprov.InstanceTypeOption{}
	nextPage := 1
	for iter := 0; iter < 10 && nextPage > 0; iter++ {
		var resp struct {
			ServerTypes []struct {
				Name         string  `json:"name"`
				Cores        int     `json:"cores"`
				Memory       float64 `json:"memory"` // GiB
				Architecture string  `json:"architecture"`
				Prices       []struct {
					Location    string `json:"location"`
					PriceHourly struct {
						Gross string `json:"gross"`
					} `json:"price_hourly"`
				} `json:"prices"`
			} `json:"server_types"`
			Meta struct {
				Pagination struct {
					NextPage *int `json:"next_page"`
				} `json:"pagination"`
			} `json:"meta"`
		}
		path := fmt.Sprintf("/server_types?per_page=50&page=%d", nextPage)
		if err := p.do(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, err
		}
		for _, st := range resp.ServerTypes {
			arch := "amd64"
			if strings.EqualFold(st.Architecture, "arm") {
				arch = "arm64"
			}
			hourlyCents := 0
			for _, pr := range st.Prices {
				if region == "" || pr.Location == region {
					if v, err := strconv.ParseFloat(pr.PriceHourly.Gross, 64); err == nil {
						hourlyCents = int(v*100 + 0.5)
					}
					break
				}
			}
			out = append(out, cloudprov.InstanceTypeOption{
				ID:              st.Name,
				Name:            st.Name,
				VCPUs:           st.Cores,
				MemoryMB:        int(st.Memory * 1024),
				Arch:            arch,
				HourlyCostCents: hourlyCents,
			})
		}
		if resp.Meta.Pagination.NextPage == nil || *resp.Meta.Pagination.NextPage <= nextPage {
			break
		}
		nextPage = *resp.Meta.Pagination.NextPage
	}
	return out, nil
}

type hcloudServer struct {
	ID         int64             `json:"id"`
	Name       string            `json:"name"`
	Status     string            `json:"status"`
	Created    string            `json:"created"`
	Labels     map[string]string `json:"labels"`
	Datacenter struct {
		Location struct {
			Name string `json:"name"`
		} `json:"location"`
	} `json:"datacenter"`
	PublicNet struct {
		IPv4 struct {
			IP string `json:"ip"`
		} `json:"ipv4"`
	} `json:"public_net"`
}

func (s hcloudServer) toNormalized() cloudprov.Instance {
	state := "creating"
	switch strings.ToLower(s.Status) {
	case "initializing", "starting":
		state = "creating"
	case "running":
		state = "running"
	case "stopping", "deleting":
		state = "stopping"
	case "off":
		// Powered-off Hetzner servers continue billing hourly until deleted.
		state = "stopped"
	}
	var created time.Time
	if s.Created != "" {
		created, _ = time.Parse(time.RFC3339, s.Created)
	}
	return cloudprov.Instance{
		ID:        strconv.FormatInt(s.ID, 10),
		Name:      s.Name,
		Region:    s.Datacenter.Location.Name,
		State:     state,
		PublicIP:  s.PublicNet.IPv4.IP,
		Labels:    s.Labels,
		CreatedAt: created,
	}
}

func (p *Provider) do(ctx context.Context, method, path string, body any, dst any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.baseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("hetzner %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return cloudprov.ErrNotFound
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w (status %d)", cloudprov.ErrInvalidCredentials, resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("%w (status %d)", cloudprov.ErrQuotaExceeded, resp.StatusCode)
	case resp.StatusCode >= 400:
		if strings.Contains(string(data), "resource_limit_exceeded") {
			return fmt.Errorf("%w: hetzner resource limit exceeded", cloudprov.ErrQuotaExceeded)
		}
		return fmt.Errorf("hetzner %s %s: status %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if dst != nil && len(data) > 0 {
		if err := json.Unmarshal(data, dst); err != nil {
			return fmt.Errorf("hetzner decode %s: %w", path, err)
		}
	}
	return nil
}

func sanitizeDNS(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "berth-vm"
	}
	if len(out) > 63 {
		out = strings.TrimRight(out[:63], "-")
	}
	return out
}

func sanitizeLabels(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		ck := sanitizeLabel(k)
		if ck == "" {
			continue
		}
		out[ck] = sanitizeLabel(v)
	}
	return out
}

func sanitizeLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_.")
	if len(out) > 63 {
		out = out[:63]
	}
	return out
}

func matchAllLabels(got, want map[string]string) bool {
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

func int64SliceFromAny(v any) []int64 {
	switch s := v.(type) {
	case []int64:
		return s
	case []any:
		out := make([]int64, 0, len(s))
		for _, item := range s {
			switch n := item.(type) {
			case float64:
				if n > 0 {
					out = append(out, int64(n))
				}
			case int64:
				if n > 0 {
					out = append(out, n)
				}
			case int:
				if n > 0 {
					out = append(out, int64(n))
				}
			}
		}
		return out
	default:
		return nil
	}
}
