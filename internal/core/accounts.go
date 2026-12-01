package core

import "time"

// Invitation belongs to one org; token hashes are never part of an API response.
type Invitation struct {
	ID            string         `json:"id"`
	OrgID         string         `json:"org_id"`
	Email         string         `json:"email"`
	Role          Role           `json:"role"`
	AccessScope   AccessScope    `json:"access_scope"`
	ProjectGrants []ProjectGrant `json:"project_grants,omitempty"`
	TokenHash     []byte         `json:"-"`
	Status        string         `json:"status"`
	CreatedAt     time.Time      `json:"created_at"`
	ExpiresAt     time.Time      `json:"expires_at"`
}
