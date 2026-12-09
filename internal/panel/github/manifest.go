package github

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
)

// The GitHub App created from the UI (GitHub's App Manifest flow, as Coolify and Dokploy do):
//
//  1. A platform admin picks the owner (their account or a GitHub organization), a name and
//     public/private. BeginManifest returns the form the browser posts to GitHub
//     (github.com/settings/apps/new, or /organizations/<org>/settings/apps/new) with a
//     single-use state bound to the admin and their session.
//  2. GitHub creates the app and redirects to the manifest callback with a one-hour code.
//     CompleteManifest consumes the state, converts the code (POST
//     /app-manifests/{code}/conversions) into the app's id, slug, private key, webhook secret
//     and OAuth client, stores them in system_settings ("github_app") with every secret sealed
//     by the master key, and swaps them into the running App: no restart.
//
// Flags (--github-app-id ...) win when set, so infrastructure-as-code installs stay
// deterministic; the UI then shows the app read only.

// Paths of the panel's GitHub endpoints (relative to the panel URL).
const (
	WebhookPath          = "/api/v1/github/webhook"
	SetupPath            = "/api/v1/github/setup"
	OAuthCallbackPath    = "/api/v1/github/oauth/callback"
	ManifestCallbackPath = "/api/v1/github/manifest/callback"
)

// SettingKey is the system_settings key of the app created from the UI.
const SettingKey = "github_app"

// Permissions the app asks for, each because the panel uses it:
//
//	contents: read       clone tokens (scoped to one repository) and branch heads
//	metadata: read       mandatory for every app; repository lists
//	pull_requests: write the preview comment on each pull request (issue comments API)
//	statuses: write      a commit status per deployment
var Permissions = map[string]string{"contents": "read", "metadata": "read", "pull_requests": "write", "statuses": "write", "actions": "write", "deployments": "write"}

// Events the app subscribes to. installation and installation_repositories are delivered to
// every GitHub App without subscribing.
var Events = []string{"push", "pull_request", "workflow_run"}

// URLs are the panel endpoints GitHub must know.
type URLs struct {
	Homepage    string `json:"homepage"`
	WebhookURL  string `json:"webhook_url"`
	SetupURL    string `json:"setup_url"`
	CallbackURL string `json:"callback_url"`
	RedirectURL string `json:"redirect_url"` // manifest callback (only used while creating)
}

// URLsFor returns the endpoints for panel URL base.
func URLsFor(base string) URLs {
	base = strings.TrimRight(base, "/")
	return URLs{Homepage: base, WebhookURL: base + WebhookPath, SetupURL: base + SetupPath,
		CallbackURL: base + OAuthCallbackPath, RedirectURL: base + ManifestCallbackPath}
}

// PublicHTTPS reports whether base is an https URL on a DNS name GitHub can reach (not an IP,
// not localhost). Webhooks need it; the browser redirects work without.
func PublicHTTPS(base string) bool {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if net.ParseIP(h) != nil || h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || !strings.Contains(h, ".") {
		return false
	}
	return true
}

// DefaultAppName is "berth-<panel host>", shortened to GitHub's 34 characters.
func DefaultAppName(base string) string {
	h := "panel"
	if u, err := url.Parse(base); err == nil && u.Hostname() != "" {
		h = u.Hostname()
	}
	var b strings.Builder
	for _, c := range strings.ToLower(h) {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			b.WriteRune(c)
		} else {
			b.WriteByte('-')
		}
	}
	n := "berth-" + strings.Trim(b.String(), "-")
	if len(n) > 34 {
		n = strings.TrimRight(n[:34], "-")
	}
	return n
}

// FieldError is a validation error of one request field.
type FieldError struct{ Field, Message string }

func (e *FieldError) Error() string { return e.Field + ": " + e.Message }
func (e *FieldError) Unwrap() error { return core.ErrInvalid }

// ErrFromFlags: the app is configured by startup flags and cannot be changed from the UI.
var ErrFromFlags = errors.New("the GitHub App is configured by startup flags; change it there")

