package notify

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const defaultPagerDutyAPI = "https://events.pagerduty.com/v2/enqueue"

// ChannelAuth holds the decrypted secret fields needed to verify signed interactive webhooks
// and update native chat cards (kept strictly inside server memory, never logged or returned).
type ChannelAuth struct {
	SigningSecret string
	BotToken      string
}

// OpenChannelAuth loads and decrypts the interactive verification secret and bot token for
// one channel of orgID. Returns core.ErrNotFound when the channel does not exist or its kind
// does not match expectedKind.
func (n *Notifier) OpenChannelAuth(ctx context.Context, orgID, channelID, expectedKind string) (*store.NotificationChannel, ChannelAuth, error) {
	chans, err := n.store.Org(orgID).NotificationChannels(ctx)
	if err != nil {
		return nil, ChannelAuth{}, err
	}
	for i := range chans {
		c := &chans[i]
		if c.ID != channelID || (expectedKind != "" && c.Kind != expectedKind) {
			continue
		}
		var sec channelSecret
		if len(c.SecretCipher) > 0 {
			pt, err := Open(ctx, n.box, orgID, "notify", c.ID, c.SecretCipher, c.SecretNonce)
			if err != nil {
				return nil, ChannelAuth{}, err
			}
			err = json.Unmarshal(pt, &sec)
			clear(pt)
			if err != nil {
				return nil, ChannelAuth{}, err
			}
		}
		return c, ChannelAuth{SigningSecret: sec.SigningSecret, BotToken: sec.BotToken}, nil
	}
	return nil, ChannelAuth{}, fmt.Errorf("notification channel: %w", core.ErrNotFound)
}

// AnswerTelegramCallback acknowledges a Telegram inline keyboard button tap with an optional toast.
func (n *Notifier) AnswerTelegramCallback(ctx context.Context, botToken, callbackQueryID, text string) error {
	if botToken == "" || callbackQueryID == "" {
		return nil
	}
	api := strings.TrimRight(n.cfg.TelegramAPI, "/") + "/bot" + botToken
	body := map[string]any{"callback_query_id": callbackQueryID}
	if text != "" {
		body["text"] = clipRunes(text, 190)
	}
	_, err := n.tg(ctx, api, "answerCallbackQuery", body)
	return err
}

// ApprovalLink returns the deep link to a deployment's approval page when PanelURL is configured.
func (n *Notifier) ApprovalLink(orgID, deploymentID string) string {
	if n == nil || n.PanelURL == nil || orgID == "" || deploymentID == "" {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(n.PanelURL()), "/")
	if base == "" {
		return ""
	}
	return base + "/o/" + orgID + "/approvals/" + deploymentID
}

// EditTelegramMessage updates a Telegram message in place. When replyMarkup is nil, the inline
// keyboard is cleared; otherwise replyMarkup replaces it (e.g. keeping Approve/Reject buttons on
// a partial approval).
func (n *Notifier) EditTelegramMessage(ctx context.Context, botToken, chatID string, messageID int64, text string, replyMarkup map[string]any) error {
	if botToken == "" || chatID == "" || messageID <= 0 {
		return nil
	}
	if replyMarkup == nil {
		replyMarkup = map[string]any{"inline_keyboard": [][]any{}}
	}
	api := strings.TrimRight(n.cfg.TelegramAPI, "/") + "/bot" + botToken
	_, err := n.tg(ctx, api, "editMessageText", map[string]any{
		"chat_id":                  chatID,
		"message_id":               messageID,
		"text":                     text,
		"disable_web_page_preview": true,
		"reply_markup":             replyMarkup,
	})
	if notModified(err) {
		return nil
	}
	return err
}

// EditTelegramText updates a Telegram message in place and clears its inline keyboard.
func (n *Notifier) EditTelegramText(ctx context.Context, botToken, chatID string, messageID int64, text string) error {
	return n.EditTelegramMessage(ctx, botToken, chatID, messageID, text, nil)
}

