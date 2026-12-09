// Package fake provides an in-memory deterministic cloudprov.Provider for tests.
package fake

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
)

// Provider is a thread-safe in-memory cloud provider for tests.
type Provider struct {
	mu        sync.Mutex
	Caps      cloudprov.Capabilities
	Instances map[string]cloudprov.Instance
	UserData  map[string]string // providerInstanceID -> user_data passed at creation
	CreateErr error
	DeleteErr error
	ValidateErr error
	OnCreate  func(req cloudprov.CreateInstanceRequest, inst cloudprov.Instance)
	seq       atomic.Int64

	Creates atomic.Int64
	Deletes atomic.Int64
}

// New returns an in-memory fake provider with default per-second capabilities.
func New(caps cloudprov.Capabilities) *Provider {
	if caps.BillingUnit == "" {
		caps = cloudprov.Capabilities{
			BillingUnit:        core.BillingSecond,
			MinBillableSeconds: 60,
			SupportsSpot:       true,
			SupportsLabels:     true,
			SupportsUserData:   true,
		}
	}
	return &Provider{
		Caps:      caps,
		Instances: map[string]cloudprov.Instance{},
		UserData:  map[string]string{},
	}
}

// Factory adapts a fixed *Provider instance for cloudprov.Registry.
func (p *Provider) Factory() cloudprov.Factory {
	return func(string, []byte, *http.Client) (cloudprov.Provider, error) {
		return p, nil
	}
}

func (p *Provider) Kind() core.CloudProviderKind    { return core.CloudProviderFake }
func (p *Provider) Capabilities() cloudprov.Capabilities { return p.Caps }

func (p *Provider) Validate(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ValidateErr
}

func (p *Provider) CreateInstance(_ context.Context, req cloudprov.CreateInstanceRequest) (cloudprov.Instance, error) {
	p.mu.Lock()
	if p.CreateErr != nil {
		err := p.CreateErr
		p.mu.Unlock()
		return cloudprov.Instance{}, err
	}
	n := p.seq.Add(1)
	id := fmt.Sprintf("fake-vm-%d", n)
	inst := cloudprov.Instance{
		ID:        id,
		Name:      req.Name,
		Region:    req.Region,
		Zone:      req.Zone,
		State:     "running",
		PublicIP:  fmt.Sprintf("203.0.113.%d", (n%250)+1),
		Labels:    maps.Clone(req.Labels),
		CreatedAt: time.Now().UTC(),
	}
	p.Instances[id] = inst
	p.UserData[id] = req.UserData
	cb := p.OnCreate
	p.mu.Unlock()

	p.Creates.Add(1)
	if cb != nil {
		cb(req, inst)
	}
	return inst, nil
}

func (p *Provider) GetInstance(_ context.Context, id string) (cloudprov.Instance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inst, ok := p.Instances[id]
	if !ok {
		return cloudprov.Instance{}, cloudprov.ErrNotFound
	}
	return inst, nil
}

func (p *Provider) ListInstances(_ context.Context, labels map[string]string) ([]cloudprov.Instance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []cloudprov.Instance{}
	for _, inst := range p.Instances {
		match := true
		for k, v := range labels {
			if inst.Labels[k] != v {
				match = false
				break
			}
		}
		if match {
			out = append(out, inst)
		}
	}
	return out, nil
}

func (p *Provider) DeleteInstance(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.DeleteErr != nil {
		return p.DeleteErr
	}
	delete(p.Instances, id)
	p.Deletes.Add(1)
	return nil
}

func (p *Provider) ListRegions(context.Context) ([]cloudprov.RegionOption, error) {
	return []cloudprov.RegionOption{{ID: "fake-1", Name: "Fake Region 1"}}, nil
}

func (p *Provider) ListInstanceTypes(context.Context, string) ([]cloudprov.InstanceTypeOption, error) {
	return []cloudprov.InstanceTypeOption{{ID: "fake-4c-8g", Name: "Fake 4 vCPU 8 GB", VCPUs: 4, MemoryMB: 8192, Arch: "amd64", HourlyCostCents: 5}}, nil
}

// PlantOrphan inserts an untracked instance directly in the fake cloud to test orphan reconciliation.
func (p *Provider) PlantOrphan(inst cloudprov.Instance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Instances[inst.ID] = inst
}
