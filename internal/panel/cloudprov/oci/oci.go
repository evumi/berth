// Package oci implements cloudprov.Provider for Oracle Cloud Infrastructure (OCI) Compute
// using pure Go RSA-SHA256 HTTP Request Signing (including Always-Free Ampere ARM VM.Standard.A1.Flex
// and preemptible instances).
package oci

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
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
)

type config struct {
	Region             string `json:"region"`
	CompartmentOCID    string `json:"compartment_ocid"`
	AvailabilityDomain string `json:"availability_domain,omitempty"`
	SubnetOCID         string `json:"subnet_ocid,omitempty"`
	DefaultImageOCID   string `json:"default_image_ocid,omitempty"`
}

type credJSON struct {
	TenancyOCID     string `json:"tenancy_ocid"`
	UserOCID        string `json:"user_ocid"`
	Fingerprint     string `json:"fingerprint"`
	PrivateKey      string `json:"private_key"`
	PrivateKeyPEM   string `json:"private_key_pem,omitempty"` // alias for private_key
	Region          string `json:"region,omitempty"`
	CompartmentOCID string `json:"compartment_ocid,omitempty"`
}

// Provider drives Oracle Cloud Infrastructure Compute instances.
type Provider struct {
	cfg     config
	creds   credJSON
	privKey *rsa.PrivateKey
	http    *http.Client
	nowFn   func() time.Time
}

// New constructs an OCI Compute provider from configJSON and OCI API signing key JSON.
func New(configJSON string, credentials []byte, httpClient *http.Client) (cloudprov.Provider, error) {
	var cfg config
	if strings.TrimSpace(configJSON) != "" {
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("oci: invalid config_json: %w", err)
		}
	}
	var c credJSON
	if err := json.Unmarshal(credentials, &c); err != nil {
		return nil, fmt.Errorf("%w: invalid OCI credentials JSON", cloudprov.ErrInvalidCredentials)
	}
	if c.PrivateKey == "" {
		c.PrivateKey = c.PrivateKeyPEM
	}
	if c.TenancyOCID == "" || c.UserOCID == "" || c.Fingerprint == "" || c.PrivateKey == "" {
		return nil, fmt.Errorf("%w: tenancy_ocid, user_ocid, fingerprint and private_key are required", cloudprov.ErrInvalidCredentials)
	}
	if cfg.Region == "" {
		cfg.Region = c.Region
	}
	if cfg.Region == "" {
		cfg.Region = "us-ashburn-1"
	}
	if !validRegion(cfg.Region) {
		return nil, fmt.Errorf("oci: invalid region %q", cfg.Region)
	}
	if cfg.CompartmentOCID == "" {
		cfg.CompartmentOCID = c.CompartmentOCID
	}
	if cfg.CompartmentOCID == "" {
		cfg.CompartmentOCID = c.TenancyOCID
	}
	key, err := parseRSAPrivateKey(c.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid private_key PEM", cloudprov.ErrInvalidCredentials)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Provider{
		cfg:     cfg,
		creds:   c,
		privKey: key,
		http:    httpClient,
		nowFn:   func() time.Time { return time.Now().UTC() },
	}, nil
}

func (p *Provider) Kind() core.CloudProviderKind { return core.CloudProviderOCI }

func (p *Provider) Capabilities() cloudprov.Capabilities {
	return cloudprov.Capabilities{
		BillingUnit:        core.BillingSecond,
		MinBillableSeconds: 60,
		SupportsSpot:       true,
		SupportsLabels:     true,
		SupportsUserData:   true,
		SupportsNestedVirt: false,
	}
}

func (p *Provider) Validate(ctx context.Context) error {
	var shapes []struct {
		Shape string `json:"shape"`
	}
	_, err := p.do(ctx, p.cfg.Region, http.MethodGet, "/20160918/shapes?compartmentId="+url.QueryEscape(p.cfg.CompartmentOCID), nil, &shapes)
	return err
}