// SendTelegramReply sends a plain text reply to a Telegram chat (e.g. pairing confirmation).
func (n *Notifier) SendTelegramReply(ctx context.Context, botToken, chatID, text string) error {
	if botToken == "" || chatID == "" {
		return nil
	}
	api := strings.TrimRight(n.cfg.TelegramAPI, "/") + "/bot" + botToken
	_, err := n.tg(ctx, api, "sendMessage", map[string]any{
		"chat_id":                  chatID,
		"text":                     text,
		"disable_web_page_preview": true,
	})
	return err
}

func urlOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// checkOriginChangeCreds rejects updates that move an existing channel to a different origin
// while silently reusing stored write-only credentials (exfiltration vector).
func checkOriginChangeCreds(f string, in ChannelInput, oldTarget string, oldSec, newSec channelSecret) error {
	switch in.Kind {
	case "ntfy":
		if in.URL != nil && oldSec.URL != "" && urlOrigin(oldSec.URL) != urlOrigin(newSec.URL) {
			if (oldSec.AuthToken != "" && in.AuthToken == nil) ||
				(oldSec.Username != "" && in.Username == nil) ||
				(oldSec.Password != "" && in.Password == nil) {
				return &InputError{f + ".url", "changing the ntfy host requires re-entering or clearing stored credentials"}
			}
		}
	case "gotify":
		if in.URL != nil && oldSec.URL != "" && urlOrigin(oldSec.URL) != urlOrigin(newSec.URL) {
			if oldSec.AppToken != "" && in.AppToken == nil {
				return &InputError{f + ".app_token", "changing the gotify host requires re-entering app_token"}
			}
		}
	case "honk":
		oldGW := strings.TrimSpace(oldTarget)
		if oldGW == "" {
			oldGW = DefaultHonkGateway
		}
		newGW := strings.TrimSpace(in.Target)
		if newGW == "" {
			newGW = DefaultHonkGateway
		}
		if urlOrigin(oldGW) != urlOrigin(newGW) && oldSec.BotToken != "" && in.BotToken == nil {
			return &InputError{f + ".bot_token", "changing the honk gateway requires re-entering bot_token"}
		}
	}
	return nil
}

// validateOnCall validates pagerduty, ntfy, and gotify channels and clears unused secret fields.
func validateOnCall(f, kind string, sec *channelSecret, target *string, allowPrivate bool) (string, error) {
	switch kind {
	case "pagerduty":
		if len(sec.RoutingKey) < 16 || len(sec.RoutingKey) > 128 || strings.ContainsAny(sec.RoutingKey, " \t\r\n") {
			return "", &InputError{f + ".routing_key", "pagerduty channels need an Events API v2 routing_key (16-128 characters)"}
		}
		sec.URL, sec.SigningSecret, sec.BotToken, sec.AuthToken, sec.Username, sec.Password, sec.AppToken = "", "", "", "", "", "", ""
		*target = ""
		return tail(sec.RoutingKey), nil
	case "ntfy":
		if !validWebURL(sec.URL, !allowPrivate) {
			return "", &InputError{f + ".url", "ntfy channels need an https topic URL (e.g. https://ntfy.sh/my-topic)"}
		}
		u, _ := url.Parse(sec.URL)
		if u == nil || strings.Trim(u.Path, "/") == "" {
			return "", &InputError{f + ".url", "ntfy URL must include a topic path"}
		}
		if sec.AuthToken != "" && strings.ContainsAny(sec.AuthToken, "\r\n") {
			return "", &InputError{f + ".auth_token", "auth_token must not contain newlines"}
		}
		if sec.Username != "" && strings.ContainsAny(sec.Username, ":\r\n") {
			return "", &InputError{f + ".username", "username must not contain colons or newlines"}
		}
		if sec.Password != "" && strings.ContainsAny(sec.Password, "\r\n") {
			return "", &InputError{f + ".password", "password must not contain newlines"}
		}
		sec.SigningSecret, sec.BotToken, sec.RoutingKey, sec.AppToken = "", "", "", ""
		*target = ""
		if sec.AuthToken != "" {
			return tail(sec.AuthToken), nil
		}
		if sec.Password != "" {
			return tail(sec.Password), nil
		}
		return tail(sec.URL), nil
	case "gotify":
		if !validWebURL(sec.URL, !allowPrivate) {
			return "", &InputError{f + ".url", "gotify channels need an https server URL"}
		}
		u, _ := url.Parse(sec.URL)
		if u == nil || u.RawQuery != "" || u.Fragment != "" {
			return "", &InputError{f + ".url", "gotify server URL must not include a query string or fragment"}
		}
		if len(sec.AppToken) < 8 || len(sec.AppToken) > 256 || strings.ContainsAny(sec.AppToken, " \t\r\n") {
			return "", &InputError{f + ".app_token", "gotify channels need an app_token (8-256 characters)"}
		}
		sec.SigningSecret, sec.BotToken, sec.RoutingKey, sec.AuthToken, sec.Username, sec.Password = "", "", "", "", "", ""
		*target = ""
		return tail(sec.AppToken), nil
	}
	return "", &InputError{f + ".kind", "unknown channel kind"}
}

