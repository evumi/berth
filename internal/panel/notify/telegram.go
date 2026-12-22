package notify

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Telegram delivery. Text channels, groups and channels get sendMessage. A widget channel's
// private chat gets a card (widget.go) that is edited in place while its subject changes:
//
//   - a deployment: "Deploying" (sent quietly when the run starts) → live, failed, cancelled
//     or interrupted (failed by restart recovery);
//   - an alert incident: firing → reminder → resolved, or closed (its rule was turned off or
//     its target removed).
//
// A card is always settled once it exists, even when the channel does not subscribe to the
// outcome (a failures-only channel still sees its "Deploying" card turn live); such an
// outcome only edits the card and never posts or pings.
//
// Telegram edits never notify, so good news (live, resolved) only updates the card, while news
// that needs attention (failed, a reminder) also sends a one-line reply to the card. When the
// card cannot be edited any more (deleted, too old, never stored) a new card is sent.

// Card-only events: they exist for widget cards and never reach other channels, webhooks or
// notification templates. So does any alert event with State StateClosed.
const (
	DeploymentRunning     = "deployment.running"
	DeploymentCancelled   = "deployment.cancelled"
	DeploymentInterrupted = "deployment.interrupted"
)

// editOnly events only settle a card that exists; they never post one of their own.
func editOnly(e Event) bool {
	return e.Kind == DeploymentCancelled || e.Kind == DeploymentInterrupted || e.State == StateClosed
}

func cardOnly(e Event) bool { return e.Kind == DeploymentRunning || editOnly(e) }

func deploymentKind(kind string) bool {
	switch kind {
	case DeploymentRunning, DeploymentLive, DeploymentFailed, DeploymentCancelled, DeploymentInterrupted:
		return true
	}
	return false
}

// widgetChannel reports whether c draws cards: a telegram widget channel aimed at a private chat.
func widgetChannel(c store.NotificationChannel) bool {
	if c.Kind == "honk" {
		return c.Format == FormatWidget
	}
	return c.Kind == "telegram" && c.Format == FormatWidget && privateChat(c.Target)
}

// wants reports whether c gets e at all. A widget channel gets every final event of a subject
// (to settle its card); the start notice follows the channel's deployment subscriptions.
func wants(c store.NotificationChannel, e Event) bool {
	if !matchesProject(c, e.ProjectID) {
		return false
	}
	if widgetChannel(c) && final(e) && refFor(e) != "" {
		return true
	}
	if e.Kind == DeploymentRunning {
		return widgetChannel(c) && (subscribed(c, DeploymentLive) || subscribed(c, DeploymentFailed))
	}
	return !cardOnly(e) && subscribed(c, e.Kind)
}

// mayPost reports whether e may post on c (a new card, a text message or a ping), as opposed
// to only editing a card that exists.
func mayPost(c store.NotificationChannel, e Event) bool {
	if editOnly(e) {
		return false
	}
	return e.Kind == DeploymentRunning || subscribed(c, e.Kind)
}

// refFor names the subject whose card e updates, or "" for one-off events.
func refFor(e Event) string {
	switch {
	case e.DeploymentID != "" && deploymentKind(e.Kind):
		return "deployment:" + e.DeploymentID
	case e.State != "" && e.IncidentID != "":
		return "incident:" + e.IncidentID
	}
	return ""
}

// final reports whether e settles its subject (a later "running" card would be stale).
func final(e Event) bool {
	return e.Kind == DeploymentLive || e.Kind == DeploymentFailed || e.Kind == DeploymentCancelled || e.Kind == DeploymentInterrupted ||
		e.State == StateResolved || e.State == StateClosed
}

// attention reports whether an edit for e must also ping the chat.
func attention(e Event) bool {
	return e.Kind == DeploymentFailed || e.State == StateReminder || (e.State == StateFiring && e.Reopens > 0)
}

// refLocks serializes the deliveries of one subject, so a fast deployment's start and finish
// cannot race for the same card.
type refLocks struct {
	mu sync.Mutex
	m  map[string]*refLock
}

type refLock struct {
	sync.Mutex
	n int
}