func (p *Provider) CreateInstance(ctx context.Context, req cloudprov.CreateInstanceRequest) (cloudprov.Instance, error) {
	region := strings.TrimSpace(req.Region)
	if region == "" {
		region = p.cfg.Region
	}
	ad := p.cfg.AvailabilityDomain
	if req.Zone != "" {
		ad = req.Zone
	}
	if v, ok := req.ProviderConfig["availability_domain"].(string); ok && v != "" {
		ad = v
	}
	subnet := p.cfg.SubnetOCID
	if v, ok := req.ProviderConfig["subnet_ocid"].(string); ok && v != "" {
		subnet = v
	}
	imageID := strings.TrimSpace(req.ImageRef)
	if imageID == "" {
		imageID = p.cfg.DefaultImageOCID
	}
	if ad == "" || subnet == "" || imageID == "" || req.InstanceType == "" {
		return cloudprov.Instance{}, errors.New("oci: availability_domain, subnet_ocid, image_ref (image OCID), and instance_type (shape) are required")
	}

	body := map[string]any{
		"compartmentId":      p.cfg.CompartmentOCID,
		"availabilityDomain": ad,
		"displayName":        req.Name,
		"shape":              req.InstanceType,
		"sourceDetails": map[string]any{
			"sourceType": "image",
			"imageId":    imageID,
		},
		"createVnicDetails": map[string]any{
			"subnetId":       subnet,
			"assignPublicIp": true,
		},
		"freeformTags": req.Labels,
	}
	if strings.HasSuffix(req.InstanceType, ".Flex") {
		ocpus := floatFromAny(req.ProviderConfig["ocpus"], 2)
		memVal := req.ProviderConfig["memory_gb"]
		if memVal == nil {
			memVal = req.ProviderConfig["memory_in_gbs"]
		}
		memGB := floatFromAny(memVal, 12)
		body["shapeConfig"] = map[string]any{
			"ocpus":       ocpus,
			"memoryInGBs": memGB,
		}
	}
	if req.Spot {
		body["preemptibleInstanceConfig"] = map[string]any{
			"type": "TERMINATE",
			"preemptionAction": map[string]any{
				"type":               "TERMINATE",
				"preserveBootVolume": false,
			},
		}
	}
	if req.UserData != "" {
		body["metadata"] = map[string]string{
			"user_data": base64.StdEncoding.EncodeToString([]byte(req.UserData)),
		}
	}

	var resp ociInstance
	if _, err := p.do(ctx, region, http.MethodPost, "/20160918/instances", body, &resp); err != nil {
		return cloudprov.Instance{}, err
	}
	inst := resp.toNormalized()
	if region != p.cfg.Region && inst.ID != "" && !strings.Contains(inst.ID, "/") {
		inst.ID = region + "/" + inst.ID
	}
	return inst, nil
}

func (p *Provider) GetInstance(ctx context.Context, providerInstanceID string) (cloudprov.Instance, error) {
	region, id := splitRegionID(providerInstanceID, p.cfg.Region)
	var resp ociInstance
	if _, err := p.do(ctx, region, http.MethodGet, "/20160918/instances/"+url.PathEscape(id), nil, &resp); err != nil {
		return cloudprov.Instance{}, err
	}
	inst := resp.toNormalized()
	if region != p.cfg.Region && inst.ID != "" && !strings.Contains(inst.ID, "/") {
		inst.ID = region + "/" + inst.ID
	}
	return inst, nil
}

func (p *Provider) ListInstances(ctx context.Context, labels map[string]string) ([]cloudprov.Instance, error) {
	return p.ListInstancesInRegion(ctx, p.cfg.Region, labels)
}

