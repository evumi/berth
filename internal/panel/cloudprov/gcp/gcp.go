// Package gcp implements cloudprov.Provider for Google Compute Engine using standard HTTP
// and Service Account RSA JWT OAuth2 token exchange (no heavy GCP SDK dependency).
package gcp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
)

const (
	defaultBaseURL  = "https://compute.googleapis.com/compute/v1"
	defaultTokenURI = "https://oauth2.googleapis.com/token"
	computeScope    = "https://www.googleapis.com/auth/compute"
)

type config struct {
	ProjectID           string `json:"project_id"`
	DefaultZone         string `json:"default_zone,omitempty"`
	Network             string `json:"network,omitempty"`
	Subnetwork          string `json:"subnetwork,omitempty"`
	DiskSizeGB          int    `json:"disk_size_gb,omitempty"`
	ServiceAccount      string `json:"service_account,omitempty"`       // VM attached SA (optional)
	ServiceAccountEmail string `json:"service_account_email,omitempty"` // alias for service_account
}

type serviceAccountKey struct {
	Type        string `json:"type"`
	ProjectID   string `json:"project_id"`
	PrivateKey  string `json:"private_key"`
	ClientEmail string `json:"client_email"`
}

// Provider drives Google Compute Engine VMs (including Spot VMs and custom golden images).
type Provider struct {
	cfg      config
	sa       serviceAccountKey
	privKey  *rsa.PrivateKey
	http     *http.Client
	baseURL  string
	tokenURI string

	tokMu     sync.Mutex
	tok       string
	tokExpiry time.Time

	zoneMu      sync.Mutex
	regionZones map[string]string
}

// New constructs a GCP Compute Engine provider from configJSON and a Service Account JSON key.
func New(configJSON string, credentials []byte, httpClient *http.Client) (cloudprov.Provider, error) {
	var cfg config
	if strings.TrimSpace(configJSON) != "" {
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("gcp: invalid config_json: %w", err)
		}
	}
	var sa serviceAccountKey
	if err := json.Unmarshal(credentials, &sa); err != nil {
		return nil, fmt.Errorf("%w: service account JSON malformed", cloudprov.ErrInvalidCredentials)
	}
	if sa.ClientEmail == "" || sa.PrivateKey == "" {
		return nil, fmt.Errorf("%w: client_email and private_key are required", cloudprov.ErrInvalidCredentials)
	}
	if cfg.ProjectID == "" {
		cfg.ProjectID = sa.ProjectID
	}
	if cfg.ProjectID == "" {
		return nil, fmt.Errorf("%w: project_id is required", cloudprov.ErrInvalidCredentials)
	}
	if cfg.ServiceAccount == "" {
		cfg.ServiceAccount = cfg.ServiceAccountEmail
	}
	privKey, err := parseRSAPrivateKey(sa.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid private_key", cloudprov.ErrInvalidCredentials)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Provider{
		cfg:         cfg,
		sa:          sa,
		privKey:     privKey,
		http:        httpClient,
		baseURL:     defaultBaseURL,
		tokenURI:    defaultTokenURI,
		regionZones: map[string]string{},
	}, nil
}

func (p *Provider) Kind() core.CloudProviderKind { return core.CloudProviderGCP }

func (p *Provider) Capabilities() cloudprov.Capabilities {
	return cloudprov.Capabilities{
		BillingUnit:        core.BillingSecond,
		MinBillableSeconds: 60,
		SupportsSpot:       true,
		SupportsLabels:     true,
		SupportsUserData:   true,
		SupportsNestedVirt: true,
	}
}

func (p *Provider) Validate(ctx context.Context) error {
	var out struct {
		Name string `json:"name"`
	}
	if err := p.do(ctx, http.MethodGet, "/projects/"+url.PathEscape(p.cfg.ProjectID), nil, &out); err != nil {
		return err
	}
	if out.Name == "" {
		return fmt.Errorf("%w: unexpected project response", cloudprov.ErrInvalidCredentials)
	}
	return nil
}

