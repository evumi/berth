// Package builtin wires all built-in cloudprov.Provider drivers into a cloudprov.Registry.
// Adding a new cloud only requires implementing cloudprov.Provider and registering it here.
package builtin

import (
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
	"github.com/evumi/berth/internal/panel/cloudprov/aws"
	"github.com/evumi/berth/internal/panel/cloudprov/gcp"
	"github.com/evumi/berth/internal/panel/cloudprov/hetzner"
	"github.com/evumi/berth/internal/panel/cloudprov/oci"
	"github.com/evumi/berth/internal/panel/cloudprov/vultr"
)

// NewRegistry returns a cloudprov.Registry preloaded with all built-in drivers.
func NewRegistry() *cloudprov.Registry {
	reg := cloudprov.NewRegistry()
	reg.Register(core.CloudProviderGCP, gcp.New)
	reg.Register(core.CloudProviderVultr, vultr.New)
	reg.Register(core.CloudProviderAWS, aws.New)
	reg.Register(core.CloudProviderHetzner, hetzner.New)
	reg.Register(core.CloudProviderOCI, oci.New)
	return reg
}
