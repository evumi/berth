package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/releasepolicy"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	chatWebhookBodyLimit = 256 << 10
	chatReplayWindow     = 5 * time.Minute
	chatReplayMaxEntries = 10_000
)

var pairCodeRe = regexp.MustCompile(`(?i)\bBERTH-[A-Z0-9]{8}\b`)

// chatReplayCache deduplicates signed webhook deliveries within chatReplayWindow.
type chatReplayCache struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

// seen records key until now+chatReplayWindow and returns true if key was already seen and
// has not yet expired.
func (c *chatReplayCache) seen(key string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]time.Time)
	}
	if exp, ok := c.entries[key]; ok && now.Before(exp) {
		return true
	}
	if len(c.entries) >= chatReplayMaxEntries {
		for k, exp := range c.entries {
			if !now.Before(exp) {
				delete(c.entries, k)
			}
		}
		for len(c.entries) >= chatReplayMaxEntries {
			var oldestK string
			var oldestExp time.Time
			for k, exp := range c.entries {
				if oldestK == "" || exp.Before(oldestExp) {
					oldestK, oldestExp = k, exp
				}
			}
			delete(c.entries, oldestK)
		}
	}
	c.entries[key] = now.Add(chatReplayWindow)
	return false
}

func (s *server) slackResponseHTTP() *http.Client {
	s.chatSlackOnce.Do(func() {
		if s.chatSlackHTTP == nil {
			s.chatSlackHTTP = outbound.Client(outbound.Options{
				Timeout:     5 * time.Second,
				NoRedirects: true,
			})
		}
	})
	return s.chatSlackHTTP
}

func validSlackResponseURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "https") &&
		strings.EqualFold(u.Host, "hooks.slack.com") &&
		strings.HasPrefix(u.Path, "/") &&
		len(u.Path) > 1
}