func (l *refLocks) lock(key string) func() {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*refLock{}
	}
	r := l.m[key]
	if r == nil {
		r = &refLock{}
		l.m[key] = r
	}
	r.n++
	l.mu.Unlock()
	r.Lock()
	return func() {
		r.Unlock()
		l.mu.Lock()
		if r.n--; r.n == 0 {
			delete(l.m, key)
		}
		l.mu.Unlock()
	}
}

// settled remembers subjects that reached a final state, so any later non-final notice of the
// same subject (a start notice that lost the race to its own finish, a firing or reminder
// delivered after the resolution) is dropped instead of rolling the card back.
type settled struct {
	mu sync.Mutex
	m  map[string]time.Time
}

func (s *settled) add(key string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]time.Time{}
	}
	for k, t := range s.m {
		if now.Sub(t) > time.Hour {
			delete(s.m, k)
		}
	}
	s.m[key] = now
}

func (s *settled) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.m[key]
	return ok
}

// tgError keeps Telegram's description next to the status (it never contains the token).
type tgError struct {
	err  error
	desc string
}

func (e *tgError) Error() string { return e.err.Error() + ": " + e.desc }
func (e *tgError) Unwrap() error { return e.err }

func notModified(err error) bool {
	var te *tgError
	return errors.As(err, &te) && strings.Contains(strings.ToLower(te.desc), "not modified")
}

// tg calls one Bot API method and returns its result.
func (n *Notifier) tg(ctx context.Context, api, method string, body map[string]any) (json.RawMessage, error) {
	b, _ := json.Marshal(body)
	ans, err := n.postRead(ctx, api+"/"+method, b, nil)
	var r struct {
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
	}
	_ = json.Unmarshal(ans, &r)
	if err != nil {
		if r.Description == "" {
			return nil, err
		}
		te := &tgError{err: err, desc: truncRunes(r.Description, 200)}
		if _, ok := errors.AsType[permanent](err); ok {
			return nil, permanent{te}
		}
		return nil, te
	}
	return r.Result, nil
}

// TelegramApprovalMarkup builds the interactive Approve/Reject inline keyboard for an approval card.
func TelegramApprovalMarkup(lang, deploymentID, link string) map[string]any {
	approveLabel, rejectLabel := "✅ Approve", "❌ Reject"
	if lang != "en" {
		approveLabel, rejectLabel = "✅ 批准发布", "❌ 拒绝发布"
	}
	row := []map[string]any{
		{"text": approveLabel, "callback_data": "berth:approve:" + deploymentID},
		{"text": rejectLabel, "callback_data": "berth:reject:" + deploymentID},
	}
	rows := [][]map[string]any{row}
	if link != "" && strings.HasPrefix(link, "https://") {
		openLabel := "Open in Berth"
		if lang != "en" {
			openLabel = "在 Berth 中查看"
		}
		rows = append(rows, []map[string]any{{"text": openLabel, "url": link}})
	}
	return map[string]any{"inline_keyboard": rows}
}

