package store

import (
	"context"
	"time"
)

// ChatIdentity binds a verified external chat account (Telegram, Slack, Feishu) to one Berth user.
// Never guessed from email or display name; created only via explicit short-lived pairing codes.
type ChatIdentity struct {
	ID             string    `json:"id"`
	UserID         string    `json:"user_id"`
	Provider       string    `json:"provider"` // telegram | slack | feishu
	WorkspaceID    string    `json:"workspace_id,omitempty"`
	ExternalUserID string    `json:"external_user_id"`
	DisplayName    string    `json:"display_name,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// ChatIdentityPairing is a short-lived pairing code hash created by a signed-in Berth user.
type ChatIdentityPairing struct {
	CodeHash  []byte
	UserID    string
	Provider  string
	ExpiresAt time.Time
	CreatedAt time.Time
}

// ChatIdentitySystemStore manages user-level chat identity links and short-lived pairing codes.
type ChatIdentitySystemStore interface {
	CreateChatIdentityPairing(ctx context.Context, p *ChatIdentityPairing) error
	// ConsumeChatIdentityPairing consumes an unexpired pairing code matching provider in one step.
	ConsumeChatIdentityPairing(ctx context.Context, codeHash []byte, provider string, now time.Time) (*ChatIdentityPairing, error)
	// PutChatIdentity links (provider, workspace_id, external_user_id) to id.UserID.
	PutChatIdentity(ctx context.Context, id *ChatIdentity) error
	ChatIdentitiesForUser(ctx context.Context, userID string) ([]ChatIdentity, error)
	ChatIdentityByExternal(ctx context.Context, provider, workspaceID, externalUserID string) (*ChatIdentity, error)
	DeleteChatIdentity(ctx context.Context, userID, id string) error
}