// sendPagerDuty triggers or resolves e's alert. PagerDuty only logs a trigger for an alert that
// is already open, so an incident reopened after its acknowledgement triggers one of its own;
// the recovery resolves every one of them (resolving an unknown or closed one does nothing).
func (n *Notifier) sendPagerDuty(ctx context.Context, sec channelSecret, e Event, title, text string) error {
	if e.State == StateResolved && e.IncidentID != "" {
		for i := range e.Reopens {
			if err := n.pagerDutyEvent(ctx, sec, e, pagerDutyKey(e.IncidentID, i), title, text); err != nil {
				return err
			}
		}
	}
	return n.pagerDutyEvent(ctx, sec, e, pagerDutyKey(e.IncidentID, e.Reopens), title, text)
}

func pagerDutyKey(incidentID string, reopens int) string {
	if incidentID == "" || reopens == 0 {
		return incidentID
	}
	return fmt.Sprintf("%s:%d", incidentID, reopens)
}

func (n *Notifier) pagerDutyEvent(ctx context.Context, sec channelSecret, e Event, dedup, title, text string) error {
	action := "trigger"
	if e.State == StateResolved {
		action = "resolve"
	}
	if dedup == "" {
		dedup = fmt.Sprintf("berth:%s:%s:%s:%s", e.OrgID, e.Kind, e.ServiceID, e.DeploymentID)
	}
	sev := "error"
	switch tone(e) {
	case "good":
		sev = "info"
	case "warn":
		sev = "warning"
	default:
		if e.Kind == NodeOffline || e.Kind == StorageNoQuorum || e.Kind == ContainerCrashLoop || e.Kind == UptimeDown {
			sev = "critical"
		}
	}
	source := e.Service
	if source == "" {
		source = e.Node
	}
	if source == "" {
		source = e.Hostname
	}
	if source == "" {
		source = "berth"
	}
	bodyMap := map[string]any{
		"routing_key":  sec.RoutingKey,
		"event_action": action,
		"dedup_key":    clipRunes(dedup, 255),
		"payload": map[string]any{
			"summary":   clipRunes(title, 1024),
			"source":    clipRunes(source, 255),
			"severity":  sev,
			"timestamp": n.cfg.Now().UTC().Format("2006-01-02T15:04:05Z07:00"),
			"component": e.Service,
			"group":     e.Project,
			"class":     e.Kind,
			"custom_details": map[string]any{
				"message":       text,
				"org_id":        e.OrgID,
				"project_id":    e.ProjectID,
				"project":       e.Project,
				"service":       e.Service,
				"environment":   e.Environment,
				"incident_id":   e.IncidentID,
				"deployment_id": e.DeploymentID,
				"link":          e.Link,
			},
		},
	}
	if e.Link != "" {
		bodyMap["links"] = []map[string]string{{"href": e.Link, "text": "Open in Berth"}}
	}
	body, _ := json.Marshal(bodyMap)
	api := n.cfg.PagerDutyAPI
	if api == "" {
		api = defaultPagerDutyAPI
	}
	return n.post(ctx, api, body, nil)
}

