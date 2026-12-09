// Package vultr implements cloudprov.Provider for the Vultr v2 REST API.
// Vultr bills Cloud Compute hourly (rounded up); Capabilities declares BillingHour so
// internal/panel/machines aligns teardown with the billing boundary automatically.
package vultr

import (
	"bytes"
	"context"
	"encoding/base64"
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

const (
	defaultBaseURL = "https://api.vultr.com/v2"
	// Ubuntu 24.04 LTS x64 default Vultr OS ID when no custom snapshot/image is set.
	defaultUbuntu2404OSID = 2284
)

type config struct {
	SSHKeyIDs       []string `json:"sshkey_id,omitempty"`
	SSHKeyIDsAlt    []string `json:"sshkey_ids,omitempty"` // alias for sshkey_id
	AttachVPC       []string `json:"attach_vpc,omitempty"`
	VPCIDs          []string `json:"vpc_ids,omitempty"` // alias for attach_vpc
	VPCID           string   `json:"vpc_id,omitempty"`  // single-VPC convenience alias
	FirewallGroupID string   `json:"firewall_group_id,omitempty"`
	EnableIPv6      bool     `json:"enable_ipv6,omitempty"`
	Backups         string   `json:"backups,omitempty"` // default "disabled"
}

type credJSON struct {
	APIKey string `json:"api_key"`
}

// Provider drives Vultr Cloud Compute instances via v2 REST API.
type Provider struct {
	cfg     config
	apiKey  string
	http    *http.Client
	baseURL string
}

// New constructs a Vultr provider. credentials may be a raw API key string or JSON {"api_key":"..."}.
func New(configJSON string, credentials []byte, httpClient *http.Client) (cloudprov.Provider, error) {
	var cfg config
	if strings.TrimSpace(configJSON) != "" {
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("vultr: invalid config_json: %w", err)
		}
	}
	raw := strings.TrimSpace(string(credentials))
	apiKey := raw
	if strings.HasPrefix(raw, "{") {
		var c credJSON
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return nil, fmt.Errorf("%w: invalid vultr credentials JSON", cloudprov.ErrInvalidCredentials)
		}
		apiKey = strings.TrimSpace(c.APIKey)
	}
	if len(cfg.SSHKeyIDs) == 0 && len(cfg.SSHKeyIDsAlt) > 0 {
		cfg.SSHKeyIDs = cfg.SSHKeyIDsAlt
	}
	if len(cfg.AttachVPC) == 0 && len(cfg.VPCIDs) > 0 {
		cfg.AttachVPC = cfg.VPCIDs
	}
	if len(cfg.AttachVPC) == 0 && strings.TrimSpace(cfg.VPCID) != "" {
		cfg.AttachVPC = []string{strings.TrimSpace(cfg.VPCID)}
	}
	if apiKey == "" {
		return nil, fmt.Errorf("%w: api_key is required", cloudprov.ErrInvalidCredentials)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Provider{
		cfg:     cfg,
		apiKey:  apiKey,
		http:    httpClient,
		baseURL: defaultBaseURL,
	}, nil
}

func (p *Provider) Kind() core.CloudProviderKind { return core.CloudProviderVultr }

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
	var resp struct {
		Account struct {
			Name string `json:"name"`
		} `json:"account"`
	}
	return p.do(ctx, http.MethodGet, "/account", nil, &resp)
}

