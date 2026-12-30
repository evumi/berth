package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Chat platform channels: Discord, Feishu/Lark, DingTalk and WeCom group bots. Each one is a
// webhook URL that carries its own token, so the whole URL is sealed; Feishu and DingTalk may
// add a signing secret. URLs must point at the platform's own API host, so a channel cannot be
// used to make the panel call arbitrary addresses.

// chatHosts are the API hosts each platform's webhooks live on.
var chatHosts = map[string][]string{
	"discord":  {"discord.com", "discordapp.com", "canary.discord.com", "ptb.discord.com"},
	"feishu":   {"open.feishu.cn", "open.larksuite.com"},
	"dingtalk": {"oapi.dingtalk.com"},
	"wecom":    {"qyapi.weixin.qq.com"},
}

// validChatURL checks a platform webhook URL: https on the platform's host and default port,
// no credentials or fragment, and the platform's webhook path and token parameter.
func validChatURL(kind, raw string) bool {
	if !validWebURL(raw, true) {
		return false
	}
	u, _ := url.Parse(raw)
	if u.Fragment != "" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	ok := false
	for _, h := range chatHosts[kind] {
		ok = ok || host == h
	}
	if !ok {
		return false
	}
	q := u.Query()
	onlyParam := func(name string) bool {
		return len(q) == 1 && len(q[name]) == 1 && q.Get(name) != ""
	}
	switch kind {
	case "discord":
		// /api/webhooks/{id}/{token}, optionally /api/v10/webhooks/...; ?thread_id= is allowed.
		p := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(p) == 5 && p[0] == "api" && strings.HasPrefix(p[1], "v") {
			p = append(p[:1], p[2:]...)
		}
		if len(p) != 4 || p[0] != "api" || p[1] != "webhooks" || p[2] == "" || p[3] == "" {
			return false
		}
		for k := range q {
			if k != "thread_id" {
				return false
			}
		}
		return true
	case "feishu":
		tok, found := strings.CutPrefix(u.Path, "/open-apis/bot/v2/hook/")
		return found && tok != "" && !strings.Contains(tok, "/") && len(q) == 0
	case "dingtalk":
		return u.Path == "/robot/send" && onlyParam("access_token")
	case "wecom":
		return u.Path == "/cgi-bin/webhook/send" && onlyParam("key")
	}
	return false
}

// validBotSecret is the shape of a Feishu or DingTalk signing secret.
func validBotSecret(s string) bool {
	return len(s) >= 8 && len(s) <= 256 && !strings.ContainsAny(s, " \t\r\n")
}

var chatNames = map[string]string{"discord": "Discord", "feishu": "Feishu", "dingtalk": "DingTalk", "wecom": "WeCom"}

// validateChat checks a chat platform channel and clears the fields it does not use.
func validateChat(f, kind string, sec *channelSecret, target *string) error {
	if !validChatURL(kind, sec.URL) {
		hint := map[string]string{
			"discord":  "https://discord.com/api/webhooks/<id>/<token>",
			"feishu":   "https://open.feishu.cn/open-apis/bot/v2/hook/<token> (or open.larksuite.com)",
			"dingtalk": "https://oapi.dingtalk.com/robot/send?access_token=<token>",
			"wecom":    "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=<key>",
		}[kind]
		return &InputError{f + ".url", chatNames[kind] + " channels need the bot webhook url: " + hint}
	}
	switch kind {
	case "feishu", "dingtalk":
		if sec.SigningSecret != "" && !validBotSecret(sec.SigningSecret) {
			return &InputError{f + ".signing_secret", "signing_secret must be the bot's signing secret (8-256 characters, no spaces)"}
		}
	default:
		sec.SigningSecret = ""
	}
	sec.BotToken, *target = "", ""
	return nil
}