func (p *Provider) ListInstancesInRegion(ctx context.Context, region string, labels map[string]string) ([]cloudprov.Instance, error) {
	if region == "" {
		region = p.cfg.Region
	}
	out := []cloudprov.Instance{}
	pageToken := ""
	for page := 0; page < 20; page++ {
		q := url.Values{"compartmentId": {p.cfg.CompartmentOCID}}
		if pageToken != "" {
			q.Set("page", pageToken)
		}
		var list []ociInstance
		hdr, err := p.do(ctx, region, http.MethodGet, "/20160918/instances?"+q.Encode(), nil, &list)
		if err != nil {
			return nil, err
		}
		for _, item := range list {
			norm := item.toNormalized()
			if norm.State == "terminated" {
				continue
			}
			if region != p.cfg.Region && norm.ID != "" && !strings.Contains(norm.ID, "/") {
				norm.ID = region + "/" + norm.ID
			}
			if matchAllLabels(norm.Labels, labels) {
				out = append(out, norm)
			}
		}
		next := strings.TrimSpace(hdr.Get("opc-next-page"))
		if next == "" {
			break
		}
		pageToken = next
	}
	return out, nil
}

func (p *Provider) DeleteInstance(ctx context.Context, providerInstanceID string) error {
	region, id := splitRegionID(providerInstanceID, p.cfg.Region)
	_, err := p.do(ctx, region, http.MethodDelete, "/20160918/instances/"+url.PathEscape(id)+"?preserveBootVolume=false", nil, nil)
	if errors.Is(err, cloudprov.ErrNotFound) {
		return nil
	}
	return err
}

func (p *Provider) ListRegions(_ context.Context) ([]cloudprov.RegionOption, error) {
	return []cloudprov.RegionOption{{ID: p.cfg.Region, Name: p.cfg.Region}}, nil
}

func (p *Provider) ListInstanceTypes(ctx context.Context, region string) ([]cloudprov.InstanceTypeOption, error) {
	if region == "" {
		region = p.cfg.Region
	}
	var shapes []struct {
		Shape      string  `json:"shape"`
		OCPUs      float64 `json:"ocpus"`
		MemoryInGB float64 `json:"memoryInGBs"`
	}
	if _, err := p.do(ctx, region, http.MethodGet, "/20160918/shapes?compartmentId="+url.QueryEscape(p.cfg.CompartmentOCID), nil, &shapes); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]cloudprov.InstanceTypeOption, 0, len(shapes))
	for _, s := range shapes {
		if seen[s.Shape] {
			continue
		}
		seen[s.Shape] = true
		arch := "amd64"
		if strings.Contains(s.Shape, ".A1.") || strings.Contains(s.Shape, ".A2.") {
			arch = "arm64"
		}
		out = append(out, cloudprov.InstanceTypeOption{
			ID:       s.Shape,
			Name:     s.Shape,
			VCPUs:    int(s.OCPUs),
			MemoryMB: int(s.MemoryInGB * 1024),
			Arch:     arch,
		})
	}
	return out, nil
}

type ociInstance struct {
	ID                 string            `json:"id"`
	DisplayName        string            `json:"displayName"`
	Region             string            `json:"region"`
	AvailabilityDomain string            `json:"availabilityDomain"`
	LifecycleState     string            `json:"lifecycleState"`
	FreeformTags       map[string]string `json:"freeformTags"`
	TimeCreated        string            `json:"timeCreated"`
}

func (o ociInstance) toNormalized() cloudprov.Instance {
	state := "creating"
	switch strings.ToUpper(o.LifecycleState) {
	case "PROVISIONING", "STARTING":
		state = "creating"
	case "RUNNING":
		state = "running"
	case "STOPPING", "TERMINATING":
		state = "stopping"
	case "STOPPED":
		// Stopped OCI instances retain boot volumes and reservations until terminated.
		state = "stopped"
	case "TERMINATED":
		state = "terminated"
	}
	var created time.Time
	if o.TimeCreated != "" {
		created, _ = time.Parse(time.RFC3339, o.TimeCreated)
	}
	return cloudprov.Instance{
		ID:        o.ID,
		Name:      o.DisplayName,
		Region:    o.Region,
		Zone:      o.AvailabilityDomain,
		State:     state,
		Labels:    o.FreeformTags,
		CreatedAt: created,
	}
}

