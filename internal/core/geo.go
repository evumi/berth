package core

import (
	"encoding/json"
	"fmt"
	"regexp"
)

const GeoDatabaseVersion = "dbip-country-lite-2026-11"
const GeoDatabaseURL = "https://download.db-ip.com/free/" + GeoDatabaseVersion + ".mmdb.gz"
const GeoDatabaseSHA256 = "75fe430010f6d38a8c4331c202bf0df6ce3221a6e6d823b9e5a6d951e4cf9758"

// GeoCityDatabasePrefix names db-ip's City Lite dataset (monthly, dbip-city-lite-YYYY-MM). It
// has no pinned checksum: the agent checks it by structure and recency like later country months.
const GeoCityDatabasePrefix = "dbip-city-lite-"

type GeoRule struct {
	Country string   `json:"country"`
	Regions []string `json:"regions"`
}
type GeoPlatform struct {
	Revision    string `json:"revision"` // server-owned activation generation
	Enabled     bool   `json:"enabled"`
	DefaultNode string `json:"default_node"`
	// DefaultNodeAuto (server-owned): DefaultNode is the control node the platform picked
	// because the admin left it empty, not an admin's choice. Settings saved before the field
	// existed read false, so an upgrade changes no routing.
	DefaultNodeAuto bool      `json:"default_node_auto"`
	Rules           []GeoRule `json:"rules"`
	// City turns on the city-level client location headers (X-Berth-Client-City, -Region,
	// -Latitude, -Longitude). Ingress nodes then load db-ip City Lite (about 130 MB) in addition
	// to the country database, which keeps answering the country. Off by default; independent of
	// Enabled (geographic routing).
	City bool `json:"city"`
}

// ClientLocation is the city-level answer for one visitor address (db-ip City Lite, or
// Cloudflare's visitor location headers). Zero fields are unknown.
type ClientLocation struct {
	City, Region string
	Lat, Lon     float64
	HasCoords    bool
}
type ServiceGeoRouting struct {
	Production bool `json:"production"`
	Previews   bool `json:"previews"`
}
type GeoProfile struct {
	DefaultNode string `json:"default_node"`
	// DefaultNodeAuto: the default node was picked automatically, so a replica on the
	// receiving ingress is preferred before it. An admin's explicit default node keeps winning.
	DefaultNodeAuto bool        `json:"default_node_auto,omitempty"`
	Rules           []GeoRule   `json:"rules"`
	ClientIP        WAFClientIP `json:"client_ip"`
}
type GeoStatus struct {
	Revision string `json:"revision"`
	State    string `json:"state"`
	Version  string `json:"version"`
	Error    string `json:"error,omitempty"`
	Bytes    int64  `json:"bytes"`
	// Database is the monthly release of the country database the node serves
	// ("dbip-country-lite-2026-12"). The city setting never replaces it; only a node that has
	// city headers on and routing off reports the City Lite release here (it loads no country
	// database then). City says City Lite is loaded; CityDatabase and CityBytes describe it
	// beside the country database. Older agents omit these.
	Database     string `json:"database,omitempty"`
	City         bool   `json:"city,omitempty"`
	CityDatabase string `json:"city_database,omitempty"`
	CityBytes    int64  `json:"city_bytes,omitempty"`
}

var regionPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
var countryPattern = regexp.MustCompile(`^[A-Z]{2}$`)

func ValidRegion(s string) bool { return s == "" || regionPattern.MatchString(s) }
func (p GeoPlatform) Validate() error {
	data, _ := json.Marshal(p.Rules)
	if len(data) > 48<<10 {
		return fmt.Errorf("geo rules size: %w", ErrInvalid)
	}
	if len(p.Rules) > 250 || len(p.DefaultNode) > 128 {
		return fmt.Errorf("geo settings: %w", ErrInvalid)
	}
	seen := map[string]bool{}
	for _, r := range p.Rules {
		if !countryPattern.MatchString(r.Country) || r.Country == "ZZ" || r.Country == "XX" || seen[r.Country] || len(r.Regions) == 0 || len(r.Regions) > 16 {
			return fmt.Errorf("geo country rule: %w", ErrInvalid)
		}
		seen[r.Country] = true
		regions := map[string]bool{}
		for _, v := range r.Regions {
			if v == "" || !ValidRegion(v) || regions[v] {
				return fmt.Errorf("geo region: %w", ErrInvalid)
			}
			regions[v] = true
		}
	}
	return nil
}