// FeishuSign is the Feishu/Lark custom bot signature: base64(HMAC-SHA256 keyed with
// "<timestamp>\n<secret>" over an empty message), timestamp in unix seconds.
func FeishuSign(secret, timestamp string) string {
	m := hmac.New(sha256.New, []byte(timestamp+"\n"+secret))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// DingTalkSign is the DingTalk robot signature: base64(HMAC-SHA256(secret,
// "<timestamp>\n<secret>")), timestamp in unix milliseconds. It goes URL-encoded in the query.
func DingTalkSign(secret, timestamp string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(timestamp + "\n" + secret))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// tone sorts an event for colors: bad (failures, firing alerts), warn (expiries that are not close),
// good (live deployments, resolved alerts).
func tone(e Event) string {
	switch {
	case e.State == StateResolved || e.Kind == DeploymentLive:
		return "good"
	case e.Kind == CertExpiring, e.Kind == GitTokenExpiring && e.Phase != PhaseExpired,
		(e.Kind == MeshCertExpiring || e.Kind == MeshAPIKeyExpiring) && !critical(e):
		return "warn"
	}
	return "bad"
}

// critical reports whether a bad event is worth paging for at the highest severity.
func critical(e Event) bool {
	switch e.Kind {
	case NodeOffline, StorageNoQuorum, ContainerCrashLoop, UptimeDown, MeshControlDown, MeshVersionConflict, MeshUpgradeFailed:
		return true
	case MeshCertExpiring:
		return e.Value < 3 // days left
	case MeshAPIKeyExpiring:
		return e.Value < 0
	}
	return false
}

// clipRunes keeps s within n characters, ending with an ellipsis when cut.
func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// clipBytes keeps s within n UTF-8 bytes without splitting a character.
func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// Platform limits (characters for Discord, bytes for the others).
const (
	discordTitleMax = 256
	discordDescMax  = 4096
	feishuTitleMax  = 200  // card header, characters
	feishuTextMax   = 8000 // bytes; the whole request may be at most 20 KB
	dingTitleMax    = 200  // notification preview, characters
	dingTextMax     = 8000 // bytes; markdown text may be at most 20000
	wecomContentMax = 4096 // bytes, the platform's markdown limit
)

// FeishuApprovalActionElement builds the interactive Approve/Reject action element for a Feishu card.
func FeishuApprovalActionElement(lang, deploymentID, link string) map[string]any {
	approveLabel, rejectLabel := "Approve", "Reject"
	if lang != "en" {
		approveLabel, rejectLabel = "批准发布", "拒绝发布"
	}
	actions := []any{
		map[string]any{
			"tag":  "button",
			"type": "primary",
			"text": map[string]string{"tag": "plain_text", "content": approveLabel},
			"value": map[string]string{
				"action":        "approve",
				"deployment_id": deploymentID,
			},
		},
		map[string]any{
			"tag":  "button",
			"type": "danger",
			"text": map[string]string{"tag": "plain_text", "content": rejectLabel},
			"value": map[string]string{
				"action":        "reject",
				"deployment_id": deploymentID,
			},
		},
	}
	if link != "" && strings.HasPrefix(link, "https://") {
		openLabel := "Open in Berth"
		if lang != "en" {
			openLabel = "在 Berth 中查看"
		}
		actions = append(actions, map[string]any{
			"tag":  "button",
			"type": "default",
			"text": map[string]string{"tag": "plain_text", "content": openLabel},
			"url":  link,
		})
	}
	return map[string]any{"tag": "action", "actions": actions}
}

func (n *Notifier) sendChat(ctx context.Context, kind string, sec channelSecret, lang string, e Event, title, text string) error {
	now := n.cfg.Now()
	var (
		target = sec.URL
		body   []byte
	)
	switch kind {
	case "discord":
		color := map[string]int{"bad": 0xE5484D, "warn": 0xF5A524, "good": 0x30A46C}[tone(e)]
		body, _ = json.Marshal(map[string]any{
			"username": "Berth",
			"embeds": []map[string]any{{
				"title": clipRunes(title, discordTitleMax), "description": clipRunes(text, discordDescMax),
				"color": color, "timestamp": now.UTC().Format("2006-01-02T15:04:05Z07:00"),
			}},
			// Names in a message must never ping @everyone or a role.
			"allowed_mentions": map[string]any{"parse": []string{}},
		})
		return n.post(ctx, target, body, nil)
	case "feishu":
		template := map[string]string{"bad": "red", "warn": "orange", "good": "green"}[tone(e)]
		elements := []any{
			map[string]any{"tag": "div", "text": map[string]string{"tag": "plain_text", "content": clipBytes(text, feishuTextMax)}},
		}
		if e.Kind == ApprovalRequested && e.DeploymentID != "" && !e.Test {
			elements = append(elements, FeishuApprovalActionElement(lang, e.DeploymentID, e.Link))
		}
		msg := map[string]any{
			"msg_type": "interactive",
			"card": map[string]any{
				"config":   map[string]any{"wide_screen_mode": true},
				"header":   map[string]any{"template": template, "title": map[string]string{"tag": "plain_text", "content": clipRunes(title, feishuTitleMax)}},
				"elements": elements,
			},
		}
		if sec.SigningSecret != "" {
			ts := strconv.FormatInt(now.Unix(), 10)
			msg["timestamp"], msg["sign"] = ts, FeishuSign(sec.SigningSecret, ts)
		}
		body, _ = json.Marshal(msg)
	case "dingtalk":
		if sec.SigningSecret != "" {
			u, err := url.Parse(sec.URL)
			if err != nil {
				return permanent{errors.New("invalid target URL")}
			}
			ts := strconv.FormatInt(now.UnixMilli(), 10)
			q := u.Query()
			q.Set("timestamp", ts)
			q.Set("sign", DingTalkSign(sec.SigningSecret, ts))
			u.RawQuery = q.Encode()
			target = u.String()
		}
		head := clipRunes(title, dingTitleMax)
		// DingTalk markdown needs a blank line for a line break.
		md := "#### " + mdColor(e, head) + "\n\n" + strings.ReplaceAll(clipBytes(text, dingTextMax), "\n", "\n\n")
		body, _ = json.Marshal(map[string]any{"msgtype": "markdown", "markdown": map[string]string{"title": head, "text": md}})
	case "wecom":
		color := map[string]string{"bad": "warning", "warn": "warning", "good": "info"}[tone(e)]
		head := `**<font color="` + color + `">` + title + "</font>**\n"
		body, _ = json.Marshal(map[string]any{"msgtype": "markdown", "markdown": map[string]string{"content": clipBytes(head+text, wecomContentMax)}})
	default:
		return permanent{fmt.Errorf("unknown channel kind %s", kind)}
	}
	resp, err := n.postRead(ctx, target, body, nil)
	if err != nil {
		return err
	}
	return chatResult(kind, resp, sec)
}

// mdColor colors a DingTalk heading by the event's tone.
func mdColor(e Event, s string) string {
	c := map[string]string{"bad": "#E5484D", "warn": "#F5A524", "good": "#30A46C"}[tone(e)]
	return `<font color="` + c + `">` + s + "</font>"
}

// Error codes that mean "too many messages, try later"; any other non-zero code is permanent
// (bad token, failed signature, keyword or IP rules, malformed message).
var chatRetryable = map[string]map[int64]bool{
	"feishu":   {11232: true},
	"dingtalk": {130101: true, -1: true},
	"wecom":    {45009: true, -1: true},
}

// chatResult reads the JSON answer of Feishu, DingTalk and WeCom, which report failures with a
// 200 status and a non-zero code. The platform's message is kept, with the secrets scrubbed.
func chatResult(kind string, resp []byte, sec channelSecret) error {
	var r struct {
		Code          *int64 `json:"code"`
		Msg           string `json:"msg"`
		StatusCode    *int64 `json:"StatusCode"` // older Feishu answers
		StatusMessage string `json:"StatusMessage"`
		ErrCode       *int64 `json:"errcode"`
		ErrMsg        string `json:"errmsg"`
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		return fmt.Errorf("%s answered something that is not JSON", kind)
	}
	var code *int64
	var msg string
	switch {
	case r.ErrCode != nil:
		code, msg = r.ErrCode, r.ErrMsg
	case r.Code != nil:
		code, msg = r.Code, r.Msg
	case r.StatusCode != nil:
		code, msg = r.StatusCode, r.StatusMessage
	}
	if code == nil {
		return fmt.Errorf("%s answered without a result code", kind)
	}
	if *code == 0 {
		return nil
	}
	err := fmt.Errorf("%s answered code %d: %s", kind, *code, scrubSecrets(msg, sec))
	if chatRetryable[kind][*code] {
		return err
	}
	return permanent{err}
}

// scrubSecrets removes a channel's URL, its token parts and its signing secret from a message
// written by the platform, and keeps it short.
func scrubSecrets(msg string, sec channelSecret) string {
	var parts []string
	if sec.URL != "" {
		parts = append(parts, sec.URL)
		if u, err := url.Parse(sec.URL); err == nil {
			parts = append(parts, u.Path)
			for s := range strings.SplitSeq(u.Path, "/") {
				if len(s) >= 8 {
					parts = append(parts, s)
				}
			}
			// Short values ("v=1") are no secrets and would mangle every digit of the message.
			for _, vs := range u.Query() {
				for _, v := range vs {
					if len(v) >= 8 {
						parts = append(parts, v)
					}
				}
			}
		}
	}
	for _, secretVal := range []string{sec.SigningSecret, sec.BotToken, sec.RoutingKey, sec.AuthToken, sec.Password, sec.AppToken} {
		if secretVal != "" {
			parts = append(parts, secretVal)
		}
	}
	for _, p := range parts {
		if p != "" && p != "/" {
			msg = strings.ReplaceAll(msg, p, "***")
		}
	}
	return clipRunes(strings.TrimSpace(msg), 200)
}