func (n *Notifier) sendNtfy(ctx context.Context, sec channelSecret, e Event, title, text string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sec.URL, bytes.NewReader([]byte(text)))
	if err != nil {
		return permanent{errors.New("invalid target URL")}
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("User-Agent", "Berth-Notifications/1")
	req.Header.Set("Title", sanitizeHeaderValue(clipRunes(title, 200)))
	prio := "3"
	switch tone(e) {
	case "bad":
		prio = "4"
	case "good":
		prio = "2"
	}
	req.Header.Set("Priority", prio)
	if e.Link != "" && strings.HasPrefix(e.Link, "https://") {
		req.Header.Set("Click", sanitizeHeaderValue(e.Link))
	}
	if sec.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+sec.AuthToken)
	} else if sec.Username != "" {
		creds := base64.StdEncoding.EncodeToString([]byte(sec.Username + ":" + sec.Password))
		req.Header.Set("Authorization", "Basic "+creds)
	}
	resp, err := n.http.Do(req)
	if err != nil {
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return errors.New(scrubURL(err.Error(), sec.URL))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("target answered %d", resp.StatusCode)
	default:
		return permanent{fmt.Errorf("target answered %d", resp.StatusCode)}
	}
}

func (n *Notifier) sendGotify(ctx context.Context, sec channelSecret, e Event, title, text string) error {
	prio := 5
	switch tone(e) {
	case "bad":
		prio = 8
	case "good":
		prio = 3
	}
	payload := map[string]any{
		"title":    clipRunes(title, 200),
		"message":  text,
		"priority": prio,
	}
	if e.Link != "" {
		payload["extras"] = map[string]any{
			"client::notification": map[string]any{"click": map[string]string{"url": e.Link}},
		}
	}
	body, _ := json.Marshal(payload)
	endpoint := strings.TrimRight(sec.URL, "/") + "/message"
	return n.post(ctx, endpoint, body, map[string]string{"X-Gotify-Key": sec.AppToken})
}

func sanitizeHeaderValue(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

// SlackApprovalActionsBlock builds the interactive Approve/Reject Block Kit actions block.
func SlackApprovalActionsBlock(lang, deploymentID, link string) map[string]any {
	approveLabel, rejectLabel, reviewLabel := "Approve", "Reject", "Open in Berth"
	if lang != "en" {
		approveLabel, rejectLabel, reviewLabel = "批准发布", "拒绝发布", "在 Berth 中查看"
	}
	actions := []map[string]any{
		{
			"type":      "button",
			"action_id": "berth_approve",
			"style":     "primary",
			"text":      map[string]string{"type": "plain_text", "text": approveLabel},
			"value":     deploymentID,
		},
		{
			"type":      "button",
			"action_id": "berth_reject",
			"style":     "danger",
			"text":      map[string]string{"type": "plain_text", "text": rejectLabel},
			"value":     deploymentID,
		},
	}
	if link != "" && strings.HasPrefix(link, "https://") {
		actions = append(actions, map[string]any{
			"type": "button",
			"text": map[string]string{"type": "plain_text", "text": reviewLabel},
			"url":  link,
		})
	}
	return map[string]any{"type": "actions", "block_id": "berth_approval:" + deploymentID, "elements": actions}
}

func slackPayload(lang string, e Event, title, text string) []byte {
	if e.Kind == ApprovalRequested && e.DeploymentID != "" && !e.Test {
		b, _ := json.Marshal(map[string]any{
			"text": "*" + title + "*\n" + text,
			"blocks": []map[string]any{
				{"type": "header", "text": map[string]string{"type": "plain_text", "text": clipRunes(title, 150)}},
				{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": text}},
				SlackApprovalActionsBlock(lang, e.DeploymentID, e.Link),
			},
		})
		return b
	}
	b, _ := json.Marshal(map[string]string{"text": "*" + title + "*\n" + text})
	return b
}