func (s *server) postSlackResponseAsync(responseURL string, payload map[string]any) {
	if !validSlackResponseURL(responseURL) {
		s.log.Warn("ignoring invalid slack response_url")
		return
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	client := s.slackResponseHTTP()
	s.chatSlackWG.Add(1)
	go func() {
		defer s.chatSlackWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, responseURL, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			s.log.Warn("slack response_url post failed", "err", err)
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
}

// notifyInteraction handles signed interactive approval callbacks and identity pairing messages
// from Telegram, Slack, and Feishu: POST /api/v1/notify-interactions/{provider}/{org}/{channel}.
func (s *server) notifyInteraction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.d.P2.Notify == nil {
		s.writeError(w, r, unavailable("notifications"))
		return
	}
	provider := strings.ToLower(chi.URLParam(r, "provider"))
	if !validChatProvider(provider) {
		s.writeError(w, r, forbidden("unauthorized webhook request"))
		return
	}
	orgID := chi.URLParam(r, "org")
	channelID := chi.URLParam(r, "channel")
	ch, sec, err := s.d.P2.Notify.OpenChannelAuth(ctx, orgID, channelID, provider)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			// Uniform 403 prevents unauthenticated channel-ID / provider enumeration.
			s.writeError(w, r, forbidden("unauthorized webhook request"))
			return
		}
		s.writeError(w, r, err)
		return
	}
	if sec.SigningSecret == "" {
		s.writeError(w, r, forbidden("unauthorized webhook request"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, chatWebhookBodyLimit)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	switch provider {
	case "telegram":
		s.handleTelegramInteraction(w, r, orgID, ch, sec, raw)
	case "slack":
		s.handleSlackInteraction(w, r, orgID, ch, sec, raw)
	case "feishu":
		s.handleFeishuInteraction(w, r, orgID, ch, sec, raw)
	}
}

func (s *server) redeemChatPairing(ctx context.Context, channelID, provider, workspaceID, externalUserID, displayName, text string) (bool, string) {
	code := pairCodeRe.FindString(text)
	if code == "" {
		return false, ""
	}
	extID := strings.TrimSpace(externalUserID)
	if extID == "" {
		return true, "Could not determine your chat user identity; please try again."
	}
	now := s.now()
	if ok, _ := s.chatPairChan.allow(provider+":"+channelID, now); !ok {
		return true, "Too many pairing attempts on this channel; please wait a moment and try again."
	}
	if ok, _ := s.chatPairUser.allow(provider+":"+workspaceID+":"+extID, now); !ok {
		return true, "Too many pairing attempts; please wait a moment and try again."
	}
	p, err := s.d.Store.System().ConsumeChatIdentityPairing(ctx, hashChatPairingCode(code), provider, now)
	if err != nil {
		return true, "That pairing code is invalid or expired. Generate a new code in Berth Account Settings."
	}
	ci := &store.ChatIdentity{
		UserID:         p.UserID,
		Provider:       provider,
		WorkspaceID:    workspaceID,
		ExternalUserID: extID,
		DisplayName:    strings.TrimSpace(displayName),
		CreatedAt:      now,
	}
	if err := s.d.Store.System().PutChatIdentity(ctx, ci); err != nil {
		return true, "Could not save linked account; please try again."
	}
	return true, "Your " + provider + " account is now linked to Berth."
}

type chatApprovalResult struct {
	OK           bool
	Unbound      bool
	StillPending bool // true when partial approval recorded and remaining approvers must still act
	Approved     int
	Required     int
	Summary      string
}

func (s *server) chatCardContext(ctx context.Context, orgID, deploymentID string) (lang, link string) {
	lang = "en"
	if l, err := s.d.Store.Org(orgID).NotifyLanguage(ctx); err == nil && l != "" {
		lang = l
	}
	if s.d.P2.Notify != nil {
		link = s.d.P2.Notify.ApprovalLink(orgID, deploymentID)
	}
	return lang, link
}

// runChatApproval resolves externalUserID -> Berth user -> org/project effective role, enforces
// channel project scope, and runs the exact same authorization & CAS approval path as HTTP.
func (s *server) runChatApproval(ctx context.Context, orgID string, ch *store.NotificationChannel, provider, workspaceID, externalUserID, deploymentID, action string) chatApprovalResult {
	extID := strings.TrimSpace(externalUserID)
	if extID == "" {
		return chatApprovalResult{Unbound: true, Summary: "Your chat account is not linked to Berth. Open Berth Account Settings -> Linked Chat Accounts to pair your account first."}
	}
	ci, err := s.d.Store.System().ChatIdentityByExternal(ctx, provider, workspaceID, extID)
	if errors.Is(err, core.ErrNotFound) {
		return chatApprovalResult{Unbound: true, Summary: "Your chat account is not linked to Berth. Open Berth Account Settings -> Linked Chat Accounts to pair your account first."}
	}
	if err != nil {
		return chatApprovalResult{Summary: "Could not verify your account right now."}
	}
	u, err := s.d.Store.System().UserByID(ctx, ci.UserID)
	if err != nil {
		return chatApprovalResult{Summary: "Could not load your Berth account."}
	}
	os := s.d.Store.Org(orgID)
	d, err := os.Deployment(ctx, deploymentID)
	if err != nil {
		return chatApprovalResult{Summary: "This deployment was not found."}
	}
	svc, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		return chatApprovalResult{Summary: "This deployment was not found."}
	}
	if ch != nil && len(ch.ProjectIDs) > 0 && !slices.Contains(ch.ProjectIDs, svc.ProjectID) {
		return chatApprovalResult{Summary: "This channel is not authorized for that project."}
	}
	_, effRole, err := s.effectiveProjectRoleForUser(ctx, orgID, svc.ProjectID, u.ID)
	if errors.Is(err, core.ErrNotFound) || effRole == "" {
		return chatApprovalResult{Summary: "You do not have access to this project."}
	}
	if err != nil {
		return chatApprovalResult{Summary: "Could not verify your permissions right now."}
	}
	p, err := releasepolicy.Effective(ctx, os, svc.ProjectID)
	if err != nil {
		return chatApprovalResult{Summary: "Could not load the release policy."}
	}
	decision := core.ApprovalApproved
	if action == "reject" {
		decision = core.ApprovalRejected
	}
	outcome, err := s.applyApprovalDecision(ctx, os, u, effRole, d, svc, p, decision, "", provider)
	if err != nil {
		if ae, ok := errors.AsType[*Error](err); ok {
			return chatApprovalResult{Summary: ae.Message}
		}
		return chatApprovalResult{Summary: "Could not record your decision."}
	}
	return chatApprovalResult{
		OK:           true,
		StillPending: outcome.StillPending,
		Approved:     outcome.Approved,
		Required:     outcome.Required,
		Summary:      outcome.Summary,
	}
}