func (p *Provider) CreateInstance(ctx context.Context, req cloudprov.CreateInstanceRequest) (cloudprov.Instance, error) {
	zone := p.resolveZone(ctx, req)
	if zone == "" {
		return cloudprov.Instance{}, errors.New("gcp: zone or region is required")
	}
	if req.Name == "" || req.InstanceType == "" {
		return cloudprov.Instance{}, errors.New("gcp: instance name and instance_type are required")
	}
	image := req.ImageRef
	if image == "" {
		if strings.EqualFold(req.Arch, "arm64") {
			image = "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-arm64"
		} else {
			image = "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64"
		}
	}
	diskGB := p.cfg.DiskSizeGB
	if v, ok := intFromAny(req.ProviderConfig["disk_size_gb"]); ok && v > 0 {
		diskGB = v
	}
	if diskGB <= 0 {
		diskGB = 40
	}
	network := p.cfg.Network
	if v, ok := req.ProviderConfig["network"].(string); ok && v != "" {
		network = v
	}
	if network == "" {
		network = "global/networks/default"
	}
	nic := map[string]any{
		"network": network,
		"accessConfigs": []map[string]any{
			{"type": "ONE_TO_ONE_NAT", "name": "External NAT"},
		},
	}
	subnetwork := p.cfg.Subnetwork
	if v, ok := req.ProviderConfig["subnetwork"].(string); ok && v != "" {
		subnetwork = v
	}
	if subnetwork != "" {
		nic["subnetwork"] = subnetwork
	}

	labels := sanitizeLabels(req.Labels)
	body := map[string]any{
		"name":        sanitizeName(req.Name),
		"machineType": fmt.Sprintf("zones/%s/machineTypes/%s", zone, req.InstanceType),
		"labels":      labels,
		"disks": []map[string]any{
			{
				"boot":       true,
				"autoDelete": true,
				"initializeParams": map[string]any{
					"sourceImage": image,
					"diskSizeGb":  fmt.Sprintf("%d", diskGB),
				},
			},
		},
		"networkInterfaces": []map[string]any{nic},
	}
	if req.Spot {
		body["scheduling"] = map[string]any{
			"provisioningModel":         "SPOT",
			"instanceTerminationAction": "DELETE",
			"automaticRestart":          false,
			"onHostMaintenance":         "TERMINATE",
		}
	}
	if req.UserData != "" {
		body["metadata"] = map[string]any{
			"items": []map[string]string{
				{"key": "startup-script", "value": req.UserData},
			},
		}
	}
	if nested, ok := req.ProviderConfig["enable_nested_virtualization"].(bool); ok && nested {
		body["advancedMachineFeatures"] = map[string]any{"enableNestedVirtualization": true}
	}
	if p.cfg.ServiceAccount != "" {
		body["serviceAccounts"] = []map[string]any{
			{"email": p.cfg.ServiceAccount, "scopes": []string{"https://www.googleapis.com/auth/logging.write"}},
		}
	}

	var op struct {
		Name     string `json:"name"`
		TargetID string `json:"targetId"`
		Status   string `json:"status"`
	}
	path := fmt.Sprintf("/projects/%s/zones/%s/instances", url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone))
	if err := p.do(ctx, http.MethodPost, path, body, &op); err != nil {
		return cloudprov.Instance{}, err
	}
	instName := sanitizeName(req.Name)
	return cloudprov.Instance{
		ID:        zone + "/" + instName,
		Name:      instName,
		Region:    regionFromZone(zone),
		Zone:      zone,
		State:     "creating",
		Labels:    labels,
		CreatedAt: time.Now().UTC(),
	}, nil
}

func (p *Provider) GetInstance(ctx context.Context, providerInstanceID string) (cloudprov.Instance, error) {
	zone, name, err := splitZoneInstance(providerInstanceID)
	if err != nil {
		return cloudprov.Instance{}, err
	}
	var raw gcpInstance
	path := fmt.Sprintf("/projects/%s/zones/%s/instances/%s", url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone), url.PathEscape(name))
	if err := p.do(ctx, http.MethodGet, path, nil, &raw); err != nil {
		return cloudprov.Instance{}, err
	}
	return raw.toNormalized(zone), nil
}

