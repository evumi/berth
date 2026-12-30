// Package notify delivers org notifications (deployment failed/live, certificates expiring or
// failing, nodes going offline, failed backups, and the alert rules of internal/panel/alerts)
// to per-org channels:
// signed webhooks, Slack incoming webhooks, Telegram bots, email, and the Discord, Feishu/Lark,
// DingTalk and WeCom group bots. Channel secrets (webhook URLs, signing secrets, bot tokens)
// are sealed with the org DEK and only shown as last4.
//
// Messages are plain sentences in the org's language (zh by default, en optional) built from
// names and ids only; variable values never reach them.
//
// Telegram channels may opt into the built-in widget format (widget.go): private chats get an
// HTML card rendered by the Telegram app, everything else the same plain text.
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/mailtmpl"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// SMTP is the panel's legacy mail relay (flags), used when the UI mailer is not enabled.
type SMTP struct {
	Host     string
	Port     int // 587 (STARTTLS) by default; 465 = implicit TLS
	Username string
	Password string
	From     string
	// Insecure allows a relay without TLS (local development).
	Insecure bool
}

// Config tunes the notifier.
type Config struct {
	SMTP   SMTP
	Mailer interface {
		Configured(context.Context) bool
		SendHTML(ctx context.Context, to, subject, text, html string) error
	}
	// AllowPrivate lets webhooks reach loopback and private addresses (development and
	// tests). By default those are refused so a webhook cannot probe the panel's network.
	AllowPrivate bool
	// TelegramAPI is the Bot API base URL (tests point it at a fake).
	TelegramAPI string
	// PagerDutyAPI is the Events API v2 enqueue URL (tests point it at a fake).
	PagerDutyAPI string
	// Retries per delivery (default 3) with exponential backoff from RetryBase (default 2 s).
	Retries   int
	RetryBase time.Duration
	Timeout   time.Duration // per attempt, default 10 s
	// NodeOfflineGrace is how long a node must remain offline before node.offline is sent
	// (0 alerts immediately on the first offline check). Production wires this to the
	// cluster's offline-grace so agent self-updates and brief network blips do not page.
	NodeOfflineGrace time.Duration
	// NodeOfflineCooldown suppresses repeat node.offline alerts for the same flapping node
	// within this window (0 defaults to 15m when NodeOfflineGrace > 0; negative disables cooldown).
	NodeOfflineCooldown time.Duration
	Log                 *slog.Logger
	Now                 func() time.Time
}

type nodeWatchState struct {
	seenOnline   bool
	alerted      bool
	offlineSince time.Time
	lastAlertAt  time.Time
}

// Notifier sends events and holds the channel configuration logic.
type Notifier struct {
	Template func(context.Context, Event, string, string, string) (string, string)
	// PanelURL is the panel's public URL; Telegram widgets link to it when it is https.
	PanelURL func() string
	cfg      Config
	store    store.Store
	box      Box
	http     *http.Client
	log      *slog.Logger
	started  time.Time
	wg       sync.WaitGroup

	mu        sync.Mutex
	nodeState map[string]*nodeWatchState
	certSent  map[string]bool // cert id|not_after or domain id|error

	refs    refLocks // telegram.go: one delivery per card subject at a time
	settled settled
}

