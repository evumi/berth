// Package aws implements cloudprov.Provider for Amazon EC2 using pure Go
// AWS Signature Version 4 signing and the EC2 Query API (no heavy AWS SDK dependency).
package aws

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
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

const ec2APIVersion = "2016-11-15"

type config struct {
	Region           string   `json:"region,omitempty"`
	DefaultAMI       string   `json:"default_ami,omitempty"`
	SubnetID         string   `json:"subnet_id,omitempty"`
	SecurityGroupIDs []string `json:"security_group_ids,omitempty"`
	KeyName          string   `json:"key_name,omitempty"`
}

type credsJSON struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	SessionToken    string `json:"session_token,omitempty"`
}

// Provider drives Amazon EC2 instances (including EC2 Spot and ARM64 Graviton).
type Provider struct {
	cfg   config
	creds credsJSON
	http  *http.Client
	nowFn func() time.Time
}

// New constructs an AWS EC2 provider from configJSON and IAM access key JSON credentials.
func New(configJSON string, credentials []byte, httpClient *http.Client) (cloudprov.Provider, error) {
	var cfg config
	if strings.TrimSpace(configJSON) != "" {
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("aws: invalid config_json: %w", err)
		}
	}
	var c credsJSON
	if err := json.Unmarshal(credentials, &c); err != nil {
		return nil, fmt.Errorf("%w: invalid AWS credentials JSON", cloudprov.ErrInvalidCredentials)
	}
	if strings.TrimSpace(c.AccessKeyID) == "" || strings.TrimSpace(c.SecretAccessKey) == "" {
		return nil, fmt.Errorf("%w: access_key_id and secret_access_key are required", cloudprov.ErrInvalidCredentials)
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if !validRegion(cfg.Region) {
		return nil, fmt.Errorf("aws: invalid region %q", cfg.Region)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Provider{
		cfg:   cfg,
		creds: c,
		http:  httpClient,
		nowFn: func() time.Time { return time.Now().UTC() },
	}, nil
}

func (p *Provider) Kind() core.CloudProviderKind { return core.CloudProviderAWS }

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
	params := url.Values{
		"Action":       {"DescribeRegions"},
		"RegionName.1": {p.cfg.Region},
	}
	_, err := p.do(ctx, p.cfg.Region, params)
	return err
}

func (p *Provider) CreateInstance(ctx context.Context, req cloudprov.CreateInstanceRequest) (cloudprov.Instance, error) {
	region := req.Region
	if region == "" {
		region = p.cfg.Region
	}
	imageID := strings.TrimSpace(req.ImageRef)
	if imageID == "" {
		imageID = p.cfg.DefaultAMI
	}
	if imageID == "" || req.InstanceType == "" {
		return cloudprov.Instance{}, errors.New("aws: image_ref (AMI ID) and instance_type are required")
	}

	params := url.Values{
		"Action":       {"RunInstances"},
		"ImageId":      {imageID},
		"InstanceType": {req.InstanceType},
		"MinCount":     {"1"},
		"MaxCount":     {"1"},
	}
	if req.UserData != "" {
		params.Set("UserData", base64.StdEncoding.EncodeToString([]byte(req.UserData)))
	}
	if req.Spot {
		params.Set("InstanceMarketOptions.MarketType", "spot")
		params.Set("InstanceMarketOptions.SpotOptions.SpotInstanceType", "one-time")
		params.Set("InstanceMarketOptions.SpotOptions.InstanceInterruptionBehavior", "terminate")
	}
	subnet := p.cfg.SubnetID
	if v, ok := req.ProviderConfig["subnet_id"].(string); ok && v != "" {
		subnet = v
	}
	if subnet != "" {
		params.Set("SubnetId", subnet)
	}
	keyName := p.cfg.KeyName
	if v, ok := req.ProviderConfig["key_name"].(string); ok && v != "" {
		keyName = v
	}
	if keyName != "" {
		params.Set("KeyName", keyName)
	}
	for i, sg := range p.cfg.SecurityGroupIDs {
		params.Set(fmt.Sprintf("SecurityGroupId.%d", i+1), sg)
	}

	// Attach tags atomically at launch so orphan reconciliation sees them immediately.
	params.Set("TagSpecification.1.ResourceType", "instance")
	tagIdx := 1
	if req.Name != "" {
		params.Set(fmt.Sprintf("TagSpecification.1.Tag.%d.Key", tagIdx), "Name")
		params.Set(fmt.Sprintf("TagSpecification.1.Tag.%d.Value", tagIdx), req.Name)
		tagIdx++
	}
	keys := make([]string, 0, len(req.Labels))
	for k := range req.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		params.Set(fmt.Sprintf("TagSpecification.1.Tag.%d.Key", tagIdx), k)
		params.Set(fmt.Sprintf("TagSpecification.1.Tag.%d.Value", tagIdx), req.Labels[k])
		tagIdx++
	}

	raw, err := p.do(ctx, region, params)
	if err != nil {
		return cloudprov.Instance{}, err
	}
	var resp struct {
		Instances []ec2XMLInstance `xml:"instancesSet>item"`
	}
	if err := xml.Unmarshal(raw, &resp); err != nil {
		return cloudprov.Instance{}, fmt.Errorf("aws parse RunInstances: %w", err)
	}
	if len(resp.Instances) == 0 {
		return cloudprov.Instance{}, errors.New("aws: RunInstances returned no instances")
	}
	inst := resp.Instances[0].toNormalized(region)
	// Encode region with instance ID so cross-region Get/Delete require no extra state.
	inst.ID = region + "/" + inst.ID
	return inst, nil
}

