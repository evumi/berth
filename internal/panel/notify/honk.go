package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Honk channels (github.com/evumi/honk): a Telegram-style bot gateway that pushes to the Honk
// app. The bot token is sealed; the gateway is the platform's own host unless the channel
// overrides it with its own. A widget channel sends a card (Telegram's HTML widget format with
// {{key}} placeholders filled from data) and re-uses the message id of a subject, so a
// deployment's "Deploying" card is replaced by its outcome.

// DefaultHonkGateway is used when a honk channel names no gateway of its own.
const DefaultHonkGateway = "https://honk.evumi.dev"

// honkCard is static: Honk runs no script in cards, so the layout only places {{key}} values.
const honkCard = `<div style="padding:14px 16px;font-family:sans-serif">` +
	`<div style="font-size:12px;opacity:.7">{{state}}</div>` +
	`<div style="font-size:16px;font-weight:600;margin-top:2px">{{title}}</div>` +
	`<div style="font-size:13px;opacity:.7;margin-top:2px">{{sub}}</div>` +
	`<div style="font-size:13px;margin-top:8px">{{reason}}</div></div>`

// validHonkToken checks the shape of "<bot id>:<secret>".
func validHonkToken(s string) bool {
	id, secret, ok := strings.Cut(s, ":")
	return ok && id != "" && len(secret) >= 8 && len(s) <= 200 && !strings.ContainsAny(s, "/?# \r\n\t")
}

// honkGateway validates a gateway override: an https origin without credentials, path or query.
// Empty means the default gateway.
func honkGateway(raw string, allowHTTP bool) (string, bool) {
	if raw == "" {
		return DefaultHonkGateway, true
	}
	if !validWebURL(raw, !allowHTTP) {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return "", false
	}
	return u.Scheme + "://" + u.Host, true
}

func (n *Notifier) sendHonk(ctx context.Context, c store.NotificationChannel, sec channelSecret, lang string, e Event, title, text string) error {
	post := mayPost(c, e)
	widget := c.Format == FormatWidget
	ref := ""
	if widget {
		ref = refFor(e)
	}
	os := n.store.Org(e.OrgID)
	if !post {
		// Only a widget channel settles a card it already sent; it never opens one on its own.
		if ref == "" {
			return nil
		}
		if _, err := os.NotificationMessage(ctx, c.ID, ref); err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return nil
			}
			return err
		}
	} else if !widget && cardOnly(e) {
		return nil
	}
	base, ok := honkGateway(c.Target, n.cfg.AllowPrivate)
	if !ok {
		return permanent{errors.New("invalid honk gateway")}
	}
	body := map[string]any{"body": truncRunes(text, 4096)}
	if title != "" {
		body["title"] = truncRunes(title, 256)
	}
	switch {
	case e.Kind == DeploymentRunning:
		body["level"] = "passive"
	case attention(e) || e.Kind == DeploymentFailed:
		body["level"] = "timeSensitive"
	}
	if widget {
		d := widgetFor(lang, e, "")
		data := map[string]string{"state": d.B, "title": d.H, "sub": d.E, "reason": d.R}
		if b, _ := json.Marshal(data); len(b) <= 1024 {
			body["html"], body["data"] = honkCard, data
		}
		if ref != "" {
			body["id"] = ref
		}
	}
	b, _ := json.Marshal(body)
	if _, err := n.postRead(ctx, base+"/bot"+sec.BotToken+"/sendMessage", b, nil); err != nil {
		return fmt.Errorf("honk: %w", err)
	}
	if ref != "" && post {
		// A record is enough for later states to replace the message; Honk keys it by id.
		if err := os.PutNotificationMessage(ctx, &store.NotificationMessage{ChannelID: c.ID, Ref: ref, ChatID: "honk", MessageID: 1}); err != nil {
			n.log.Warn("honk card record", "org", e.OrgID, "channel", c.ID, "err", err)
		}
	}
	return nil
}