func validRegion(r string) bool {
	if len(r) < 2 || len(r) > 40 {
		return false
	}
	for _, c := range r {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return r[0] != '-' && r[len(r)-1] != '-'
}

func splitRegionID(combined, fallbackRegion string) (string, string) {
	if r, id, ok := strings.Cut(combined, "/"); ok && r != "" && id != "" {
		return r, id
	}
	return fallbackRegion, combined
}

func (p *Provider) endpoint(region string) (string, error) {
	if region == "" {
		region = p.cfg.Region
	}
	if !validRegion(region) {
		return "", fmt.Errorf("oci: invalid region %q", region)
	}
	return fmt.Sprintf("https://iaas.%s.oraclecloud.com", region), nil
}

func (p *Provider) do(ctx context.Context, region, method, path string, body any, dst any) (http.Header, error) {
	baseURL, err := p.endpoint(region)
	if err != nil {
		return nil, err
	}
	var rawBody []byte
	var reader io.Reader
	if body != nil {
		var err error
		rawBody, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(rawBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	if err := p.signRequest(req, rawBody); err != nil {
		return nil, err
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oci %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return resp.Header, cloudprov.ErrNotFound
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return resp.Header, fmt.Errorf("%w (status %d)", cloudprov.ErrInvalidCredentials, resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests:
		return resp.Header, fmt.Errorf("%w (status %d)", cloudprov.ErrQuotaExceeded, resp.StatusCode)
	case resp.StatusCode >= 400:
		if strings.Contains(string(data), "LimitExceeded") || strings.Contains(string(data), "Out of host capacity") {
			return resp.Header, fmt.Errorf("%w: oci capacity or limit exceeded", cloudprov.ErrQuotaExceeded)
		}
		return resp.Header, fmt.Errorf("oci %s %s: status %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if dst != nil && len(data) > 0 {
		if err := json.Unmarshal(data, dst); err != nil {
			return resp.Header, fmt.Errorf("oci decode %s: %w", path, err)
		}
	}
	return resp.Header, nil
}

// signRequest signs an HTTP request per OCI Request Signatures v1 (rsa-sha256).
func (p *Provider) signRequest(req *http.Request, body []byte) error {
	dateStr := p.nowFn().UTC().Format(http.TimeFormat)
	req.Header.Set("Date", dateStr)
	req.Host = req.URL.Host

	target := strings.ToLower(req.Method) + " " + req.URL.RequestURI()
	headers := []string{"date", "(request-target)", "host"}
	lines := []string{
		"date: " + dateStr,
		"(request-target): " + target,
		"host: " + req.URL.Host,
	}
	if req.Method == http.MethodPost || req.Method == http.MethodPut || req.Method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/json")
		bodyHash := sha256.Sum256(body)
		b64Hash := base64.StdEncoding.EncodeToString(bodyHash[:])
		req.Header.Set("x-content-sha256", b64Hash)
		req.ContentLength = int64(len(body))
		headers = append(headers, "content-length", "content-type", "x-content-sha256")
		lines = append(lines,
			fmt.Sprintf("content-length: %d", len(body)),
			"content-type: application/json",
			"x-content-sha256: "+b64Hash,
		)
	}
	signingStr := strings.Join(lines, "\n")
	sum := sha256.Sum256([]byte(signingStr))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.privKey, crypto.SHA256, sum[:])
	if err != nil {
		return fmt.Errorf("oci sign request: %w", err)
	}
	keyID := fmt.Sprintf("%s/%s/%s", p.creds.TenancyOCID, p.creds.UserOCID, p.creds.Fingerprint)
	req.Header.Set("Authorization", fmt.Sprintf(
		`Signature version="1",headers="%s",keyId="%s",algorithm="rsa-sha256",signature="%s"`,
		strings.Join(headers, " "), keyID, base64.StdEncoding.EncodeToString(sig),
	))
	return nil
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

func floatFromAny(v any, def float64) float64 {
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return n
		}
	case int:
		if n > 0 {
			return float64(n)
		}
	}
	return def
}

func matchAllLabels(got, want map[string]string) bool {
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}