func (p *Provider) GetInstance(ctx context.Context, providerInstanceID string) (cloudprov.Instance, error) {
	region, id := splitRegionID(providerInstanceID, p.cfg.Region)
	params := url.Values{
		"Action":       {"DescribeInstances"},
		"InstanceId.1": {id},
	}
	raw, err := p.do(ctx, region, params)
	if err != nil {
		return cloudprov.Instance{}, err
	}
	var resp struct {
		Reservations []struct {
			Instances []ec2XMLInstance `xml:"instancesSet>item"`
		} `xml:"reservationSet>item"`
	}
	if err := xml.Unmarshal(raw, &resp); err != nil {
		return cloudprov.Instance{}, fmt.Errorf("aws parse DescribeInstances: %w", err)
	}
	for _, r := range resp.Reservations {
		for _, item := range r.Instances {
			inst := item.toNormalized(region)
			inst.ID = region + "/" + inst.ID
			return inst, nil
		}
	}
	return cloudprov.Instance{}, cloudprov.ErrNotFound
}

func (p *Provider) ListInstances(ctx context.Context, labels map[string]string) ([]cloudprov.Instance, error) {
	return p.ListInstancesInRegion(ctx, p.cfg.Region, labels)
}

func (p *Provider) ListInstancesInRegion(ctx context.Context, region string, labels map[string]string) ([]cloudprov.Instance, error) {
	if region == "" {
		region = p.cfg.Region
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := []cloudprov.Instance{}
	nextToken := ""
	for page := 0; page < 20; page++ {
		params := url.Values{
			"Action": {"DescribeInstances"},
		}
		fIdx := 1
		params.Set(fmt.Sprintf("Filter.%d.Name", fIdx), "instance-state-name")
		params.Set(fmt.Sprintf("Filter.%d.Value.1", fIdx), "pending")
		params.Set(fmt.Sprintf("Filter.%d.Value.2", fIdx), "running")
		params.Set(fmt.Sprintf("Filter.%d.Value.3", fIdx), "stopping")
		params.Set(fmt.Sprintf("Filter.%d.Value.4", fIdx), "stopped")
		fIdx++
		for _, k := range keys {
			params.Set(fmt.Sprintf("Filter.%d.Name", fIdx), "tag:"+k)
			params.Set(fmt.Sprintf("Filter.%d.Value.1", fIdx), labels[k])
			fIdx++
		}
		if nextToken != "" {
			params.Set("NextToken", nextToken)
		}
		raw, err := p.do(ctx, region, params)
		if err != nil {
			return nil, err
		}
		var resp struct {
			NextToken    string `xml:"nextToken"`
			Reservations []struct {
				Instances []ec2XMLInstance `xml:"instancesSet>item"`
			} `xml:"reservationSet>item"`
		}
		if err := xml.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("aws parse DescribeInstances: %w", err)
		}
		for _, r := range resp.Reservations {
			for _, item := range r.Instances {
				inst := item.toNormalized(region)
				inst.ID = region + "/" + inst.ID
				if matchAllLabels(inst.Labels, labels) {
					out = append(out, inst)
				}
			}
		}
		if resp.NextToken == "" {
			break
		}
		nextToken = resp.NextToken
	}
	return out, nil
}