func (p *Provider) ListInstances(ctx context.Context, labels map[string]string) ([]cloudprov.Instance, error) {
	clean := sanitizeLabels(labels)
	var filters []string
	keys := make([]string, 0, len(clean))
	for k := range clean {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		filters = append(filters, fmt.Sprintf("labels.%s=%s", k, clean[k]))
	}
	basePath := fmt.Sprintf("/projects/%s/aggregated/instances", url.PathEscape(p.cfg.ProjectID))
	out := []cloudprov.Instance{}
	pageToken := ""
	for page := 0; page < 20; page++ {
		q := url.Values{}
		if len(filters) > 0 {
			q.Set("filter", strings.Join(filters, " AND "))
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		path := basePath
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}
		var resp struct {
			NextPageToken string `json:"nextPageToken"`
			Items         map[string]struct {
				Instances []gcpInstance `json:"instances"`
			} `json:"items"`
		}
		if err := p.do(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, err
		}
		for scope, list := range resp.Items {
			zone := strings.TrimPrefix(scope, "zones/")
			for _, inst := range list.Instances {
				norm := inst.toNormalized(zone)
				if matchAllLabels(norm.Labels, clean) {
					out = append(out, norm)
				}
			}
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return out, nil
}

func (p *Provider) DeleteInstance(ctx context.Context, providerInstanceID string) error {
	zone, name, err := splitZoneInstance(providerInstanceID)
	if err != nil {
		return err
	}
	path := fmt.Sprintf("/projects/%s/zones/%s/instances/%s", url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone), url.PathEscape(name))
	err = p.do(ctx, http.MethodDelete, path, nil, nil)
	if errors.Is(err, cloudprov.ErrNotFound) {
		return nil
	}
	return err
}

func (p *Provider) ListRegions(ctx context.Context) ([]cloudprov.RegionOption, error) {
	var resp struct {
		Items []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"items"`
	}
	if err := p.do(ctx, http.MethodGet, "/projects/"+url.PathEscape(p.cfg.ProjectID)+"/regions", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]cloudprov.RegionOption, 0, len(resp.Items))
	for _, r := range resp.Items {
		label := r.Name
		if r.Description != "" {
			label = r.Description
		}
		out = append(out, cloudprov.RegionOption{ID: r.Name, Name: label})
	}
	return out, nil
}

func (p *Provider) ListInstanceTypes(ctx context.Context, region string) ([]cloudprov.InstanceTypeOption, error) {
	zone := p.cfg.DefaultZone
	if region != "" {
		if strings.Count(region, "-") >= 2 {
			zone = region
		} else {
			zone = p.defaultZoneForRegion(ctx, region)
		}
	}
	if zone == "" {
		zone = "us-central1-a"
	}
	var resp struct {
		Items []struct {
			Name        string `json:"name"`
			GuestCpus   int    `json:"guestCpus"`
			MemoryMb    int    `json:"memoryMb"`
			Description string `json:"description"`
		} `json:"items"`
	}
	path := fmt.Sprintf("/projects/%s/zones/%s/machineTypes", url.PathEscape(p.cfg.ProjectID), url.PathEscape(zone))
	if err := p.do(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]cloudprov.InstanceTypeOption, 0, len(resp.Items))
	for _, mt := range resp.Items {
		arch := "amd64"
		if strings.HasPrefix(mt.Name, "t2a-") || strings.HasPrefix(mt.Name, "c4a-") {
			arch = "arm64"
		}
		out = append(out, cloudprov.InstanceTypeOption{
			ID:       mt.Name,
			Name:     mt.Name,
			VCPUs:    mt.GuestCpus,
			MemoryMB: mt.MemoryMb,
			Arch:     arch,
		})
	}
	return out, nil
}

type gcpInstance struct {
	Name              string            `json:"name"`
	Status            string            `json:"status"`
	Zone              string            `json:"zone"`
	Labels            map[string]string `json:"labels"`
	CreationTimestamp string            `json:"creationTimestamp"`
	NetworkInterfaces []struct {
		NetworkIP     string `json:"networkIP"`
		AccessConfigs []struct {
			NatIP string `json:"natIP"`
		} `json:"accessConfigs"`
	} `json:"networkInterfaces"`
}

func (g gcpInstance) toNormalized(zone string) cloudprov.Instance {
	if zone == "" && g.Zone != "" {
		parts := strings.Split(g.Zone, "/")
		zone = parts[len(parts)-1]
	}
	var pubIP, privIP string
	if len(g.NetworkInterfaces) > 0 {
		privIP = g.NetworkInterfaces[0].NetworkIP
		if len(g.NetworkInterfaces[0].AccessConfigs) > 0 {
			pubIP = g.NetworkInterfaces[0].AccessConfigs[0].NatIP
		}
	}
	var created time.Time
	if g.CreationTimestamp != "" {
		created, _ = time.Parse(time.RFC3339, g.CreationTimestamp)
	}
	return cloudprov.Instance{
		ID:        zone + "/" + g.Name,
		Name:      g.Name,
		Region:    regionFromZone(zone),
		Zone:      zone,
		State:     normalizeGCPState(g.Status),
		PublicIP:  pubIP,
		PrivateIP: privIP,
		Labels:    g.Labels,
		CreatedAt: created,
	}
}

func normalizeGCPState(s string) string {
	switch strings.ToUpper(s) {
	case "PROVISIONING", "STAGING":
		return "creating"
	case "RUNNING":
		return "running"
	case "STOPPING", "SUSPENDING":
		return "stopping"
	case "TERMINATED", "SUSPENDED":
		// GCE keeps TERMINATED/SUSPENDED instances (and bills disks/IPs) until deleted.
		return "stopped"
	default:
		return strings.ToLower(s)
	}
}

func (p *Provider) defaultZoneForRegion(ctx context.Context, region string) string {
	p.zoneMu.Lock()
	if z, ok := p.regionZones[region]; ok && z != "" {
		p.zoneMu.Unlock()
		return z
	}
	p.zoneMu.Unlock()

	var reg struct {
		Zones []string `json:"zones"`
	}
	path := fmt.Sprintf("/projects/%s/regions/%s", url.PathEscape(p.cfg.ProjectID), url.PathEscape(region))
	if err := p.do(ctx, http.MethodGet, path, nil, &reg); err == nil && len(reg.Zones) > 0 {
		sort.Strings(reg.Zones)
		parts := strings.Split(reg.Zones[0], "/")
		if z := parts[len(parts)-1]; z != "" {
			p.zoneMu.Lock()
			p.regionZones[region] = z
			p.zoneMu.Unlock()
			return z
		}
	}
	return region + "-a"
}

func (p *Provider) resolveZone(ctx context.Context, req cloudprov.CreateInstanceRequest) string {
	if req.Zone != "" {
		return req.Zone
	}
	if z, ok := req.ProviderConfig["zone"].(string); ok && z != "" {
		return z
	}
	if req.Region != "" {
		if strings.Count(req.Region, "-") >= 2 {
			return req.Region
		}
		return p.defaultZoneForRegion(ctx, req.Region)
	}
	return p.cfg.DefaultZone
}

func regionFromZone(zone string) string {
	idx := strings.LastIndex(zone, "-")
	if idx <= 0 {
		return zone
	}
	return zone[:idx]
}

func splitZoneInstance(id string) (string, string, error) {
	zone, name, ok := strings.Cut(id, "/")
	if !ok || zone == "" || name == "" {
		return "", "", fmt.Errorf("gcp: invalid instance id %q (expected zone/name)", id)
	}
	return zone, name, nil
}

func (p *Provider) do(ctx context.Context, method, path string, body any, dst any) error {
	tok, err := p.accessToken(ctx)
	if err != nil {
		return err
	}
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
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("gcp %s %s: %w", method, path, err)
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
		if strings.Contains(string(data), "QUOTA_EXCEEDED") {
			return fmt.Errorf("%w: gcp quota exceeded", cloudprov.ErrQuotaExceeded)
		}
		return fmt.Errorf("gcp %s %s: status %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if dst != nil && len(data) > 0 {
		if err := json.Unmarshal(data, dst); err != nil {
			return fmt.Errorf("gcp decode %s: %w", path, err)
		}
	}
	return nil
}

func (p *Provider) accessToken(ctx context.Context) (string, error) {
	p.tokMu.Lock()
	defer p.tokMu.Unlock()
	if p.tok != "" && time.Now().Add(60*time.Second).Before(p.tokExpiry) {
		return p.tok, nil
	}
	now := time.Now().UTC()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claimsRaw, err := json.Marshal(map[string]any{
		"iss":   p.sa.ClientEmail,
		"scope": computeScope,
		"aud":   p.tokenURI,
		"iat":   now.Unix(),
		"exp":   now.Add(55 * time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	signingInput := header + "." + base64.RawURLEncoding.EncodeToString(claimsRaw)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.privKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("gcp sign jwt: %w", err)
	}
	assertion := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
	form.Set("assertion", assertion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("gcp oauth token: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("%w: oauth token status %d", cloudprov.ErrInvalidCredentials, resp.StatusCode)
	}
	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(data, &tr); err != nil || tr.AccessToken == "" {
		return "", fmt.Errorf("%w: invalid oauth token response", cloudprov.ErrInvalidCredentials)
	}
	ttl := time.Duration(tr.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	p.tok = tr.AccessToken
	p.tokExpiry = now.Add(ttl)
	return p.tok, nil
}

func parseRSAPrivateKey(pemText string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("no pem block")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
		return nil, errors.New("not an RSA key")
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}

func sanitizeName(s string) string {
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
	if out == "" || (out[0] >= '0' && out[0] <= '9') {
		out = "b-" + out
	}
	if len(out) > 62 {
		out = strings.TrimRight(out[:62], "-")
	}
	return out
}

func sanitizeLabelPart(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := b.String()
	if len(out) > 63 {
		out = out[:63]
	}
	return out
}

func sanitizeLabels(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		ck := sanitizeLabelPart(k)
		if ck == "" {
			continue
		}
		out[ck] = sanitizeLabelPart(v)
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

func intFromAny(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}
