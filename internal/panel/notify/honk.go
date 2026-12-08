package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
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
// Override via -ldflags -X in downstream builds.
var DefaultHonkGateway = "https://honk.evumi.dev"

// honkCard is the Telegram card (widget.html) rebuilt for Honk's renderer: inline styles
// only (no <style>, no script, no SVG), with {{key}} filled into text, style and href. So the
// tone colors come from data, and a section hides when data sets its "x…" key to "none" (an
// empty value drops the declaration and the section shows). The Honk bubble pads the card.
var honkCard = `<div>` +
	// header: a tone tile with a glyph, then status, title and sub line
	`<div style="display:flex;flex-direction:row;align-items:center;gap:12px">` +
	`<div style="display:flex;align-items:center;justify-content:center;width:40px;height:40px;border-radius:12px;background:{{k}}"><span style="font-size:18px;font-weight:600;color:{{c}}">{{g}}</span></div>` +
	`<div style="flex:1">` +
	`<div style="font-size:13px;line-height:18px;font-weight:500;color:{{s}}">{{b}}</div>` +
	`<div style="margin-top:2px;font-size:16px;line-height:22px;font-weight:600">{{h}}</div>` +
	`<div style="font-size:13px;line-height:18px;color:var(--tg-theme-hint-color)">{{e}}</div>` +
	`</div></div>` +
	// label/value rows
	`<div style="display:{{xf}};margin-top:12px;padding-top:12px;border-top:1px solid var(--tg-theme-section-separator-color);gap:4px">` +
	honkRow("0") + honkRow("1") + honkRow("2") + `</div>` +
	// meter: value, threshold, a bar with the threshold marked
	`<div style="display:{{xm}};margin-top:12px">` +
	`<div style="display:flex;flex-direction:row;justify-content:space-between;align-items:flex-end">` +
	`<span style="font-size:14px;font-weight:600">{{ma}}</span><span style="font-size:12px;color:var(--tg-theme-hint-color)">{{mb}}</span></div>` +
	`<div style="position:relative;height:6px;margin-top:4px;border-radius:3px;background:rgba(127,127,127,.2)">` +
	`<div style="position:absolute;left:0;top:0;bottom:0;width:{{mp}}%;border-radius:3px;background:{{c}}"></div>` +
	`<div style="display:{{xq}};position:absolute;top:-3px;bottom:-3px;left:{{mq}}%;width:2px;border-radius:1px;background:var(--tg-theme-text-color)"></div>` +
	`</div></div>` +
	// reason
	`<div style="display:{{xr}};margin-top:12px;padding:10px 12px;border-left:3px solid {{c}};border-radius:4px;background:rgba(127,127,127,.1);font-size:14px;line-height:20px">{{r}}</div>` +
	// panel link
	`<div style="display:{{xu}};margin-top:14px"><a href="{{u}}" style="display:block;padding:10px 16px;border-radius:12px;background:rgba(127,127,127,.14);color:var(--tg-theme-text-color);font-size:14px;font-weight:600;text-align:center">{{uc}}</a></div>` +
	`</div>`

// honkMaxRows is how many label/value rows honkCard has.
const honkMaxRows = 3

func honkRow(i string) string {
	// The outer div hides; the inner one is the flex row (display cannot be both).
	return `<div style="display:{{x` + i + `}}"><div style="display:flex;flex-direction:row;gap:16px">` +
		`<span style="width:96px;font-size:14px;color:var(--tg-theme-hint-color)">{{k` + i + `}}</span>` +
		`<span style="flex:1;font-size:14px;font-family:{{m` + i + `}}">{{v` + i + `}}</span></div></div>`
}

// honkTone is the header of a tone; the glyphs match widget.html. Colors read on Honk's light
// and dark bubbles alike.
type honkTone struct{ color, tint, status, glyph string }

var honkTones = map[string]honkTone{
	"ok":   {"#00b489", "rgba(0,180,137,.14)", "#00a37c", "✓"},
	"run":  {"#027fff", "rgba(2,127,255,.14)", "#1a7ff0", "↻"},
	"info": {"#8e8e93", "rgba(142,142,147,.16)", "var(--tg-theme-hint-color)", "–"},
	"bad":  {"#f54b45", "rgba(245,75,69,.14)", "#e5484d", "!"},
	"warn": {"#ff8e1d", "rgba(255,142,29,.16)", "#e07a10", "!"},
}

var honkID = regexp.MustCompile(`^[a-z]+_\w+$`)

// honkData is the data for honkCard: d's fields under the card's keys.
func honkData(d widgetData) map[string]string {
	t, ok := honkTones[d.T]
	if !ok {
		t = honkTones["info"]
	}
	m := map[string]string{"c": t.color, "k": t.tint, "s": t.status, "g": t.glyph, "b": d.B, "h": d.H, "e": d.E}
	if d.B == "" {
		m["b"] = "Berth"
	}
	hide := func(k string, hidden bool) {
		if hidden {
			m[k] = "none"
		}
	}
	hide("xf", len(d.F) == 0)
	for i := range honkMaxRows {
		n := strconv.Itoa(i)
		if i >= len(d.F) {
			m["x"+n] = "none"
			continue
		}
		m["k"+n], m["v"+n] = d.F[i][0], d.F[i][1]
		if honkID.MatchString(d.F[i][1]) {
			m["m"+n] = "monospace"
		}
	}
	hide("xm", d.M == nil)
	if d.M != nil {
		clamp := func(v float64) string { return strconv.FormatFloat(min(max(v, 0), 100), 'f', 1, 64) }
		m["ma"], m["mb"], m["mp"], m["mq"] = d.M.A, d.M.B, clamp(d.M.P), clamp(d.M.Q)
		hide("xq", d.M.Q <= 0)
	}
	hide("xr", d.R == "")
	m["r"] = d.R
	hide("xu", d.U == "" || d.C == "")
	if d.U != "" && d.C != "" {
		m["u"], m["uc"] = d.U, d.C
	}
	for k, v := range m {
		if v == "" {
			delete(m, k)
		}
	}
	return m
}

// honkCardData is honkData(d), trimmed like a Telegram card to fit Honk's 1 KB data limit.
func honkCardData(d widgetData) map[string]string {
	return honkData(d.fit(func(d widgetData) int {
		b, _ := json.Marshal(honkData(d))
		return len(b)
	}))
}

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
	var link string
	if n.PanelURL != nil && !e.Test { // a test sample's links lead nowhere
		link = widgetLink(n.PanelURL(), e)
	}
	if link != "" {
		body["url"] = link // tapping a text message, or "open link" on a card, opens the panel
	}
	if widget {
		body["html"], body["data"] = honkCard, honkCardData(widgetFor(lang, e, link))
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