func (p *Provider) DeleteInstance(ctx context.Context, providerInstanceID string) error {
	region, id := splitRegionID(providerInstanceID, p.cfg.Region)
	params := url.Values{
		"Action":       {"TerminateInstances"},
		"InstanceId.1": {id},
	}
	_, err := p.do(ctx, region, params)
	if errors.Is(err, cloudprov.ErrNotFound) {
		return nil
	}
	return err
}

func (p *Provider) ListRegions(ctx context.Context) ([]cloudprov.RegionOption, error) {
	raw, err := p.do(ctx, p.cfg.Region, url.Values{"Action": {"DescribeRegions"}})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Regions []struct {
			Name string `xml:"regionName"`
		} `xml:"regionInfo>item"`
	}
	if err := xml.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	out := make([]cloudprov.RegionOption, 0, len(resp.Regions))
	for _, r := range resp.Regions {
		out = append(out, cloudprov.RegionOption{ID: r.Name, Name: r.Name})
	}
	return out, nil
}

func (p *Provider) ListInstanceTypes(ctx context.Context, region string) ([]cloudprov.InstanceTypeOption, error) {
	if region == "" {
		region = p.cfg.Region
	}
	const maxPages = 50
	out := make([]cloudprov.InstanceTypeOption, 0, 100)
	nextToken := ""
	for page := 0; page < maxPages; page++ {
		params := url.Values{
			"Action":     {"DescribeInstanceTypes"},
			"MaxResults": {"100"},
		}
		if nextToken != "" {
			params.Set("NextToken", nextToken)
		}
		raw, err := p.do(ctx, region, params)
		if err != nil {
			return nil, err
		}
		var resp struct {
			NextToken string `xml:"nextToken"`
			Items     []struct {
				Type   string   `xml:"instanceType"`
				VCPUs  int      `xml:"vCpuInfo>defaultVCpus"`
				MemMiB int      `xml:"memoryInfo>sizeInMiB"`
				Archs  []string `xml:"processorInfo>supportedArchitectures>item"`
			} `xml:"instanceTypeSet>item"`
		}
		if err := xml.Unmarshal(raw, &resp); err != nil {
			return nil, err
		}
		for _, it := range resp.Items {
			arch := "amd64"
			for _, a := range it.Archs {
				if a == "arm64" {
					arch = "arm64"
					break
				}
			}
			out = append(out, cloudprov.InstanceTypeOption{
				ID:       it.Type,
				Name:     it.Type,
				VCPUs:    it.VCPUs,
				MemoryMB: it.MemMiB,
				Arch:     arch,
			})
		}
		if resp.NextToken == "" {
			break
		}
		nextToken = resp.NextToken
	}
	return out, nil
}

type ec2XMLInstance struct {
	InstanceID string `xml:"instanceId"`
	State      string `xml:"instanceState>name"`
	PublicIP   string `xml:"ipAddress"`
	PrivateIP  string `xml:"privateIpAddress"`
	Zone       string `xml:"placement>availabilityZone"`
	LaunchTime string `xml:"launchTime"`
	Tags       []struct {
		Key   string `xml:"key"`
		Value string `xml:"value"`
	} `xml:"tagSet>item"`
}