// ErrAlreadyConfigured: a GitHub App exists; remove it first.
var ErrAlreadyConfigured = errors.New("a GitHub App is already configured; disconnect it first")

// ManifestRequest is what the admin chose.
type ManifestRequest struct {
	Owner        string `json:"owner"`        // user | organization
	Organization string `json:"organization"` // GitHub organization login (owner organization)
	Name         string `json:"name"`
	Public       bool   `json:"public"`
	// ReturnTo is the panel page to come back to (SafeReturn; settings/git otherwise), so creating
	// the app from the new-service wizard returns to the wizard.
	ReturnTo string `json:"return_to,omitempty"`
	// EnableRunners optionally adds repository administration:write permission and workflow_job
	// webhook event so the app can immediately dispatch Berth self-hosted GitHub Actions runners.
	EnableRunners bool `json:"enable_runners,omitempty"`
}

// ManifestStart is the form the browser posts to GitHub.
type ManifestStart struct {
	ActionURL string          `json:"action_url"` // includes ?state=
	Manifest  json.RawMessage `json:"manifest"`   // the value of the form field "manifest"
	State     string          `json:"state"`
	// FormURL is the panel page that posts the form (the browser goes there).
	FormURL string `json:"form_url"`
}

var appNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,33}$`)

// Validate normalizes r.
func (r *ManifestRequest) Validate() error {
	r.Name = strings.TrimSpace(r.Name)
	r.Organization = strings.TrimSpace(r.Organization)
	switch r.Owner {
	case "", "user":
		r.Owner, r.Organization = "user", ""
	case "organization":
		if !loginRe.MatchString(r.Organization) {
			return &FieldError{"organization", "a GitHub organization name: letters, digits and single hyphens, at most 39 characters"}
		}
	default:
		return &FieldError{"owner", "owner is user or organization"}
	}
	if !appNameRe.MatchString(r.Name) {
		return &FieldError{"name", "1–34 characters: letters, digits, spaces, '.', '_' or '-', starting with a letter or digit"}
	}
	return nil
}

// SettingsStore is the part of store.SystemStore the settings need.
type SettingsStore interface {
	SystemSetting(ctx context.Context, key string) ([]byte, error)
	PutSystemSetting(ctx context.Context, key string, value []byte) error
	DeleteSystemSetting(ctx context.Context, key string) error
}

// Sealer encrypts the app's secrets with the master key (secrets.Box), bound to id.
type Sealer interface {
	Seal(id string, plain []byte) (cipherText, nonce []byte, err error)
	Open(id string, cipherText, nonce []byte) ([]byte, error)
}

type sealed struct {
	C []byte `json:"c"`
	N []byte `json:"n"`
}

// record is the stored app. Secrets are sealed; the record never leaves the panel.
type record struct {
	AppID       int64             `json:"app_id"`
	Slug        string            `json:"slug"`
	Name        string            `json:"name"`
	ClientID    string            `json:"client_id"`
	Owner       string            `json:"owner"`
	OwnerType   string            `json:"owner_type"`
	HTMLURL     string            `json:"html_url"`
	Public      bool              `json:"public"`
	CreatedAt   time.Time         `json:"created_at"`
	CreatedBy   string            `json:"created_by"`
	Permissions map[string]string `json:"permissions"`
	Events      []string          `json:"events"`
	// The panel URLs registered on GitHub, as far as the panel knows.
	WebhookURL  string `json:"webhook_url"`
	SetupURL    string `json:"setup_url"`
	CallbackURL string `json:"callback_url"`

	Key           sealed `json:"private_key"`
	WebhookSecret sealed `json:"webhook_secret"`
	ClientSecret  sealed `json:"client_secret"`
}

// Seal ids (the AAD of the master-key encryption): a sealed value cannot be moved to another
// field.
const (
	sealKey     = "system:github-app|private_key"
	sealWebhook = "system:github-app|webhook_secret"
	sealClient  = "system:github-app|client_secret"
)

// Settings is the GitHub App configuration of the panel: from flags, or created from the UI
// and stored. It keeps App's credentials in step with the stored app.
type Settings struct {
	App    *App
	Store  SettingsStore
	Sealer Sealer
	// FromFlags: the app comes from startup flags (read only in the UI).
	FromFlags bool
	Now       func() time.Time
	Log       *slog.Logger

	mu  sync.Mutex
	rec *record // nil: no stored app
}

func (s *Settings) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Settings) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// Load reads the stored app and installs its credentials, unless flags configure the app.
func (s *Settings) Load(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.Store.SystemSetting(ctx, SettingKey)
	if errors.Is(err, core.ErrNotFound) {
		s.rec = nil
		return nil
	}
	if err != nil {
		return fmt.Errorf("github app setting: %w", err)
	}
	var r record
	if err := json.Unmarshal(b, &r); err != nil {
		return fmt.Errorf("github app setting: %w", err)
	}
	s.rec = &r
	if s.FromFlags {
		s.log().Warn("a GitHub App created from the UI is stored, but startup flags configure another one; the flags win")
		return nil
	}
	c, err := s.open(&r)
	if err != nil {
		return err
	}
	s.App.SetCredentials(c)
	s.log().Info("GitHub App loaded", "app_id", r.AppID, "slug", r.Slug)
	return nil
}

func (s *Settings) open(r *record) (*Credentials, error) {
	pem, err := s.Sealer.Open(sealKey, r.Key.C, r.Key.N)
	if err != nil {
		return nil, fmt.Errorf("github app private key: %w", err)
	}
	defer clear(pem)
	key, err := ParsePrivateKey(pem)
	if err != nil {
		return nil, err
	}
	wh, err := s.Sealer.Open(sealWebhook, r.WebhookSecret.C, r.WebhookSecret.N)
	if err != nil {
		return nil, fmt.Errorf("github webhook secret: %w", err)
	}
	cs, err := s.Sealer.Open(sealClient, r.ClientSecret.C, r.ClientSecret.N)
	if err != nil {
		return nil, fmt.Errorf("github client secret: %w", err)
	}
	return &Credentials{AppID: r.AppID, Slug: r.Slug, PrivateKey: key, WebhookSecret: string(wh), ClientID: r.ClientID, ClientSecret: string(cs)}, nil
}

// Source is "flags", "ui" or "none".
func (s *Settings) Source() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.FromFlags:
		return "flags"
	case s.rec != nil:
		return "ui"
	}
	return "none"
}

// Status is the app as the platform settings show it. It holds no secret.
type Status struct {
	Configured  bool              `json:"configured"`
	Source      string            `json:"source"` // ui | flags | none
	AppID       int64             `json:"app_id,omitempty"`
	Slug        string            `json:"slug,omitempty"`
	Name        string            `json:"name,omitempty"`
	Owner       string            `json:"owner,omitempty"`
	OwnerType   string            `json:"owner_type,omitempty"` // User | Organization
	Public      bool              `json:"public"`
	HTMLURL     string            `json:"html_url,omitempty"`     // the app's public page
	SettingsURL string            `json:"settings_url,omitempty"` // its settings on GitHub
	CreatedAt   *time.Time        `json:"created_at,omitempty"`
	OAuth       bool              `json:"oauth"` // connects verify the GitHub user
	Permissions map[string]string `json:"permissions"`
	Events      []string          `json:"events"`
	// URLs for the current panel URL, and the ones registered on GitHub (ui apps only).
	URLs       URLs  `json:"urls"`
	Registered *URLs `json:"registered,omitempty"`
	// NeedsURLUpdate: the panel URL changed since the app was created or last updated.
	NeedsURLUpdate bool   `json:"needs_url_update"`
	PanelURL       string `json:"panel_url"`
	PublicHTTPS    bool   `json:"public_https"`
	DefaultName    string `json:"default_name"`
	WebURL         string `json:"web_url"` // GitHub's web address
}

// Status describes the app for panel URL base.
func (s *Settings) Status(base string) Status {
	s.mu.Lock()
	rec := s.rec
	s.mu.Unlock()
	st := Status{Configured: s.App.Configured(), Source: "none", URLs: URLsFor(base), PanelURL: strings.TrimRight(base, "/"),
		PublicHTTPS: PublicHTTPS(base), DefaultName: DefaultAppName(base), Permissions: Permissions, Events: Events,
		OAuth: s.App.OAuthReady(), WebURL: s.App.WebURL()}
	switch {
	case s.FromFlags:
		st.Source = "flags"
		st.AppID, st.Slug = s.App.AppID(), s.App.Slug()
		if st.Slug != "" {
			st.HTMLURL = s.App.WebURL() + "/apps/" + url.PathEscape(st.Slug)
		}
	case rec != nil:
		st.Source = "ui"
		st.AppID, st.Slug, st.Name, st.Owner, st.OwnerType, st.Public = rec.AppID, rec.Slug, rec.Name, rec.Owner, rec.OwnerType, rec.Public
		st.HTMLURL = rec.HTMLURL
		if !strings.HasPrefix(st.HTMLURL, s.App.WebURL()+"/") {
			st.HTMLURL = s.App.WebURL() + "/apps/" + url.PathEscape(rec.Slug)
		}
		st.SettingsURL = s.settingsURL(rec)
		t := rec.CreatedAt
		st.CreatedAt = &t
		if rec.Permissions != nil {
			st.Permissions = rec.Permissions
		}
		if rec.Events != nil {
			st.Events = rec.Events
		}
		reg := URLs{Homepage: st.URLs.Homepage, WebhookURL: rec.WebhookURL, SetupURL: rec.SetupURL, CallbackURL: rec.CallbackURL}
		st.Registered = &reg
		st.NeedsURLUpdate = reg.WebhookURL != st.URLs.WebhookURL || reg.SetupURL != st.URLs.SetupURL || reg.CallbackURL != st.URLs.CallbackURL
	}
	return st
}

func (s *Settings) settingsURL(r *record) string {
	if r.OwnerType == "Organization" && loginRe.MatchString(r.Owner) {
		return s.App.WebURL() + "/organizations/" + r.Owner + "/settings/apps/" + url.PathEscape(r.Slug)
	}
	return s.App.WebURL() + "/settings/apps/" + url.PathEscape(r.Slug)
}

// BeginManifest validates req and returns the form for GitHub. returnOrg is the Berth org whose
// settings page the browser comes back to.
func (s *Settings) BeginManifest(base string, req ManifestRequest, userID string, session []byte, returnOrg string) (*ManifestStart, error) {
	if s.FromFlags {
		return nil, ErrFromFlags
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	exists := s.rec != nil
	s.mu.Unlock()
	if exists || s.App.Configured() {
		return nil, ErrAlreadyConfigured
	}
	if len(session) == 0 {
		return nil, ErrState
	}
	u := URLsFor(base)
	perms := make(map[string]string, len(Permissions)+1)
	for k, v := range Permissions {
		perms[k] = v
	}
	events := append([]string(nil), Events...)
	if req.EnableRunners {
		perms["administration"] = "write"
		events = append(events, "workflow_job")
	}
	m := map[string]any{
		"name":                     req.Name,
		"url":                      u.Homepage,
		"description":              "Deploys this account's repositories with Berth: pushes deploy, pull requests get previews.",
		"hook_attributes":          map[string]any{"url": u.WebhookURL, "active": true},
		"redirect_url":             u.RedirectURL,
		"callback_urls":            []string{u.CallbackURL},
		"setup_url":                u.SetupURL,
		"setup_on_update":          true,
		"request_oauth_on_install": false,
		"public":                   req.Public,
		"default_permissions":      perms,
		"default_events":           events,
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	r := req
	action := s.App.WebURL() + "/settings/apps/new"
	if req.Owner == "organization" {
		action = s.App.WebURL() + "/organizations/" + req.Organization + "/settings/apps/new"
	}
	form := &ManifestStart{Manifest: raw}
	ret := ""
	if returnOrg != "" {
		ret = SafeReturn(req.ReturnTo, returnOrg)
	}
	st := s.App.states.issue(Pending{Kind: StateManifest, UserID: userID, Session: session, OrgID: returnOrg, ReturnTo: ret, Manifest: &r, Form: form})
	// The state is only known once issued; the stored form is completed in place (the
	// pointer is shared, nothing reads it before this returns).
	form.State = st
	form.ActionURL = action + "?state=" + url.QueryEscape(st)
	form.FormURL = ManifestFormPath + "?state=" + url.QueryEscape(st)
	out := *form
	return &out, nil
}

// ManifestFormPath serves the page that posts the manifest to GitHub. The SPA's CSP only lets
// forms post to the panel itself, so this page carries its own policy allowing GitHub.
const ManifestFormPath = "/api/v1/github/manifest/form"

// ManifestForm returns the form of a pending manifest flow (not consumed) for its own user and
// session.
func (s *Settings) ManifestForm(state, userID string, session []byte) (*ManifestStart, bool) {
	p, ok := s.App.states.peek(state, userID, session)
	if !ok || p.Kind != StateManifest || p.Form == nil {
		return nil, false
	}
	out := *p.Form
	return &out, true
}

// conversion is GitHub's answer to POST /app-manifests/{code}/conversions.
type conversion struct {
	ID            int64  `json:"id"`
	Slug          string `json:"slug"`
	Name          string `json:"name"`
	HTMLURL       string `json:"html_url"`
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret"`
	WebhookSecret string `json:"webhook_secret"`
	PEM           string `json:"pem"`
	Owner         struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"owner"`
	Permissions map[string]string `json:"permissions"`
	Events      []string          `json:"events"`
	CreatedAt   time.Time         `json:"created_at"`
}

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// CompleteManifest finishes the creation: base is the panel URL the manifest was built for
// (the callback arrives there). can re-checks that the user is still a platform admin. It
// returns the Berth org to send the browser back to.
func (s *Settings) CompleteManifest(ctx context.Context, base, code, state, userID string, session []byte, can func(context.Context) error) (org, returnTo string, err error) {
	p, err := s.App.states.consume(state, StateManifest, userID, session)
	if err != nil {
		return "", "", err
	}
	if err := can(ctx); err != nil {
		return p.OrgID, p.ReturnTo, err
	}
	if s.FromFlags {
		return p.OrgID, p.ReturnTo, ErrFromFlags
	}
	if !codeRe(code) {
		return p.OrgID, p.ReturnTo, ErrState
	}
	s.mu.Lock()
	exists := s.rec != nil
	s.mu.Unlock()
	if exists {
		return p.OrgID, p.ReturnTo, ErrAlreadyConfigured
	}
	var conv conversion
	if err := s.App.do(ctx, http.MethodPost, "/app-manifests/"+code+"/conversions", "", struct{}{}, &conv); err != nil {
		if IsNotFound(err) {
			return p.OrgID, p.ReturnTo, ErrState // expired or used code
		}
		return p.OrgID, p.ReturnTo, err
	}
	if conv.ID <= 0 || !slugRe.MatchString(conv.Slug) || conv.PEM == "" {
		return p.OrgID, p.ReturnTo, &APIError{Status: http.StatusBadGateway, Message: "GitHub returned an incomplete app"}
	}
	key, err := ParsePrivateKey([]byte(conv.PEM))
	if err != nil {
		return p.OrgID, p.ReturnTo, &APIError{Status: http.StatusBadGateway, Message: "GitHub returned an unusable private key"}
	}
	u := URLsFor(base)
	creds := &Credentials{AppID: conv.ID, Slug: conv.Slug, PrivateKey: key, WebhookSecret: conv.WebhookSecret, ClientID: conv.ClientID, ClientSecret: conv.ClientSecret}
	if creds.WebhookSecret == "" {
		// GitHub generates one when the manifest has a webhook; set our own otherwise.
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		creds.WebhookSecret = hex.EncodeToString(b)
		if err := s.App.updateHookConfig(ctx, creds, u.WebhookURL, creds.WebhookSecret); err != nil {
			return p.OrgID, p.ReturnTo, fmt.Errorf("set the webhook secret: %w", err)
		}
	}
	rec := &record{AppID: conv.ID, Slug: conv.Slug, Name: conv.Name, ClientID: conv.ClientID, Owner: conv.Owner.Login,
		OwnerType: conv.Owner.Type, HTMLURL: conv.HTMLURL, CreatedAt: s.now().UTC(), CreatedBy: userID,
		Permissions: conv.Permissions, Events: conv.Events, WebhookURL: u.WebhookURL, SetupURL: u.SetupURL, CallbackURL: u.CallbackURL}
	if p.Manifest != nil {
		rec.Public = p.Manifest.Public
	}
	if rec.Name == "" && p.Manifest != nil {
		rec.Name = p.Manifest.Name
	}
	sort.Strings(rec.Events)
	if err := s.sealInto(rec, []byte(conv.PEM), creds); err != nil {
		return p.OrgID, p.ReturnTo, err
	}
	if err := s.save(ctx, rec); err != nil {
		return p.OrgID, p.ReturnTo, err
	}
	s.App.SetCredentials(creds)
	s.log().Info("GitHub App created from the UI", "app_id", rec.AppID, "slug", rec.Slug, "owner", rec.Owner)
	return p.OrgID, p.ReturnTo, nil
}

func (s *Settings) sealInto(r *record, pem []byte, c *Credentials) error {
	var err error
	if r.Key.C, r.Key.N, err = s.Sealer.Seal(sealKey, pem); err != nil {
		return err
	}
	if r.WebhookSecret.C, r.WebhookSecret.N, err = s.Sealer.Seal(sealWebhook, []byte(c.WebhookSecret)); err != nil {
		return err
	}
	if r.ClientSecret.C, r.ClientSecret.N, err = s.Sealer.Seal(sealClient, []byte(c.ClientSecret)); err != nil {
		return err
	}
	return nil
}

func (s *Settings) save(ctx context.Context, r *record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := s.Store.PutSystemSetting(ctx, SettingKey, b); err != nil {
		return err
	}
	s.mu.Lock()
	s.rec = r
	s.mu.Unlock()
	return nil
}

// Remove forgets the stored app (it stays on GitHub) and turns the integration off. Org
// connections stay recorded; they work again only if the same app comes back.
func (s *Settings) Remove(ctx context.Context) error {
	if s.FromFlags {
		return ErrFromFlags
	}
	s.mu.Lock()
	exists := s.rec != nil
	s.mu.Unlock()
	if !exists {
		return fmt.Errorf("github app: %w", core.ErrNotFound)
	}
	if err := s.Store.DeleteSystemSetting(ctx, SettingKey); err != nil {
		return err
	}
	s.mu.Lock()
	s.rec = nil
	s.mu.Unlock()
	s.App.SetCredentials(nil)
	return nil
}

// UpdateURLs points the app's webhook at base (PATCH /app/hook/config with the app JWT: the
// only app setting GitHub's API can change). The Setup and Callback URLs can only be changed
// on GitHub; confirmManual records that the admin did.
func (s *Settings) UpdateURLs(ctx context.Context, base string, confirmManual bool) error {
	if !s.App.Configured() {
		return ErrNotConfigured
	}
	u := URLsFor(base)
	if err := s.App.updateHookConfig(ctx, s.App.current(), u.WebhookURL, ""); err != nil {
		return err
	}
	s.mu.Lock()
	rec := s.rec
	s.mu.Unlock()
	if s.FromFlags || rec == nil {
		return nil
	}
	cp := *rec
	cp.WebhookURL = u.WebhookURL
	if confirmManual {
		cp.SetupURL, cp.CallbackURL = u.SetupURL, u.CallbackURL
	}
	return s.save(ctx, &cp)
}

// updateHookConfig sets the webhook URL (and the secret, when not empty) of the app c.
func (a *App) updateHookConfig(ctx context.Context, c *Credentials, hookURL, secret string) error {
	tok, err := a.jwtFor(c)
	if err != nil {
		return err
	}
	body := map[string]any{"url": hookURL, "content_type": "json", "insecure_ssl": "0"}
	if secret != "" {
		body["secret"] = secret
	}
	return a.do(ctx, http.MethodPatch, "/app/hook/config", "Bearer "+tok, body, nil)
}