func (p *Provider) CreateInstance(ctx context.Context, req cloudprov.CreateInstanceRequest) (cloudprov.Instance, error) {
	if req.Region == "" || req.InstanceType == "" {
		return cloudprov.Instance{}, errors.New("vultr: region and instance_type (plan) are required")
	}
	body := map[string]any{
		"region":      req.Region,
		"plan":        req.InstanceType,
		"label":       req.Name,
		"hostname":    req.Name,
		"backups":     "disabled",
		"enable_ipv6": p.cfg.EnableIPv6,
	}
	if p.cfg.Backups != "" {
		body["backups"] = p.cfg.Backups
	}
	sshKeys := p.cfg.SSHKeyIDs
	if override := stringListFromConfig(req.ProviderConfig, "sshkey_id", "sshkey_ids"); len(override) > 0 {
		sshKeys = override
	}
	if len(sshKeys) > 0 {
		body["sshkey_id"] = sshKeys
	}
	vpcs := p.cfg.AttachVPC
	if override := stringListFromConfig(req.ProviderConfig, "attach_vpc", "vpc_ids", "vpc_id"); len(override) > 0 {
		vpcs = override
	}
	if len(vpcs) > 0 {
		body["attach_vpc"] = vpcs
	}
	if p.cfg.FirewallGroupID != "" {
		body["firewall_group_id"] = p.cfg.FirewallGroupID
	}
	if fw, ok := req.ProviderConfig["firewall_group_id"].(string); ok && fw != "" {
		body["firewall_group_id"] = fw
	}
	if req.UserData != "" {
		body["user_data"] = base64.StdEncoding.EncodeToString([]byte(req.UserData))
	}
	tags := encodeTags(req.Labels)
	if len(tags) > 0 {
		body["tags"] = tags
	}

	// ImageRef conventions:
	//   "snapshot:<id>" -> snapshot_id (Golden Image)
	//   "os:<num>" or plain integer -> os_id
	//   "image:<id>" -> image_id (Marketplace)
	//   other non-empty string -> snapshot_id
	//   empty -> Ubuntu 24.04 LTS (os_id=2284)
	applyImageRef(body, req.ImageRef)

	var resp struct {
		Instance vultrInstance `json:"instance"`
	}
	if err := p.do(ctx, http.MethodPost, "/instances", body, &resp); err != nil {
		return cloudprov.Instance{}, err
	}
	return resp.Instance.toNormalized(), nil
}

func applyImageRef(body map[string]any, ref string) {
	ref = strings.TrimSpace(ref)
	switch {
	case ref == "":
		body["os_id"] = defaultUbuntu2404OSID
	case strings.HasPrefix(ref, "snapshot:"):
		body["snapshot_id"] = strings.TrimPrefix(ref, "snapshot:")
	case strings.HasPrefix(ref, "image:"):
		body["image_id"] = strings.TrimPrefix(ref, "image:")
	case strings.HasPrefix(ref, "os:"):
		if n, err := strconv.Atoi(strings.TrimPrefix(ref, "os:")); err == nil && n > 0 {
			body["os_id"] = n
		} else {
			body["os_id"] = defaultUbuntu2404OSID
		}
	default:
		if n, err := strconv.Atoi(ref); err == nil && n > 0 {
			body["os_id"] = n
		} else {
			body["snapshot_id"] = ref
		}
	}
}

func (p *Provider) GetInstance(ctx context.Context, providerInstanceID string) (cloudprov.Instance, error) {
	var resp struct {
		Instance vultrInstance `json:"instance"`
	}
	if err := p.do(ctx, http.MethodGet, "/instances/"+url.PathEscape(providerInstanceID), nil, &resp); err != nil {
		return cloudprov.Instance{}, err
	}
	return resp.Instance.toNormalized(), nil
}

func (p *Provider) ListInstances(ctx context.Context, labels map[string]string) ([]cloudprov.Instance, error) {
	tags := encodeTags(labels)
	out := []cloudprov.Instance{}
	cursor := ""
	for page := 0; page < 20; page++ {
		q := url.Values{"per_page": {"200"}}
		if len(tags) > 0 {
			// Filter server-side by the first deterministic tag, then verify all tags locally.
			q.Set("tag", tags[0])
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var resp struct {
			Instances []vultrInstance `json:"instances"`
			Meta      struct {
				Links struct {
					Next string `json:"next"`
				} `json:"links"`
			} `json:"meta"`
		}
		if err := p.do(ctx, http.MethodGet, "/instances?"+q.Encode(), nil, &resp); err != nil {
			return nil, err
		}
		for _, vi := range resp.Instances {
			norm := vi.toNormalized()
			if matchAllLabels(norm.Labels, labels) {
				out = append(out, norm)
			}
		}
		if resp.Meta.Links.Next == "" {
			break
		}
		cursor = resp.Meta.Links.Next
	}
	return out, nil
}

func (p *Provider) DeleteInstance(ctx context.Context, providerInstanceID string) error {
	err := p.do(ctx, http.MethodDelete, "/instances/"+url.PathEscape(providerInstanceID), nil, nil)
	if errors.Is(err, cloudprov.ErrNotFound) {
		return nil
	}
	return err
}

func (p *Provider) ListRegions(ctx context.Context) ([]cloudprov.RegionOption, error) {
	var resp struct {
		Regions []struct {
			ID      string `json:"id"`
			City    string `json:"city"`
			Country string `json:"country"`
		} `json:"regions"`
	}
	if err := p.do(ctx, http.MethodGet, "/regions", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]cloudprov.RegionOption, 0, len(resp.Regions))
	for _, r := range resp.Regions {
		name := r.ID
		if r.City != "" {
			name = r.City + ", " + r.Country
		}
		out = append(out, cloudprov.RegionOption{ID: r.ID, Name: name})
	}
	return out, nil
}