// ---------- Telegram ----------

func verifyTelegramSecret(headerVal, secret string) bool {
	if headerVal == "" || secret == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(headerVal), []byte(secret)) == 1
}

func (s *server) handleTelegramInteraction(w http.ResponseWriter, r *http.Request, orgID string, ch *store.NotificationChannel, sec notify.ChannelAuth, raw []byte) {
	if !verifyTelegramSecret(r.Header.Get("X-Telegram-Bot-Api-Secret-Token"), sec.SigningSecret) {
		s.writeError(w, r, forbidden("unauthorized webhook request"))
		return
	}
	var upd struct {
		UpdateID int64 `json:"update_id"`
		Message  *struct {
			Text string `json:"text"`
			Chat struct {
				ID int64 `json:"id"`
			} `json:"chat"`
			From struct {
				ID        int64  `json:"id"`
				Username  string `json:"username"`
				FirstName string `json:"first_name"`
			} `json:"from"`
		} `json:"message"`
		CallbackQuery *struct {
			ID   string `json:"id"`
			Data string `json:"data"`
			From struct {
				ID        int64  `json:"id"`
				Username  string `json:"username"`
				FirstName string `json:"first_name"`
			} `json:"from"`
			Message *struct {
				MessageID int64  `json:"message_id"`
				Text      string `json:"text"`
				Chat      struct {
					ID int64 `json:"id"`
				} `json:"chat"`
			} `json:"message"`
		} `json:"callback_query"`
	}
	if err := json.Unmarshal(raw, &upd); err != nil {
		s.writeError(w, r, invalid("", "malformed telegram update"))
		return
	}
	now := s.now()
	if upd.UpdateID != 0 {
		if s.chatReplay.seen("telegram:"+ch.ID+":upd:"+strconv.FormatInt(upd.UpdateID, 10), now) {
			s.writeError(w, r, forbidden("unauthorized webhook request"))
			return
		}
	}
	if upd.CallbackQuery != nil && upd.CallbackQuery.ID != "" {
		if s.chatReplay.seen("telegram:"+ch.ID+":cbq:"+upd.CallbackQuery.ID, now) {
			s.writeError(w, r, forbidden("unauthorized webhook request"))
			return
		}
	}
	ctx := r.Context()
	if upd.Message != nil && upd.Message.From.ID != 0 {
		disp := upd.Message.From.Username
		if disp == "" {
			disp = upd.Message.From.FirstName
		}
		if matched, reply := s.redeemChatPairing(ctx, ch.ID, "telegram", "", strconv.FormatInt(upd.Message.From.ID, 10), disp, upd.Message.Text); matched {
			_ = s.d.P2.Notify.SendTelegramReply(ctx, sec.BotToken, strconv.FormatInt(upd.Message.Chat.ID, 10), reply)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": reply})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if upd.CallbackQuery == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	cq := upd.CallbackQuery
	// When the channel targets a numeric Telegram chat ID, reject callbacks originating from a different chat.
	target := strings.TrimSpace(ch.Target)
	if _, err := strconv.ParseInt(target, 10, 64); err == nil {
		if cq.Message == nil || strconv.FormatInt(cq.Message.Chat.ID, 10) != target {
			msg := "This chat is not authorized for this channel."
			_ = s.d.P2.Notify.AnswerTelegramCallback(ctx, sec.BotToken, cq.ID, msg)
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": msg})
			return
		}
	}
	parts := strings.Split(cq.Data, ":")
	if len(parts) != 3 || parts[0] != "berth" || (parts[1] != "approve" && parts[1] != "reject") || parts[2] == "" {
		_ = s.d.P2.Notify.AnswerTelegramCallback(ctx, sec.BotToken, cq.ID, "Unknown action.")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	action, depID := parts[1], parts[2]
	res := s.runChatApproval(ctx, orgID, ch, "telegram", "", strconv.FormatInt(cq.From.ID, 10), depID, action)
	_ = s.d.P2.Notify.AnswerTelegramCallback(ctx, sec.BotToken, cq.ID, res.Summary)
	if res.OK {
		chatID := ch.Target
		var msgID int64
		origText := ""
		if cq.Message != nil {
			if cq.Message.Chat.ID != 0 {
				chatID = strconv.FormatInt(cq.Message.Chat.ID, 10)
			}
			msgID = cq.Message.MessageID
			origText = cq.Message.Text
		}
		if msgID == 0 {
			if stored, err := s.d.Store.Org(orgID).NotificationMessage(ctx, ch.ID, "approval:"+depID); err == nil {
				chatID, msgID = stored.ChatID, stored.MessageID
			}
		}
		if msgID > 0 {
			updated := res.Summary
			if origText != "" {
				updated = origText + "\n\n" + res.Summary
			}
			var markup map[string]any
			if res.StillPending {
				lang, link := s.chatCardContext(ctx, orgID, depID)
				markup = notify.TelegramApprovalMarkup(lang, depID, link)
			}
			_ = s.d.P2.Notify.EditTelegramMessage(ctx, sec.BotToken, chatID, msgID, updated, markup)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": res.OK, "message": res.Summary, "still_pending": res.StillPending})
}

// ---------- Slack ----------

func verifySlackSignature(tsHeader, sigHeader, secret string, raw []byte, now time.Time) bool {
	if tsHeader == "" || sigHeader == "" || secret == "" {
		return false
	}
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return false
	}
	diff := now.Sub(time.Unix(ts, 0))
	if diff < -chatReplayWindow || diff > chatReplayWindow {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + tsHeader + ":"))
	mac.Write(raw)
	expected := "v0=" + hex.EncodeToString(mac.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(sigHeader), []byte(expected)) == 1
}

func (s *server) handleSlackInteraction(w http.ResponseWriter, r *http.Request, orgID string, ch *store.NotificationChannel, sec notify.ChannelAuth, raw []byte) {
	tsHeader := r.Header.Get("X-Slack-Request-Timestamp")
	sigHeader := r.Header.Get("X-Slack-Signature")
	now := s.now()
	if !verifySlackSignature(tsHeader, sigHeader, sec.SigningSecret, raw, now) {
		s.writeError(w, r, forbidden("unauthorized webhook request"))
		return
	}
	if s.chatReplay.seen("slack:"+ch.ID+":"+tsHeader+":"+sigHeader, now) {
		s.writeError(w, r, forbidden("unauthorized webhook request"))
		return
	}
	ctx := r.Context()
	// Slack interactive payloads arrive as application/x-www-form-urlencoded (payload=<json>)
	// or slash commands (user_id=...&team_id=...&text=...), or Events API JSON.
	var payloadBytes []byte
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/x-www-form-urlencoded") {
		vals, err := url.ParseQuery(string(raw))
		if err != nil {
			s.writeError(w, r, invalid("", "malformed slack form body"))
			return
		}
		if p := vals.Get("payload"); p != "" {
			payloadBytes = []byte(p)
		} else if uid := vals.Get("user_id"); uid != "" {
			if matched, reply := s.redeemChatPairing(ctx, ch.ID, "slack", vals.Get("team_id"), uid, vals.Get("user_name"), vals.Get("text")); matched {
				writeJSON(w, http.StatusOK, map[string]any{"response_type": "ephemeral", "text": reply})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"response_type": "ephemeral", "text": "Send your BERTH-XXXXXXXX pairing code to link your Slack account."})
			return
		}
	} else {
		payloadBytes = raw
	}
	var payload struct {
		Type        string `json:"type"`
		Challenge   string `json:"challenge"`
		TeamID      string `json:"team_id"`
		ResponseURL string `json:"response_url"`
		Team        struct {
			ID string `json:"id"`
		} `json:"team"`
		User struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			Name     string `json:"name"`
		} `json:"user"`
		Text  string `json:"text"`
		Event *struct {
			Type string `json:"type"`
			User string `json:"user"`
			Text string `json:"text"`
		} `json:"event"`
		Actions []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"actions"`
		Message struct {
			Text string `json:"text"`
		} `json:"message"`
	}
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		s.writeError(w, r, invalid("", "malformed slack payload"))
		return
	}
	// Slack Events API handshake.
	if payload.Type == "url_verification" {
		writeJSON(w, http.StatusOK, map[string]string{"challenge": payload.Challenge})
		return
	}
	teamID := payload.Team.ID
	if teamID == "" {
		teamID = payload.TeamID
	}
	// Slack Events API DM pairing (event_callback with event.user + event.text).
	if payload.Type == "event_callback" && payload.Event != nil {
		if payload.Event.User != "" && payload.Event.Text != "" {
			if matched, reply := s.redeemChatPairing(ctx, ch.ID, "slack", teamID, payload.Event.User, "", payload.Event.Text); matched {
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": reply})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if payload.Text != "" && payload.User.ID != "" {
		disp := payload.User.Name
		if disp == "" {
			disp = payload.User.Username
		}
		if matched, reply := s.redeemChatPairing(ctx, ch.ID, "slack", teamID, payload.User.ID, disp, payload.Text); matched {
			writeJSON(w, http.StatusOK, map[string]any{"response_type": "ephemeral", "text": reply})
			return
		}
	}
	if len(payload.Actions) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	act := payload.Actions[0]
	var action string
	switch act.ActionID {
	case "berth_approve":
		action = "approve"
	case "berth_reject":
		action = "reject"
	default:
		reply := map[string]any{"response_type": "ephemeral", "replace_original": false, "text": "Unknown action."}
		if payload.ResponseURL != "" {
			s.postSlackResponseAsync(payload.ResponseURL, reply)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
		writeJSON(w, http.StatusOK, reply)
		return
	}
	res := s.runChatApproval(ctx, orgID, ch, "slack", teamID, payload.User.ID, act.Value, action)
	var reply map[string]any
	if !res.OK {
		reply = map[string]any{
			"response_type":    "ephemeral",
			"replace_original": false,
			"text":             res.Summary,
		}
	} else {
		summaryText := res.Summary
		if payload.Message.Text != "" {
			summaryText = payload.Message.Text + "\n\n" + res.Summary
		}
		blocks := []map[string]any{
			{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": summaryText}},
		}
		if res.StillPending {
			lang, link := s.chatCardContext(ctx, orgID, act.Value)
			blocks = append(blocks, notify.SlackApprovalActionsBlock(lang, act.Value, link))
		}
		reply = map[string]any{
			"replace_original": true,
			"text":             summaryText,
			"blocks":           blocks,
		}
	}
	// Slack block_actions applies updates sent to response_url and expects an immediate 200 OK.
	if payload.ResponseURL != "" {
		s.postSlackResponseAsync(payload.ResponseURL, reply)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	writeJSON(w, http.StatusOK, reply)
}

// ---------- Feishu ----------

// verifyFeishuSignature checks Feishu Card Callback signature:
// X-Lark-Request-Timestamp within ±5m, non-empty X-Lark-Request-Nonce, and
// X-Lark-Signature == hex(sha256(ts + nonce + secret + rawBody)).
func verifyFeishuSignature(tsHeader, nonceHeader, sigHeader, secret string, raw []byte, now time.Time) bool {
	if tsHeader == "" || nonceHeader == "" || sigHeader == "" || secret == "" {
		return false
	}
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return false
	}
	diff := now.Sub(time.Unix(ts, 0))
	if diff < -chatReplayWindow || diff > chatReplayWindow {
		return false
	}
	h := sha256.New()
	h.Write([]byte(tsHeader))
	h.Write([]byte(nonceHeader))
	h.Write([]byte(secret))
	h.Write(raw)
	expected := hex.EncodeToString(h.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(strings.ToLower(sigHeader)), []byte(expected)) == 1
}

func (s *server) handleFeishuInteraction(w http.ResponseWriter, r *http.Request, orgID string, ch *store.NotificationChannel, sec notify.ChannelAuth, raw []byte) {
	tsHeader := r.Header.Get("X-Lark-Request-Timestamp")
	nonceHeader := r.Header.Get("X-Lark-Request-Nonce")
	sigHeader := r.Header.Get("X-Lark-Signature")
	now := s.now()
	if !verifyFeishuSignature(tsHeader, nonceHeader, sigHeader, sec.SigningSecret, raw, now) {
		s.writeError(w, r, forbidden("unauthorized webhook request"))
		return
	}
	if s.chatReplay.seen("feishu:"+ch.ID+":"+tsHeader+":"+nonceHeader+":"+strings.ToLower(sigHeader), now) {
		s.writeError(w, r, forbidden("unauthorized webhook request"))
		return
	}
	var body struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		TenantKey string `json:"tenant_key"`
		OpenID    string `json:"open_id"`
		Operator  struct {
			OpenID    string `json:"open_id"`
			TenantKey string `json:"tenant_key"`
		} `json:"operator"`
		Action struct {
			Value map[string]string `json:"value"`
		} `json:"action"`
		Event struct {
			Operator struct {
				OpenID string `json:"open_id"`
			} `json:"operator"`
			Sender struct {
				SenderID struct {
					OpenID  string `json:"open_id"`
					UnionID string `json:"union_id"`
					UserID  string `json:"user_id"`
				} `json:"sender_id"`
				TenantKey string `json:"tenant_key"`
			} `json:"sender"`
			Action struct {
				Value map[string]string `json:"value"`
			} `json:"action"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"event"`
		Header struct {
			TenantKey string `json:"tenant_key"`
		} `json:"header"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		s.writeError(w, r, invalid("", "malformed feishu payload"))
		return
	}
	if body.Type == "url_verification" {
		writeJSON(w, http.StatusOK, map[string]string{"challenge": body.Challenge})
		return
	}
	openID := body.OpenID
	if openID == "" {
		openID = body.Operator.OpenID
	}
	if openID == "" {
		openID = body.Event.Operator.OpenID
	}
	if openID == "" {
		openID = body.Event.Sender.SenderID.OpenID
	}
	tenantKey := body.TenantKey
	if tenantKey == "" {
		tenantKey = body.Operator.TenantKey
	}
	if tenantKey == "" {
		tenantKey = body.Header.TenantKey
	}
	if tenantKey == "" {
		tenantKey = body.Event.Sender.TenantKey
	}
	val := body.Action.Value
	if len(val) == 0 {
		val = body.Event.Action.Value
	}
	ctx := r.Context()
	if pairText := val["pair_code"]; pairText != "" || body.Event.Message.Content != "" {
		text := pairText
		if text == "" {
			text = body.Event.Message.Content
		}
		if matched, reply := s.redeemChatPairing(ctx, ch.ID, "feishu", tenantKey, openID, "", text); matched {
			writeJSON(w, http.StatusOK, map[string]any{"toast": map[string]string{"type": "info", "content": reply}})
			return
		}
	}
	action := val["action"]
	depID := val["deployment_id"]
	if (action != "approve" && action != "reject") || depID == "" {
		writeJSON(w, http.StatusOK, map[string]any{"toast": map[string]string{"type": "warning", "content": "Unknown action."}})
		return
	}
	res := s.runChatApproval(ctx, orgID, ch, "feishu", tenantKey, openID, depID, action)
	if !res.OK {
		writeJSON(w, http.StatusOK, map[string]any{
			"toast": map[string]string{"type": "warning", "content": res.Summary},
		})
		return
	}
	// Keep action buttons while additional approvals are still required; remove them once complete.
	tpl := "green"
	elements := []any{
		map[string]any{"tag": "div", "text": map[string]string{"tag": "plain_text", "content": res.Summary}},
	}
	if action == "reject" {
		tpl = "red"
	} else if res.StillPending {
		tpl = "orange"
		lang, link := s.chatCardContext(ctx, orgID, depID)
		elements = append(elements, notify.FeishuApprovalActionElement(lang, depID, link))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"toast": map[string]string{"type": "success", "content": res.Summary},
		"card": map[string]any{
			"config": map[string]any{"wide_screen_mode": true},
			"header": map[string]any{
				"template": tpl,
				"title":    map[string]string{"tag": "plain_text", "content": fmt.Sprintf("Release %s", depID)},
			},
			"elements": elements,
		},
	})
}
