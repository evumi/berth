package edge

import (
	"encoding/json"
	"errors"
	"github.com/evumi/berth/internal/core"
	"net/http"
	"net/netip"
)

type GeoLocator interface{ Country(netip.Addr) string }

// CityLocator is what a GeoLocator may also be: it answers city-level lookups. CityEnabled is
// the platform's setting (off by default): without it no city header is set at all, from the
// database or from Cloudflare.
type CityLocator interface {
	CityEnabled() bool
	City(netip.Addr) (core.ClientLocation, bool)
}
type geoPolicy struct {
	defaultNode string
	defaultAuto bool // the platform picked defaultNode (the control node); the admin did not
	countries   map[string][]string
	clientIP    clientPolicy
}
type geoChoice struct {
	regions     []string
	defaultNode string
	// localNode is set only when the default node was auto-picked (the control node): a
	// visitor no rule places already reached this ingress through DNS, so its own replica is
	// nearer than the panel's region. An explicit default node (data residency) keeps winning.
	localNode string
}
type geoChoiceKey struct{}

func decodeGeo(b []byte) (*geoPolicy, error) {
	if len(b) == 0 {
		return nil, nil
	}
	if len(b) > 64<<10 {
		return nil, errors.New("geo profile too large")
	}
	var p core.GeoProfile
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, errors.New("invalid geo profile")
	}
	if err := (core.GeoPlatform{DefaultNode: p.DefaultNode, Rules: p.Rules}).Validate(); err != nil {
		return nil, err
	}
	if err := p.ClientIP.Validate(); err != nil {
		return nil, err
	}
	out := &geoPolicy{defaultNode: p.DefaultNode, defaultAuto: p.DefaultNodeAuto, clientIP: newClientPolicy(p.ClientIP), countries: map[string][]string{}}
	for _, r := range p.Rules {
		out.countries[r.Country] = r.Regions
	}
	return out, nil
}
func (s *Server) geoChoice(r *http.Request, p *geoPolicy) *geoChoice {
	out := &geoChoice{defaultNode: p.defaultNode}
	if p.defaultAuto {
		out.localNode = s.cfg.NodeID
	}
	if addr, _ := resolveAddr(r, &p.clientIP); addr.IsValid() && s.cfg.Geo != nil {
		out.regions = p.countries[s.cfg.Geo.Country(addr)]
	}
	return out
}