func (p *Provider) ListInstanceTypes(ctx context.Context, region string) ([]cloudprov.InstanceTypeOption, error) {
	out := []cloudprov.InstanceTypeOption{}
	cursor := ""
	for page := 0; page < 10; page++ {
		q := url.Values{"per_page": {"200"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var resp struct {
			Plans []struct {
				ID          string   `json:"id"`
				VCPUCount   int      `json:"vcpu_count"`
				RAM         int      `json:"ram"`
				MonthlyCost float64  `json:"monthly_cost"`
				Locations   []string `json:"locations"`
			} `json:"plans"`
			Meta struct {
				Links struct {
					Next string `json:"next"`
				} `json:"links"`
			} `json:"meta"`
		}
		if err := p.do(ctx, http.MethodGet, "/plans?"+q.Encode(), nil, &resp); err != nil {
			return nil, err
		}
		for _, pl := range resp.Plans {
			if region != "" && len(pl.Locations) > 0 && !contains(pl.Locations, region) {
				continue
			}
			hourlyCents := int((pl.MonthlyCost * 100.0) / 672.0) // Vultr bills monthly cap at 672h
			if hourlyCents == 0 && pl.MonthlyCost > 0 {
				hourlyCents = 1
			}
			out = append(out, cloudprov.InstanceTypeOption{
				ID:              pl.ID,
				Name:            pl.ID,
				VCPUs:           pl.VCPUCount,
				MemoryMB:        pl.RAM,
				Arch:            "amd64",
				HourlyCostCents: hourlyCents,
			})
		}
		if resp.Meta.Links.Next == "" {
			break
		}
		cursor = resp.Meta.Links.Next
	}
	return out, nil
}

type vultrInstance struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Hostname    string   `json:"hostname"`
	Region      string   `json:"region"`
	Status      string   `json:"status"`
	PowerStatus string   `json:"power_status"`
	MainIP      string   `json:"main_ip"`
	InternalIP  string   `json:"internal_ip"`
	Tags        []string `json:"tags"`
	DateCreated string   `json:"date_created"`
}

func (v vultrInstance) toNormalized() cloudprov.Instance {
	state := "creating"
	switch strings.ToLower(v.Status) {
	case "active":
		if strings.EqualFold(v.PowerStatus, "stopped") {
			// Powered-off Vultr instances still incur hourly charges until deleted.
			state = "stopped"
		} else {
			state = "running"
		}
	case "pending":
		state = "creating"
	case "halted", "suspended":
		state = "stopped"
	}
	name := v.Label
	if name == "" {
		name = v.Hostname
	}
	var created time.Time
	if v.DateCreated != "" {
		created, _ = time.Parse(time.RFC3339, v.DateCreated)
	}
	pubIP := v.MainIP
	if pubIP == "0.0.0.0" {
		pubIP = ""
	}
	return cloudprov.Instance{
		ID:        v.ID,
		Name:      name,
		Region:    v.Region,
		State:     state,
		PublicIP:  pubIP,
		PrivateIP: v.InternalIP,
		Labels:    decodeTags(v.Tags),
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
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("vultr %s %s: %w", method, path, err)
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
		return fmt.Errorf("vultr %s %s: status %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if dst != nil && len(data) > 0 {
		if err := json.Unmarshal(data, dst); err != nil {
			return fmt.Errorf("vultr decode %s: %w", path, err)
		}
	}
	return nil
}

func encodeTags(labels map[string]string) []string {
	if len(labels) == 0 {
		return nil
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+":"+labels[k])
	}
	return out
}

func decodeTags(tags []string) map[string]string {
	out := make(map[string]string, len(tags))
	for _, t := range tags {
		if k, v, ok := strings.Cut(t, ":"); ok {
			out[k] = v
		}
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

func contains(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func stringListFromConfig(cfg map[string]any, keys ...string) []string {
	for _, k := range keys {
		v, ok := cfg[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case string:
			if s := strings.TrimSpace(t); s != "" {
				return []string{s}
			}
		case []string:
			var out []string
			for _, item := range t {
				if s := strings.TrimSpace(item); s != "" {
					out = append(out, s)
				}
			}
			if len(out) > 0 {
				return out
			}
		case []any:
			var out []string
			for _, item := range t {
				if s, ok := item.(string); ok {
					if s = strings.TrimSpace(s); s != "" {
						out = append(out, s)
					}
				}
			}
			if len(out) > 0 {
				return out
			}
		}
	}
	return nil
}