func (e ec2XMLInstance) toNormalized(region string) cloudprov.Instance {
	labels := make(map[string]string, len(e.Tags))
	var name string
	for _, t := range e.Tags {
		if t.Key == "Name" {
			name = t.Value
		}
		labels[t.Key] = t.Value
	}
	state := "creating"
	switch strings.ToLower(e.State) {
	case "pending":
		state = "creating"
	case "running":
		state = "running"
	case "shutting-down", "stopping":
		state = "stopping"
	case "stopped":
		state = "stopped"
	case "terminated":
		state = "terminated"
	}
	var created time.Time
	if e.LaunchTime != "" {
		created, _ = time.Parse(time.RFC3339, e.LaunchTime)
	}
	return cloudprov.Instance{
		ID:        e.InstanceID,
		Name:      name,
		Region:    region,
		Zone:      e.Zone,
		State:     state,
		PublicIP:  e.PublicIP,
		PrivateIP: e.PrivateIP,
		Labels:    labels,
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

func (p *Provider) endpoint(region string) (string, error) {
	if !validRegion(region) {
		return "", fmt.Errorf("aws: invalid region %q", region)
	}
	return fmt.Sprintf("https://ec2.%s.amazonaws.com/", region), nil
}

func (p *Provider) do(ctx context.Context, region string, params url.Values) ([]byte, error) {
	params.Set("Version", ec2APIVersion)
	bodyStr := params.Encode()
	ep, err := p.endpoint(region)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep, strings.NewReader(bodyStr))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	p.signV4(req, region, []byte(bodyStr))

	resp, err := p.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("aws ec2 %s: %w", params.Get("Action"), err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		msg := string(data)
		switch {
		case strings.Contains(msg, "InvalidInstanceID.NotFound"):
			return nil, cloudprov.ErrNotFound
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || strings.Contains(msg, "AuthFailure") || strings.Contains(msg, "UnauthorizedOperation"):
			return nil, fmt.Errorf("%w (status %d)", cloudprov.ErrInvalidCredentials, resp.StatusCode)
		case resp.StatusCode == http.StatusTooManyRequests || strings.Contains(msg, "RequestLimitExceeded") || strings.Contains(msg, "InstanceLimitExceeded") || strings.Contains(msg, "VcpuLimitExceeded"):
			return nil, fmt.Errorf("%w: aws limit exceeded", cloudprov.ErrQuotaExceeded)
		default:
			return nil, fmt.Errorf("aws ec2 %s: status %d: %s", params.Get("Action"), resp.StatusCode, strings.TrimSpace(msg))
		}
	}
	return data, nil
}

// signV4 signs req using AWS Signature Version 4 (service "ec2").
func (p *Provider) signV4(req *http.Request, region string, payload []byte) {
	now := p.nowFn().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	host := req.URL.Host
	req.Host = host
	req.Header.Set("X-Amz-Date", amzDate)
	if p.creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", p.creds.SessionToken)
	}

	payloadHash := sha256Hex(payload)
	canonicalURI := req.URL.Path
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	signedHeaders := "content-type;host;x-amz-date"
	canonicalHeaders := fmt.Sprintf("content-type:%s\nhost:%s\nx-amz-date:%s\n",
		req.Header.Get("Content-Type"), host, amzDate)
	if p.creds.SessionToken != "" {
		signedHeaders += ";x-amz-security-token"
		canonicalHeaders += "x-amz-security-token:" + p.creds.SessionToken + "\n"
	}
	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		req.URL.RawQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := fmt.Sprintf("%s/%s/ec2/aws4_request", dateStamp, region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256Hex([]byte(canonicalReq)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+p.creds.SecretAccessKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, "ec2")
	kSigning := hmacSHA256(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		p.creds.AccessKeyID, scope, signedHeaders, sig,
	))
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func splitRegionID(combined, fallbackRegion string) (string, string) {
	if r, id, ok := strings.Cut(combined, "/"); ok && r != "" && id != "" {
		return r, id
	}
	return fallbackRegion, combined
}

func matchAllLabels(got, want map[string]string) bool {
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

var _ = strconv.Itoa
