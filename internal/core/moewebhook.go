package core

import "time"

// ScriptWebhook is prebound to a single service/environment. Its signing key is
// encrypted by panel/secrets; APIs never serialize the ciphertext or key.
type ScriptWebhook struct {
	ID            string    `json:"id"`
	ProjectID     string    `json:"project_id"`
	ServiceID     string    `json:"service_id"`
	EnvironmentID string    `json:"environment_id"`
	CreatedAt     time.Time `json:"created_at"`
	SecretCipher  []byte    `json:"-"`
	SecretNonce   []byte    `json:"-"`
}