func (n *Notifier) sendTelegram(ctx context.Context, c store.NotificationChannel, sec channelSecret, lang string, e Event, title, text string) error {
	api := strings.TrimRight(n.cfg.TelegramAPI, "/") + "/bot" + sec.BotToken
	sendText := func() error {
		payload := map[string]any{"chat_id": c.Target, "text": title + "\n" + text, "disable_web_page_preview": true}
		if e.Kind == ApprovalRequested && e.DeploymentID != "" && !e.Test {
			payload["reply_markup"] = TelegramApprovalMarkup(lang, e.DeploymentID, e.Link)
		}
		res, err := n.tg(ctx, api, "sendMessage", payload)
		if err != nil {
			return err
		}
		if e.Kind == ApprovalRequested && e.DeploymentID != "" && !e.Test {
			var sent struct {
				MessageID int64 `json:"message_id"`
			}
			if json.Unmarshal(res, &sent) == nil && sent.MessageID > 0 {
				_ = n.store.Org(e.OrgID).PutNotificationMessage(ctx, &store.NotificationMessage{
					ChannelID: c.ID,
					Ref:       "approval:" + e.DeploymentID,
					ChatID:    c.Target,
					MessageID: sent.MessageID,
				})
			}
		}
		return nil
	}
	post := mayPost(c, e)
	if !widgetChannel(c) || (e.Kind == ApprovalRequested && e.DeploymentID != "" && !e.Test) {
		if !post || cardOnly(e) {
			return nil
		}
		return sendText()
	}
	var link string
	if n.PanelURL != nil {
		link = widgetLink(n.PanelURL(), e)
	}
	data, capt := widgetFor(lang, e, link).encode(), caption(title, text)
	os := n.store.Org(e.OrgID)
	ref := refFor(e)
	if ref != "" {
		m, err := os.NotificationMessage(ctx, c.ID, ref)
		switch {
		case err == nil && m.ChatID == c.Target:
			if e.Kind == DeploymentRunning {
				return nil // the card exists: a resumed run reported its start again
			}
			edited, err := n.editCard(ctx, api, m, data, capt)
			if err != nil {
				return err
			}
			if edited {
				_ = os.PutNotificationMessage(ctx, m) // keeps the card editable for another TTL
				if attention(e) && post {
					_, err := n.tg(ctx, api, "sendMessage", map[string]any{"chat_id": c.Target, "text": title,
						"reply_parameters": map[string]any{"message_id": m.MessageID, "allow_sending_without_reply": true}})
					return err
				}
				return nil
			}
			n.log.Debug("telegram card gone, sending a new one", "org", e.OrgID, "channel", c.ID)
		case err != nil && !errors.Is(err, core.ErrNotFound):
			n.log.Warn("telegram card lookup", "org", e.OrgID, "channel", c.ID, "err", err)
		}
	}
	if !post {
		return nil // only settles a card that exists
	}
	body := map[string]any{"chat_id": c.Target, "html": widgetHTML, "caption": capt, "public_data": data}
	if e.Kind == DeploymentRunning {
		body["disable_notification"] = true
	}
	res, err := n.tg(ctx, api, "sendWidget", body)
	if err != nil {
		if e.Kind == DeploymentRunning {
			// Never retried: after a timeout the card may have been delivered, and a second
			// one would leave the first stuck at "Deploying". The finish posts a card if none
			// was recorded. Warn: returning nil keeps this failure out of the "notification"
			// warning, so it would otherwise be invisible in production logs.
			n.log.Warn("telegram start card not sent", "org", e.OrgID, "channel", c.ID, "err", err)
			return nil
		}
		if _, ok := errors.AsType[permanent](err); !ok {
			return err // retried as a widget
		}
		// Refused for good (an older Bot API, a chat that is not private after all): text.
		n.log.Debug("telegram widget refused, sending text", "org", e.OrgID, "channel", c.ID, "err", err)
		return sendText()
	}
	var msg struct {
		MessageID int64 `json:"message_id"`
	}
	if ref != "" && json.Unmarshal(res, &msg) == nil && msg.MessageID > 0 {
		if err := os.PutNotificationMessage(ctx, &store.NotificationMessage{ChannelID: c.ID, Ref: ref, ChatID: c.Target, MessageID: msg.MessageID}); err != nil {
			n.log.Warn("telegram card record", "org", e.OrgID, "channel", c.ID, "err", err)
		}
	}
	return nil
}

// editCard moves the card m to the new state. edited is false when Telegram refuses the edit
// for good (the message is gone or no longer editable): the caller sends a new card. A
// transient failure is an error and the whole delivery is retried; repeating an edit that
// already landed answers "not modified", which counts as done.
func (n *Notifier) editCard(ctx context.Context, api string, m *store.NotificationMessage, data, capt string) (edited bool, err error) {
	target := map[string]any{"chat_id": m.ChatID, "message_id": m.MessageID}
	with := func(k, v string) map[string]any {
		b := map[string]any{k: v}
		maps.Copy(b, target)
		return b
	}
	if _, err := n.tg(ctx, api, "editMessageWidgetData", with("public_data", data)); err != nil && !notModified(err) {
		if _, ok := errors.AsType[permanent](err); ok {
			return false, nil
		}
		return false, err
	}
	if _, err := n.tg(ctx, api, "editMessageCaption", with("caption", capt)); err != nil && !notModified(err) {
		if _, ok := errors.AsType[permanent](err); !ok {
			return false, err
		}
		// The card itself changed; an old caption is not worth a second card.
		n.log.Debug("telegram caption edit refused", "err", err)
	}
	return true, nil
}