// New builds a notifier.
func New(cfg Config, st store.Store, box Box) *Notifier {
	if cfg.Retries <= 0 {
		cfg.Retries = 3
	}
	if cfg.RetryBase <= 0 {
		cfg.RetryBase = 2 * time.Second
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.TelegramAPI == "" {
		cfg.TelegramAPI = "https://api.telegram.org"
	}
	if cfg.SMTP.Port == 0 {
		cfg.SMTP.Port = 587
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.NodeOfflineGrace > 0 && cfg.NodeOfflineCooldown == 0 {
		cfg.NodeOfflineCooldown = 15 * time.Minute
	}
	return &Notifier{
		cfg: cfg, store: st, box: box, log: cfg.Log, started: cfg.Now(),
		http: outbound.Client(outbound.Options{
			Timeout:      cfg.Timeout,
			NoRedirects:  true,
			AllowPrivate: cfg.AllowPrivate,
		}),
		nodeState: map[string]*nodeWatchState{}, certSent: map[string]bool{},
	}
}

// Wait blocks until in-flight deliveries finish (tests, shutdown).
func (n *Notifier) Wait() { n.wg.Wait() }

// ---------- channel configuration ----------

// ChannelInput is one channel in a PUT. Secret fields are write-only: omitted on an existing
// channel (same id) they keep their stored value.
type ChannelInput struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Target     string   `json:"target"` // email recipient, Telegram chat id
	Events     []string `json:"events"`
	ProjectIDs []string `json:"project_ids,omitempty"`
	// Format is "text" or "widget" (telegram only). Omitted on an existing channel it keeps
	// the stored value; a new channel defaults to text.
	Format string `json:"format,omitempty"`
	// Secrets.
	URL           *string `json:"url"`            // webhook, slack, discord, feishu, dingtalk, wecom, ntfy, gotify
	SigningSecret *string `json:"signing_secret"` // webhook, feishu, dingtalk, slack/telegram (optional interactive)
	BotToken      *string `json:"bot_token"`      // telegram, honk
	RoutingKey    *string `json:"routing_key"`    // pagerduty Events API v2
	AuthToken     *string `json:"auth_token"`     // ntfy bearer token (optional)
	Username      *string `json:"username"`       // ntfy basic auth (optional)
	Password      *string `json:"password"`       // ntfy basic auth (optional)
	AppToken      *string `json:"app_token"`      // gotify application token
}

// ChannelView is what the API returns.
type ChannelView struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Target      string    `json:"target,omitempty"`
	SecretLast4 string    `json:"secret_last4,omitempty"`
	Events      []string  `json:"events"`
	ProjectIDs  []string  `json:"project_ids"`
	Format      string    `json:"format"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Settings is the GET/PUT document.
type Settings struct {
	Language string        `json:"language"`
	Items    []ChannelView `json:"items"`
}

// channelSecret is the sealed part of a channel.
type channelSecret struct {
	URL           string `json:"url,omitempty"`
	SigningSecret string `json:"signing_secret,omitempty"`
	BotToken      string `json:"bot_token,omitempty"`
	RoutingKey    string `json:"routing_key,omitempty"`
	AuthToken     string `json:"auth_token,omitempty"`
	Username      string `json:"username,omitempty"`
	Password      string `json:"password,omitempty"`
	AppToken      string `json:"app_token,omitempty"`
}

// ChannelKinds lists every channel kind, in the order the settings page offers them.
var ChannelKinds = []string{"webhook", "slack", "telegram", "email", "discord", "feishu", "dingtalk", "wecom", "honk", "pagerduty", "ntfy", "gotify"}

// InputError is a validation problem safe to show.
type InputError struct{ Field, Msg string }

func (e *InputError) Error() string { return e.Msg }
func (e *InputError) Unwrap() error { return core.ErrInvalid }

const maxChannels = 20

func view(c store.NotificationChannel) ChannelView {
	ev := c.Events
	if ev == nil {
		ev = []string{}
	}
	pids := c.ProjectIDs
	if pids == nil {
		pids = []string{}
	}
	f := c.Format
	if f == "" {
		f = FormatText
	}
	return ChannelView{ID: c.ID, Kind: c.Kind, Target: c.Target, SecretLast4: c.SecretLast4, Events: ev, ProjectIDs: pids, Format: f, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt}
}

// Get returns the org's settings.
func (n *Notifier) Get(ctx context.Context, orgID string) (*Settings, error) {
	os := n.store.Org(orgID)
	lang, err := os.NotifyLanguage(ctx)
	if err != nil {
		return nil, err
	}
	chans, err := os.NotificationChannels(ctx)
	if err != nil {
		return nil, err
	}
	out := &Settings{Language: lang, Items: []ChannelView{}}
	for _, c := range chans {
		out.Items = append(out.Items, view(c))
	}
	return out, nil
}

func validWebURL(raw string, needHTTPS bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || len(raw) > 2048 || strings.ContainsAny(raw, " \r\n\t") {
		return false
	}
	return u.Scheme == "https" || (!needHTTPS && u.Scheme == "http")
}

func validChatID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	if s[0] == '@' {
		for _, r := range s[1:] {
			if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
				return false
			}
		}
		return len(s) > 1
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

// Put replaces the org's channels (and language when lang is non-empty).
func (n *Notifier) Put(ctx context.Context, orgID, lang string, in []ChannelInput) (*Settings, error) {
	os := n.store.Org(orgID)
	if lang != "" && lang != "zh" && lang != "en" {
		return nil, &InputError{"language", "language must be zh or en"}
	}
	if len(in) > maxChannels {
		return nil, &InputError{"items", fmt.Sprintf("at most %d channels", maxChannels)}
	}
	cur, err := os.NotificationChannels(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]store.NotificationChannel{}
	for _, c := range cur {
		byID[c.ID] = c
	}
	out := make([]store.NotificationChannel, 0, len(in))
	for i, c := range in {
		f := "items[" + strconv.Itoa(i) + "]"
		old, exists := byID[c.ID]
		if c.ID != "" && !exists {
			return nil, &InputError{f + ".id", "unknown channel id; omit id to add a channel"}
		}
		if exists && old.Kind != c.Kind {
			return nil, &InputError{f + ".kind", "a channel's kind cannot change; remove it and add a new one"}
		}
		var sec channelSecret
		if exists && len(old.SecretCipher) > 0 {
			pt, err := Open(ctx, n.box, orgID, "notify", old.ID, old.SecretCipher, old.SecretNonce)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(pt, &sec); err != nil {
				return nil, err
			}
			clear(pt)
		}
		oldURL := sec.URL
		oldSec := sec
		set := func(dst *string, v *string) {
			if v != nil {
				*dst = strings.TrimSpace(*v)
			}
		}
		set(&sec.URL, c.URL)
		set(&sec.SigningSecret, c.SigningSecret)
		set(&sec.BotToken, c.BotToken)
		set(&sec.RoutingKey, c.RoutingKey)
		set(&sec.AuthToken, c.AuthToken)
		set(&sec.Username, c.Username)
		set(&sec.Password, c.Password)
		set(&sec.AppToken, c.AppToken)
		// Prevent write-only credential exfiltration by pointing an existing channel at a
		// different host/origin while retaining its stored auth credentials.
		if exists {
			if err := checkOriginChangeCreds(f, c, old.Target, oldSec, sec); err != nil {
				return nil, err
			}
		}
		pids := make([]string, 0, len(c.ProjectIDs))
		seenProj := map[string]bool{}
		for _, pid := range c.ProjectIDs {
			pid = strings.TrimSpace(pid)
			if pid == "" || seenProj[pid] {
				continue
			}
			if _, err := os.Project(ctx, pid); err != nil {
				if errors.Is(err, core.ErrNotFound) {
					return nil, &InputError{f + ".project_ids", "unknown project " + pid}
				}
				return nil, err
			}
			seenProj[pid] = true
			pids = append(pids, pid)
		}
		ch := store.NotificationChannel{ID: c.ID, Kind: c.Kind, Target: strings.TrimSpace(c.Target), Events: c.Events, ProjectIDs: pids, UpdatedAt: n.cfg.Now().UTC()}
		if exists {
			ch.CreatedAt = old.CreatedAt
			if c.Kind == "webhook" && c.SigningSecret == nil && sec.SigningSecret != "" && !sameURLOrigin(oldURL, sec.URL) {
				return nil, &InputError{f + ".signing_secret", "re-enter signing_secret when changing the webhook host"}
			}
			if c.Kind == "honk" && c.BotToken == nil {
				oldGW, _ := honkGateway(old.Target, n.cfg.AllowPrivate)
				newGW, ok := honkGateway(ch.Target, n.cfg.AllowPrivate)
				if !ok {
					return nil, &InputError{f + ".target", "the gateway must be an https address without a path"}
				}
				if oldGW != newGW {
					return nil, &InputError{f + ".bot_token", "re-enter bot_token when changing the Honk gateway"}
				}
			}
		}
		switch ch.Format = c.Format; ch.Format {
		case "":
			ch.Format = FormatText
			if exists && old.Format != "" {
				ch.Format = old.Format
			}
		case FormatText:
		case FormatWidget:
			if c.Kind != "telegram" && c.Kind != "honk" {
				return nil, &InputError{f + ".format", "only telegram and honk channels can send widgets"}
			}
		default:
			return nil, &InputError{f + ".format", "format must be text or widget"}
		}
		if ch.ID == "" {
			ch.ID = ids.New("ntf")
		}
		seen := map[string]bool{}
		for _, e := range c.Events {
			if !ValidKind(e) {
				return nil, &InputError{f + ".events", "unknown event " + strconv.Quote(e) + "; events are " + strings.Join(Kinds, ", ")}
			}
			if seen[e] {
				return nil, &InputError{f + ".events", "duplicate event " + e}
			}
			seen[e] = true
		}
		var last4 string
		switch c.Kind {
		case "webhook":
			if !validWebURL(sec.URL, false) {
				return nil, &InputError{f + ".url", "webhook channels need an http(s) url without credentials"}
			}
			if len(sec.SigningSecret) < 16 {
				return nil, &InputError{f + ".signing_secret", "webhook channels need a signing_secret of at least 16 characters"}
			}
			sec.BotToken, ch.Target = "", ""
			last4 = tail(sec.URL)
		case "slack":
			if !validWebURL(sec.URL, !n.cfg.AllowPrivate) { // http only in development
				return nil, &InputError{f + ".url", "slack channels need the https incoming webhook url"}
			}
			if sec.SigningSecret != "" && !validBotSecret(sec.SigningSecret) {
				return nil, &InputError{f + ".signing_secret", "signing_secret must be 8-256 characters without spaces"}
			}
			sec.BotToken, sec.RoutingKey, sec.AuthToken, sec.Username, sec.Password, sec.AppToken, ch.Target = "", "", "", "", "", "", ""
			last4 = tail(sec.URL)
		case "telegram":
			if len(sec.BotToken) < 20 || strings.ContainsAny(sec.BotToken, "/?# \n") {
				return nil, &InputError{f + ".bot_token", "telegram channels need the bot token from @BotFather"}
			}
			if !validChatID(ch.Target) {
				return nil, &InputError{f + ".target", "target must be the numeric chat id or @channelname"}
			}
			if sec.SigningSecret != "" && !validBotSecret(sec.SigningSecret) {
				return nil, &InputError{f + ".signing_secret", "signing_secret must be 8-256 characters without spaces"}
			}
			sec.URL, sec.RoutingKey, sec.AuthToken, sec.Username, sec.Password, sec.AppToken = "", "", "", "", "", ""
			last4 = tail(sec.BotToken)
		case "honk":
			if !validHonkToken(sec.BotToken) {
				return nil, &InputError{f + ".bot_token", "honk channels need the bot token from the Honk app (<id>:<secret>)"}
			}
			if _, ok := honkGateway(ch.Target, n.cfg.AllowPrivate); !ok {
				return nil, &InputError{f + ".target", "the gateway must be an https address without a path"}
			}
			sec.URL, sec.SigningSecret = "", ""
			last4 = tail(sec.BotToken)
		case "email":
			if n.cfg.SMTP.Host == "" && (n.cfg.Mailer == nil || !n.cfg.Mailer.Configured(ctx)) {
				return nil, &InputError{f + ".kind", "email is not configured on this panel"}
			}
			a, err := mail.ParseAddress(ch.Target)
			if err != nil || a.Name != "" || a.Address != ch.Target || strings.ContainsAny(ch.Target, "\r\n") {
				return nil, &InputError{f + ".target", "target must be one email address"}
			}
			sec = channelSecret{}
		case "discord", "feishu", "dingtalk", "wecom":
			if err := validateChat(f, c.Kind, &sec, &ch.Target); err != nil {
				return nil, err
			}
			last4 = tail(sec.URL)
		case "pagerduty", "ntfy", "gotify":
			l4, err := validateOnCall(f, c.Kind, &sec, &ch.Target, n.cfg.AllowPrivate)
			if err != nil {
				return nil, err
			}
			last4 = l4
		default:
			return nil, &InputError{f + ".kind", "kind must be " + strings.Join(ChannelKinds, ", ")}
		}
		if sec != (channelSecret{}) {
			b, _ := json.Marshal(sec)
			ch.SecretCipher, ch.SecretNonce, _, err = Seal(ctx, n.box, orgID, "notify", ch.ID, b)
			clear(b)
			if err != nil {
				return nil, err
			}
			ch.SecretLast4 = last4
		}
		out = append(out, ch)
	}
	err = n.store.Tx(ctx, func(tx store.Store) error {
		t := tx.Org(orgID)
		if lang != "" {
			if err := t.SetNotifyLanguage(ctx, lang); err != nil {
				return err
			}
		}
		return t.ReplaceNotificationChannels(ctx, out)
	})
	if err != nil {
		return nil, err
	}
	return n.Get(ctx, orgID)
}

// tail is the visible end of a secret, by the same rule as variables (secrets.Last4).
func tail(s string) string { return secrets.Last4(s) }

// ---------- delivery ----------

// Notify delivers e to the org's subscribed channels in the background.
func (n *Notifier) Notify(e Event) {
	n.wg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := n.deliver(ctx, e); err != nil {
			n.log.Warn("notification", "org", e.OrgID, "event", e.Kind, "err", err)
		}
	})
}

func subscribed(c store.NotificationChannel, kind string) bool {
	if len(c.Events) == 0 {
		return true
	}
	if slices.Contains(c.Events, kind) {
		return true
	}
	// Legacy channels subscribed to deployment.release_control keep receiving approval events.
	if kind == ApprovalRequested || kind == ApprovalApproved || kind == ApprovalRejected {
		return slices.Contains(c.Events, ReleaseControl)
	}
	return false
}

func matchesProject(c store.NotificationChannel, projectID string) bool {
	if len(c.ProjectIDs) == 0 {
		return true
	}
	if projectID == "" {
		return false
	}
	return slices.Contains(c.ProjectIDs, projectID)
}

func (n *Notifier) deliver(ctx context.Context, e Event) error {
	os := n.store.Org(e.OrgID)
	chans, err := os.NotificationChannels(ctx)
	if err != nil || len(chans) == 0 {
		return err
	}
	if e.ProjectID == "" && e.ServiceID != "" {
		if svc, err := os.Service(ctx, e.ServiceID); err == nil {
			e.ProjectID = svc.ProjectID
		}
	}
	lang, err := os.NotifyLanguage(ctx)
	if err != nil {
		return err
	}
	ref := refFor(e)
	if ref != "" {
		key := e.OrgID + "|" + ref
		defer n.refs.lock(key)()
		if !final(e) && n.settled.has(key) {
			return nil // the subject already settled: this notice would roll its card back
		}
		if final(e) {
			defer n.settled.add(key, n.cfg.Now())
		}
	}
	if (e.Kind == ErrorNew || e.Kind == ErrorSpike) && e.Link == "" && n.PanelURL != nil && !e.Test {
		e.Link = errorTrackingLink(n.PanelURL(), e)
	}
	title, text := Render(lang, e)
	// Card-only events are not part of the template contract: scripts never see them.
	if n.Template != nil && !cardOnly(e) {
		title, text = n.Template(ctx, e, lang, title, text)
	}
	// The channels are served side by side: an endpoint that does not answer, retries included,
	// must not hold back an alert to the others.
	errs := make([]error, len(chans))
	var wg sync.WaitGroup
	for i, c := range chans {
		if wants(c, e) {
			wg.Go(func() { errs[i] = n.deliverTo(ctx, c, lang, e, title, text) })
		}
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (n *Notifier) deliverTo(ctx context.Context, c store.NotificationChannel, lang string, e Event, title, text string) error {
	var sec channelSecret
	if len(c.SecretCipher) > 0 {
		pt, err := Open(ctx, n.box, e.OrgID, "notify", c.ID, c.SecretCipher, c.SecretNonce)
		if err != nil {
			return err
		}
		err = json.Unmarshal(pt, &sec)
		clear(pt)
		if err != nil {
			return err
		}
	}
	if err := n.retry(ctx, func() error { return n.send(ctx, c, sec, lang, e, title, text) }); err != nil {
		// The error names the channel, never its URL or token.
		return fmt.Errorf("channel %s (%s): %w", c.ID, c.Kind, err)
	}
	return nil
}

// permanent marks an error that retrying cannot fix.
type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

func (n *Notifier) retry(ctx context.Context, f func() error) error {
	var err error
	delay := n.cfg.RetryBase
	for i := 0; i < n.cfg.Retries; i++ {
		if err = f(); err == nil {
			return nil
		}
		var p permanent
		if errors.As(err, &p) || i == n.cfg.Retries-1 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
	}
	return err
}

// WebhookPayload is the JSON body of webhook notifications.
type WebhookPayload struct {
	Event        string `json:"event"`
	OrgID        string `json:"org_id"`
	ProjectID    string `json:"project_id,omitempty"`
	Project      string `json:"project,omitempty"`
	Service      string `json:"service,omitempty"`
	ServiceID    string `json:"service_id,omitempty"`
	Environment  string `json:"environment,omitempty"`
	DeploymentID string `json:"deployment_id,omitempty"`
	Link         string `json:"link,omitempty"`
	Node         string `json:"node,omitempty"`
	Hostname     string `json:"hostname,omitempty"`
	// git.token_expiring only: the connection's name, its provider and the token's expiry date.
	Connection string `json:"connection,omitempty"`
	Provider   string `json:"provider,omitempty"`
	ExpiresAt  string `json:"expires_at,omitempty"`
	// Days left, on git.token_expiring and the mesh expiry alerts (Phase "expired" once past).
	Days *int `json:"days,omitempty"`
	// Alert rule events only.
	State      string `json:"state,omitempty"`
	IncidentID string `json:"incident_id,omitempty"`
	// Phase of a deployment.release_control event (messages.go ReleasePhases), or "expired".
	Phase  string `json:"phase,omitempty"`
	RuleID string `json:"rule_id,omitempty"`
	// Pointers so an alert event always carries them, including a real 0.
	Value     *float64  `json:"value,omitempty"`
	Threshold *float64  `json:"threshold,omitempty"`
	Title     string    `json:"title"`
	Message   string    `json:"message"`
	At        time.Time `json:"at"`
	// Test is true for a sample sent with "Send test"; receivers should not act on it.
	Test bool `json:"test,omitempty"`
}

// Sign returns the X-Berth-Signature value: hex HMAC-SHA256 over "<timestamp>.<body>".
func Sign(secret, timestamp string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(timestamp))
	m.Write([]byte("."))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func (n *Notifier) send(ctx context.Context, c store.NotificationChannel, sec channelSecret, lang string, e Event, title, text string) error {
	switch c.Kind {
	case "webhook":
		now := n.cfg.Now().UTC()
		p := WebhookPayload{Event: e.Kind, OrgID: e.OrgID, ProjectID: e.ProjectID, Project: e.Project, Service: e.Service, ServiceID: e.ServiceID,
			Environment: e.Environment, DeploymentID: e.DeploymentID, Link: e.Link, Node: e.Node, Hostname: e.Hostname, State: e.State, IncidentID: e.IncidentID,
			RuleID: e.RuleID, Phase: e.Phase, Title: title, Message: text, At: now, Test: e.Test}
		if e.Kind == GitTokenExpiring {
			p.Connection, p.Provider, p.ExpiresAt, p.Days = e.Connection, e.Provider, e.Expires.UTC().Format("2006-01-02"), &e.Days
		}
		if e.Kind == MeshCertExpiring || e.Kind == MeshAPIKeyExpiring {
			p.Days = &e.Days
		}
		if e.State != "" { // alert rule events
			p.Value, p.Threshold = &e.Value, &e.Threshold
		}
		body, _ := json.Marshal(p)
		ts := strconv.FormatInt(now.Unix(), 10)
		h := map[string]string{
			"X-Berth-Event": e.Kind, "X-Berth-Timestamp": ts, "X-Berth-Signature": Sign(sec.SigningSecret, ts, body),
		}
		if e.Test {
			h["X-Berth-Test"] = "1"
		}
		return n.post(ctx, sec.URL, body, h)
	case "slack":
		return n.post(ctx, sec.URL, slackPayload(lang, e, title, text), nil)
	case "telegram":
		return n.sendTelegram(ctx, c, sec, lang, e, title, text)
	case "honk":
		return n.sendHonk(ctx, c, sec, lang, e, title, text)
	case "email":
		m := n.mailMessage(ctx, lang, e, title, text)
		plain, html, err := mailtmpl.Render(m)
		if err != nil {
			return permanent{err}
		}
		return n.sendMail(ctx, c.Target, title, plain, html)
	case "discord", "feishu", "dingtalk", "wecom":
		return n.sendChat(ctx, c.Kind, sec, lang, e, title, text)
	case "pagerduty":
		return n.sendPagerDuty(ctx, sec, e, title, text)
	case "ntfy":
		return n.sendNtfy(ctx, sec, e, title, text)
	case "gotify":
		return n.sendGotify(ctx, sec, e, title, text)
	}
	return permanent{fmt.Errorf("unknown channel kind %s", c.Kind)}
}

func (n *Notifier) post(ctx context.Context, target string, body []byte, headers map[string]string) error {
	_, err := n.postRead(ctx, target, body, headers)
	return err
}

// postRead POSTs JSON and returns the (bounded) answer of a 2xx response. 429 and 5xx are
// retried; other statuses are permanent.
func (n *Notifier) postRead(ctx context.Context, target string, body []byte, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, permanent{errors.New("invalid target URL")}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Berth-Notifications/1")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := n.http.Do(req)
	if err != nil {
		// url.Error quotes the URL, which can hold a token: keep only the cause.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return nil, errors.New(scrubURL(err.Error(), target))
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return answer, nil
	// The bounded answer comes back with an error too: the Telegram client reads its
	// description ("message is not modified", "message to edit not found").
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
		return answer, fmt.Errorf("target answered %d", resp.StatusCode)
	default:
		return answer, permanent{fmt.Errorf("target answered %d", resp.StatusCode)}
	}
}

func sameURLOrigin(a, b string) bool {
	ua, ea := url.Parse(a)
	ub, eb := url.Parse(b)
	if ea != nil || eb != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

func scrubURL(msg, target string) string {
	if target != "" {
		msg = strings.ReplaceAll(msg, target, "<url>")
	}
	if u, err := url.Parse(target); err == nil && u.Path != "" {
		msg = strings.ReplaceAll(msg, u.Path, "<path>")
	}
	return msg
}
