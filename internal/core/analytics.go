package core

import "time"

// Service analytics (Evumi). Providers are the Evumi instances an org can use, connections are
// OAuth grants from one provider, bindings tie a production environment of a service to a site.
// Secrets are stored sealed; the store never sees plaintext.

const (
	AnalyticsManaged  = "managed"
	AnalyticsExternal = "external"

	AnalyticsProviderActive       = "active"
	AnalyticsProviderUnverified   = "unverified"
	AnalyticsProviderDeregistered = "deregistered"
	AnalyticsProviderUnreachable  = "unreachable"

	AnalyticsConnectionActive  = "active"
	AnalyticsConnectionReauth  = "reauth_required"
	AnalyticsConnectionRevoked = "revoked"

	AnalyticsCollectionOff  = "off"
	AnalyticsCollectionSelf = "self"
	AnalyticsCollectionHost = "host"
)

// AnalyticsProvider is an Evumi instance. Managed providers come from enrollment and point at
// one of the org's own services; external ones are added by URL.
type AnalyticsProvider struct {
	ID                 string    `json:"id"`
	OrgID              string    `json:"org_id"`
	Kind               string    `json:"kind"`
	AppURL             string    `json:"app_url"`
	InstanceID         string    `json:"instance_id"`
	Name               string    `json:"name"`
	ProjectID          string    `json:"project_id,omitempty"`
	ServiceID          string    `json:"service_id,omitempty"`
	ClientID           string    `json:"client_id"`
	ClientAuth         string    `json:"client_auth"`
	ClientSecretCipher []byte    `json:"-"`
	ClientSecretNonce  []byte    `json:"-"`
	MetadataJSON       string    `json:"-"`
	Status             string    `json:"status"`
	EnrolledAt         time.Time `json:"enrolled_at"`
	LastSeenAt         time.Time `json:"last_seen_at"`
}

// AnalyticsConnection is an authorization of one team of a provider, with its sealed tokens.
type AnalyticsConnection struct {
	ID              string    `json:"id"`
	OrgID           string    `json:"org_id"`
	ProviderID      string    `json:"provider_id"`
	GrantID         string    `json:"grant_id"`
	TeamID          string    `json:"team_id"`
	TeamName        string    `json:"team_name"`
	Scopes          string    `json:"scopes"`
	SiteCacheJSON   string    `json:"-"`
	RefreshCipher   []byte    `json:"-"`
	RefreshNonce    []byte    `json:"-"`
	AccessCipher    []byte    `json:"-"`
	AccessNonce     []byte    `json:"-"`
	AccessExpiresAt time.Time `json:"-"`
	Status          string    `json:"status"`
	ProblemCode     string    `json:"problem_code,omitempty"`
	GrantedBy       string    `json:"granted_by"`
	CreatedAt       time.Time `json:"created_at"`
	RefreshedAt     time.Time `json:"refreshed_at"`
}

// AnalyticsBinding connects a production environment of a service to a site of a connection.
// It follows the service, not the deployment, so deploys and rollbacks leave it alone.
type AnalyticsBinding struct {
	ID                string    `json:"id"`
	OrgID             string    `json:"org_id"`
	ServiceID         string    `json:"service_id"`
	EnvironmentID     string    `json:"environment_id"`
	ConnectionID      string    `json:"connection_id,omitempty"`
	SiteID            string    `json:"site_id,omitempty"`
	SiteDomain        string    `json:"site_domain,omitempty"`
	SiteTimezone      string    `json:"site_timezone,omitempty"` // IANA zone of a site Berth creates
	CollectionMode    string    `json:"collection_mode"`
	CollectionState   string    `json:"collection_state"`
	CollectionProblem string    `json:"collection_problem,omitempty"`
	CreatedBy         string    `json:"created_by"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// AnalyticsDiscovery is the last detection for a service's production environment. Candidates
// hold only verified Evumi origins, never the page they were found in.
type AnalyticsDiscovery struct {
	OrgID          string    `json:"org_id"`
	ServiceID      string    `json:"service_id"`
	EnvironmentID  string    `json:"environment_id"`
	CandidatesJSON string    `json:"-"`
	CheckedAt      time.Time `json:"checked_at"`
	ProblemCode    string    `json:"problem_code,omitempty"`
}

// AnalyticsAuthTx is an in-flight authorization. It is a system-table row: the callback only
// carries the state, so the lookup happens before any org is known.
type AnalyticsAuthTx struct {
	StateHash     []byte    `json:"-"`
	OrgID         string    `json:"org_id"`
	UserID        string    `json:"user_id"`
	ServiceID     string    `json:"service_id"`
	EnvironmentID string    `json:"environment_id"`
	ProviderID    string    `json:"provider_id"`
	PKCECipher    []byte    `json:"-"`
	PKCENonce     []byte    `json:"-"`
	Scopes        string    `json:"scopes"`
	DataDomain    string    `json:"data_domain"`
	Timezone      string    `json:"timezone,omitempty"`
	ReturnTo      string    `json:"return_to"`
	ExpiresAt     time.Time `json:"expires_at"`
	ConsumedAt    time.Time `json:"consumed_at"`
}

// AnalyticsProfile is what the edge injects into a production host's pages: the collection
// script of the bound Evumi site and the endpoint its events go to.
type AnalyticsProfile struct {
	ScriptURL  string `json:"script_url"`
	DataDomain string `json:"data_domain"`
	DataAPI    string `json:"data_api"`
	Version    string `json:"version"`
}
