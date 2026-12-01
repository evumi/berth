package api

import (
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/panel/store"
)

const (
	chatPairingTTL      = 10 * time.Minute
	chatPairingAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

func validChatProvider(p string) bool {
	return p == "telegram" || p == "slack" || p == "feishu"
}

func generateChatPairingCode() (string, []byte, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", nil, err
	}
	var sb strings.Builder
	sb.WriteString("BERTH-")
	for _, b := range buf {
		sb.WriteByte(chatPairingAlphabet[int(b)%len(chatPairingAlphabet)])
	}
	code := sb.String()
	sum := sha256.Sum256([]byte(code))
	return code, sum[:], nil
}

func hashChatPairingCode(code string) []byte {
	norm := strings.ToUpper(strings.TrimSpace(code))
	sum := sha256.Sum256([]byte(norm))
	return sum[:]
}

func (s *server) listChatIdentities(w http.ResponseWriter, r *http.Request) {
	u := s.user(r)
	ids, err := s.d.Store.System().ChatIdentitiesForUser(r.Context(), u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(ids))
}

func (s *server) beginChatIdentityPairing(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider string `json:"provider"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if !validChatProvider(provider) {
		s.writeError(w, r, invalid("provider", "provider must be telegram, slack or feishu"))
		return
	}
	u := s.user(r)
	now := s.now()
	if ok, wait := s.chatPairBegins.allow(u.ID, now); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many pairing codes requested; try again in a moment"))
		return
	}
	code, hash, err := generateChatPairingCode()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	exp := now.Add(chatPairingTTL)
	if err := s.d.Store.System().CreateChatIdentityPairing(r.Context(), &store.ChatIdentityPairing{
		CodeHash:  hash,
		UserID:    u.ID,
		Provider:  provider,
		ExpiresAt: exp,
		CreatedAt: now,
	}); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"provider":   provider,
		"code":       code,
		"expires_at": exp,
	})
}

func (s *server) deleteChatIdentity(w http.ResponseWriter, r *http.Request) {
	u := s.user(r)
	id := chi.URLParam(r, "identity")
	if err := s.d.Store.System().DeleteChatIdentity(r.Context(), u.ID, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	noContent(w)
}
