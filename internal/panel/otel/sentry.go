package otel

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/otelstore"
)

const (
	// MaxSentryBodyBytes bounds one decompressed Sentry envelope or store payload (512 KiB).
	MaxSentryBodyBytes = 512 << 10
	// MaxSentryEventsPerEnvelope bounds extracted error events per envelope.
	MaxSentryEventsPerEnvelope = 20
	// MaxSourceMapUploadFiles bounds one batch upload request.
	MaxSourceMapUploadFiles = 20
	// MaxSentryFramesPerEvent bounds stack frames processed per event.
	MaxSentryFramesPerEvent = 100
	// MaxSentryTagsPerEvent bounds custom tags copied from one Sentry event.
	MaxSentryTagsPerEvent = 64
	// MaxSentryEnvelopeMaps bounds parsed Source Maps cached across one envelope.
	MaxSentryEnvelopeMaps = 8
	// SentryProjectRatePerMin limits authenticated ingestion requests per project per minute.
	SentryProjectRatePerMin = 600
)

// ErrSentryAuthFailed signals an invalid Sentry public key or unknown numeric project ID.
var ErrSentryAuthFailed = errors.New("invalid sentry credentials")

// ErrSentryRateLimited signals that an authenticated Sentry project exceeded its ingest rate limit.
var ErrSentryRateLimited = errors.New("sentry project rate limit exceeded")

// SourceMapUploadFile is one file entry in POST .../otel/sourcemaps.
type SourceMapUploadFile struct {
	Path string `json:"path"`
	Map  string `json:"map"`
}

func (m *Manager) buildSentryDSNView(k *core.OTelSentryKey, includeSecret bool) *core.OTelSentryDSNView {
	if k == nil {
		return &core.OTelSentryDSNView{Enabled: false}
	}
	baseURL := ""
	if m.cfg.PanelURL != nil {
		baseURL = strings.TrimRight(strings.TrimSpace(m.cfg.PanelURL()), "/")
	}
	scheme, host := "https", "panel.local"
	if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
		if u.Scheme == "http" || u.Scheme == "https" {
			scheme = u.Scheme
		}
		host = u.Host
	}
	last4 := k.PublicKey
	if len(last4) > 4 {
		last4 = last4[len(last4)-4:]
	}
	ingestURL := fmt.Sprintf("%s://%s/api/v1/sentry/api/%d/envelope/", scheme, host, k.ProjectNum)
	masked := fmt.Sprintf("%s://****%s@%s/api/v1/sentry/%d", scheme, last4, host, k.ProjectNum)
	created := k.CreatedAt.UTC()
	v := &core.OTelSentryDSNView{
		Enabled:       true,
		ProjectNum:    k.ProjectNum,
		DSNMasked:     masked,
		KeyLast4:      last4,
		IngestURL:     ingestURL,
		EnvironmentID: k.EnvironmentID,
		CreatedAt:     &created,
	}
	if includeSecret {
		v.DSN = fmt.Sprintf("%s://%s@%s/api/v1/sentry/%d", scheme, k.PublicKey, host, k.ProjectNum)
	}
	return v
}

// GetSentryDSN returns the Sentry DSN configuration for (serviceID, envID).
func (m *Manager) GetSentryDSN(ctx context.Context, orgID, serviceID, envID string, includeSecret bool) (*core.OTelSentryDSNView, error) {
	os := m.cfg.Store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	env, err := resolveProjectEnv(ctx, os, svc.ProjectID, envID)
	if err != nil {
		return nil, err
	}
	k, err := os.OTelSentryKey(ctx, svc.ID, env.ID)
	if errors.Is(err, core.ErrNotFound) {
		return &core.OTelSentryDSNView{Enabled: false, EnvironmentID: env.ID}, nil
	}
	if err != nil {
		return nil, err
	}
	return m.buildSentryDSNView(k, includeSecret), nil
}

// CreateOrRotateSentryDSN creates (or rotates) the Sentry DSN for (serviceID, envID).
func (m *Manager) CreateOrRotateSentryDSN(ctx context.Context, orgID, serviceID, envID, userID string) (*core.OTelSentryDSNView, error) {
	os := m.cfg.Store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if svc.Deleting || svc.Platform != "" {
		return nil, core.ErrNotFound
	}
	env, err := resolveProjectEnv(ctx, os, svc.ProjectID, envID)
	if err != nil {
		return nil, err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("generate sentry public key: %w", err)
	}
	k := &core.OTelSentryKey{
		OrgID:         orgID,
		ProjectID:     svc.ProjectID,
		ServiceID:     svc.ID,
		EnvironmentID: env.ID,
		PublicKey:     hex.EncodeToString(raw[:]),
		CreatedBy:     userID,
		CreatedAt:     m.now(),
	}
	if err := os.UpsertOTelSentryKey(ctx, k); err != nil {
		return nil, err
	}
	return m.buildSentryDSNView(k, true), nil
}

// DeleteSentryDSN revokes the Sentry DSN for (serviceID, envID).
func (m *Manager) DeleteSentryDSN(ctx context.Context, orgID, serviceID, envID string) error {
	os := m.cfg.Store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	env, err := resolveProjectEnv(ctx, os, svc.ProjectID, envID)
	if err != nil {
		return err
	}
	return os.DeleteOTelSentryKey(ctx, svc.ID, env.ID)
}

// UploadSourceMaps validates and stores Source Map v3 files in the org's isolated otelstore.
func (m *Manager) UploadSourceMaps(ctx context.Context, orgID, serviceID, release, deploymentID, userID string, files []SourceMapUploadFile) ([]core.OTelSourceMapMeta, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if svc.Deleting || svc.Platform != "" {
		return nil, core.ErrNotFound
	}
	release = strings.TrimSpace(release)
	deploymentID = strings.TrimSpace(deploymentID)
	if deploymentID != "" {
		dep, derr := os.Deployment(ctx, deploymentID)
		if derr != nil || dep.ServiceID != svc.ID {
			return nil, core.ErrNotFound
		}
		if release == "" {
			if dep.CommitSHA != "" {
				release = dep.CommitSHA
			} else {
				release = dep.ID
			}
		}
	}
	if release == "" || len(release) > 128 {
		return nil, &InputError{Field: "release", Message: "release must be 1 to 128 characters (or specify deployment_id)"}
	}
	if len(files) == 0 || len(files) > MaxSourceMapUploadFiles {
		return nil, &InputError{Field: "files", Message: fmt.Sprintf("files must contain 1 to %d source maps", MaxSourceMapUploadFiles)}
	}
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return nil, core.ErrNotFound
	}

	// Enforce per-org OTel storage ceiling before storing large source map blobs.
	settings, serr := m.Settings(ctx)
	if serr != nil {
		settings = core.DefaultOTelPlatform()
	}
	retentionDays := settings.RetentionDays
	if retentionDays <= 0 {
		retentionDays = core.OTelDefaultRetainDay
	}
	maxBytes := int64(settings.MaxStorageMBPerOrg) << 20
	if maxBytes <= 0 {
		maxBytes = int64(core.OTelDefaultMaxMB) << 20
	}
	if usage, uerr := m.cfg.Telemetry.OrgUsage(ctx, org.ID, org.Slug, maxBytes, retentionDays); uerr == nil && usage.TotalBytes >= maxBytes {
		m.schedulePrune(org.ID, org.Slug)
		return nil, &InputError{Field: "files", Message: "organization OpenTelemetry storage limit reached; delete old source maps or increase storage cap"}
	}

	// Validate every file before writing any row so partial un-audited writes never occur.
	for i, f := range files {
		if strings.TrimSpace(f.Path) == "" {
			return nil, &InputError{Field: fmt.Sprintf("files[%d].path", i), Message: "file path is required"}
		}
		if norm := otelstore.NormalizeSourceMapPath(f.Path); norm == "" || len(norm) > 512 {
			return nil, &InputError{Field: fmt.Sprintf("files[%d].path", i), Message: "invalid source map file path"}
		}
		if len(f.Map) == 0 {
			return nil, &InputError{Field: fmt.Sprintf("files[%d].map", i), Message: "source map JSON is required"}
		}
		if _, perr := otelstore.ParseSourceMap([]byte(f.Map)); perr != nil {
			return nil, &InputError{Field: fmt.Sprintf("files[%d].map", i), Message: perr.Error()}
		}
	}

	out := make([]core.OTelSourceMapMeta, 0, len(files))
	now := m.now()
	for i, f := range files {
		meta, err := m.cfg.Telemetry.PutSourceMap(ctx, orgID, org.Slug, svc.ID, release, deploymentID, f.Path, userID, []byte(f.Map), now)
		if err != nil {
			if errors.Is(err, core.ErrInvalid) {
				return nil, &InputError{Field: fmt.Sprintf("files[%d]", i), Message: strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error())}
			}
			return nil, err
		}
		out = append(out, *meta)
	}
	return out, nil
}

// ListSourceMaps returns uploaded Source Map v3 metadata for serviceID.
func (m *Manager) ListSourceMaps(ctx context.Context, orgID, serviceID, release string) ([]core.OTelSourceMapMeta, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return []core.OTelSourceMapMeta{}, nil
	}
	return m.cfg.Telemetry.ListSourceMaps(ctx, orgID, org.Slug, svc.ID, release)
}

// DeleteSourceMap removes one source map belonging to serviceID.
func (m *Manager) DeleteSourceMap(ctx context.Context, orgID, serviceID, id string) error {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return err
	}
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return core.ErrNotFound
	}
	return m.cfg.Telemetry.DeleteSourceMap(ctx, orgID, org.Slug, svc.ID, id)
}

// ---- Sentry Envelope & Legacy Store Ingestion ----

// ParseSentryAuthKey extracts sentry_key from X-Sentry-Auth header or query parameter.
func ParseSentryAuthKey(headerVal, queryKey string) string {
	if q := strings.TrimSpace(queryKey); q != "" {
		return q
	}
	raw := strings.TrimSpace(headerVal)
	if raw == "" {
		return ""
	}
	// Strip leading "Sentry " scheme (case-insensitive).
	if len(raw) >= 7 && strings.EqualFold(raw[:7], "sentry ") {
		raw = strings.TrimSpace(raw[7:])
	}
	for _, part := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), "sentry_key") {
			return strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	return ""
}

func decompressSentryBody(body []byte, contentEncoding string) ([]byte, error) {
	enc := strings.ToLower(strings.TrimSpace(contentEncoding))
	switch enc {
	case "", "identity":
		if len(body) > MaxSentryBodyBytes {
			return nil, errors.New("sentry payload exceeds limit")
		}
		return body, nil
	case "gzip":
		gr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("invalid gzip payload: %w", err)
		}
		defer gr.Close()
		out, err := io.ReadAll(io.LimitReader(gr, MaxSentryBodyBytes+1))
		if err != nil {
			return nil, err
		}
		if len(out) > MaxSentryBodyBytes {
			return nil, errors.New("decompressed sentry payload exceeds limit")
		}
		return out, nil
	case "deflate":
		zr, err := zlib.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("invalid deflate payload: %w", err)
		}
		defer zr.Close()
		out, err := io.ReadAll(io.LimitReader(zr, MaxSentryBodyBytes+1))
		if err != nil {
			return nil, err
		}
		if len(out) > MaxSentryBodyBytes {
			return nil, errors.New("decompressed sentry payload exceeds limit")
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported Content-Encoding %q", enc)
	}
}

func (m *Manager) allowSentryProject(projectNum int64) bool {
	now := m.now()
	m.sentryRateMu.Lock()
	defer m.sentryRateMu.Unlock()
	if m.sentryProjRate == nil {
		m.sentryProjRate = map[int64]svcRateWindow{}
	}
	if len(m.sentryProjRate) > 4096 {
		for k, w := range m.sentryProjRate {
			if now.Sub(w.windowStart) >= time.Minute {
				delete(m.sentryProjRate, k)
			}
		}
	}
	w := m.sentryProjRate[projectNum]
	if w.windowStart.IsZero() || now.Sub(w.windowStart) >= time.Minute {
		m.sentryProjRate[projectNum] = svcRateWindow{windowStart: now, count: 1}
		return true
	}
	if w.count >= SentryProjectRatePerMin {
		return false
	}
	w.count++
	m.sentryProjRate[projectNum] = w
	return true
}

func (m *Manager) authenticateSentryKey(ctx context.Context, projectNum int64, authKey string) (*core.OTelSentryKey, error) {
	if authKey == "" {
		return nil, ErrSentryAuthFailed
	}
	key, err := m.cfg.Store.System().OTelSentryKeyByProjectNum(ctx, projectNum)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, ErrSentryAuthFailed
		}
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(authKey), []byte(key.PublicKey)) != 1 {
		return nil, ErrSentryAuthFailed
	}
	return key, nil
}

// IngestSentryPayload authenticates and ingests either a Sentry Envelope (envelope=true)
// or a legacy Sentry /store/ JSON event (envelope=false) into the org's isolated otelstore.
func (m *Manager) IngestSentryPayload(ctx context.Context, projectNum int64, authKey string, body []byte, contentEncoding string, envelope bool) (string, error) {
	if m.cfg.Store == nil || m.cfg.Telemetry == nil {
		return "", core.ErrNotFound
	}

	var (
		key             *core.OTelSentryKey
		raw             []byte
		envelopeEventID string
		events          []sentryEventPayload
		err             error
	)

	// Authenticate before decompressing/parsing whenever authKey is supplied via header/query
	// (always required on /store/). For browser sendBeacon envelopes carrying DSN in the first
	// line only, decompress and inspect only the bounded envelope header line before parsing items.
	if !envelope || authKey != "" {
		key, err = m.authenticateSentryKey(ctx, projectNum, authKey)
		if err != nil {
			return "", err
		}
		if !m.allowSentryProject(projectNum) {
			return "", ErrSentryRateLimited
		}
		raw, err = decompressSentryBody(body, contentEncoding)
		if err != nil {
			return "", &InputError{Field: "body", Message: err.Error()}
		}
		if envelope {
			envelopeEventID, _, events, err = parseSentryEnvelope(raw)
			if err != nil {
				return "", &InputError{Field: "body", Message: err.Error()}
			}
		} else {
			var ev sentryEventPayload
			if err := json.Unmarshal(bytes.TrimSpace(raw), &ev); err != nil {
				return "", &InputError{Field: "body", Message: "invalid Sentry event JSON"}
			}
			envelopeEventID = ev.EventID
			events = []sentryEventPayload{ev}
		}
	} else {
		raw, err = decompressSentryBody(body, contentEncoding)
		if err != nil {
			return "", &InputError{Field: "body", Message: err.Error()}
		}
		hdrID, dsnKey, nextPos, herr := parseSentryEnvelopeHeader(raw)
		if herr != nil {
			return "", &InputError{Field: "body", Message: herr.Error()}
		}
		key, err = m.authenticateSentryKey(ctx, projectNum, dsnKey)
		if err != nil {
			return "", err
		}
		if !m.allowSentryProject(projectNum) {
			return "", ErrSentryRateLimited
		}
		envelopeEventID, events, err = parseSentryEnvelopeItems(raw, nextPos, hdrID)
		if err != nil {
			return "", &InputError{Field: "body", Message: err.Error()}
		}
	}

	// Resolve org, service, and environment authoritatively via org-scoped store.
	os := m.cfg.Store.Org(key.OrgID)
	org, err := os.Get(ctx)
	if err != nil || !validOrgSlug(org.Slug) {
		return "", ErrSentryAuthFailed
	}
	svc, err := os.Service(ctx, key.ServiceID)
	if err != nil || svc.Deleting || svc.Platform != "" {
		return "", ErrSentryAuthFailed
	}
	env, err := os.Environment(ctx, key.EnvironmentID)
	if err != nil || env.Status == core.EnvDeleted {
		return "", ErrSentryAuthFailed
	}

	if envelopeEventID == "" {
		var rnd [16]byte
		_, _ = rand.Read(rnd[:])
		envelopeEventID = hex.EncodeToString(rnd[:])
	}
	if len(events) == 0 {
		// Session / client_report / transaction envelopes are accepted as no-ops so SDKs do not retry.
		return envelopeEventID, nil
	}

	// Respect per-org OTel storage ceiling.
	settings, serr := m.Settings(ctx)
	if serr != nil {
		settings = core.DefaultOTelPlatform()
	}
	retentionDays := settings.RetentionDays
	if retentionDays <= 0 {
		retentionDays = core.OTelDefaultRetainDay
	}
	maxBytes := int64(settings.MaxStorageMBPerOrg) << 20
	if maxBytes <= 0 {
		maxBytes = int64(core.OTelDefaultMaxMB) << 20
	}
	if usage, uerr := m.cfg.Telemetry.OrgUsage(ctx, org.ID, org.Slug, maxBytes, retentionDays); uerr == nil && usage.TotalBytes >= maxBytes {
		m.schedulePrune(org.ID, org.Slug)
		return envelopeEventID, nil
	}

	var liveDepID, liveSHA string
	var liveDepAt int64
	if live, lerr := os.LiveDeployment(ctx, svc.ID, env.ID); lerr == nil && live != nil {
		liveDepID = live.ID
		liveSHA = live.CommitSHA
		if !live.CreatedAt.IsZero() {
			liveDepAt = live.CreatedAt.UTC().UnixNano()
		}
	}

	now := m.now()
	// Share one bounded Source Map cache across all events in this envelope to cap RAM & CPU.
	envelopeMaps := map[string]*otelstore.SourceMap{}
	// Different frame paths can name one stored map; the memo makes that one decode.
	mapCtx := otelstore.WithSourceMapMemo(ctx)
	var converted []otelstore.ExternalErrorInput
	for _, ev := range events {
		if len(converted) >= MaxSentryEventsPerEnvelope {
			break
		}
		ext, ok := m.convertSentryEvent(mapCtx, org.ID, org.Slug, svc, env, liveDepID, liveSHA, liveDepAt, ev, now, envelopeMaps)
		if ok {
			converted = append(converted, ext)
		}
	}
	if len(converted) > 0 {
		if _, err := m.cfg.Telemetry.IngestExternalErrors(ctx, org.ID, org.Slug, converted, now); err != nil {
			return "", err
		}
	}
	return envelopeEventID, nil
}

type sentryEnvelopeHeader struct {
	EventID string `json:"event_id"`
	DSN     string `json:"dsn"`
}

type sentryItemHeader struct {
	Type   string `json:"type"`
	Length *int   `json:"length"`
}

type sentryEventPayload struct {
	EventID     string          `json:"event_id"`
	Timestamp   json.RawMessage `json:"timestamp"`
	Level       string          `json:"level"`
	Platform    string          `json:"platform"`
	Release     string          `json:"release"`
	Environment string          `json:"environment"`
	Transaction string          `json:"transaction"`
	Culprit     string          `json:"culprit"`
	Message     json.RawMessage `json:"message"`
	LogEntry    *struct {
		Formatted string `json:"formatted"`
		Message   string `json:"message"`
	} `json:"logentry"`
	Exception *struct {
		Values []sentryExceptionValue `json:"values"`
	} `json:"exception"`
	Request *struct {
		URL    string `json:"url"`
		Method string `json:"method"`
	} `json:"request"`
	User *struct {
		ID       json.RawMessage `json:"id"`
		Username string          `json:"username"`
		Email    string          `json:"email"`
	} `json:"user"`
	Breadcrumbs json.RawMessage `json:"breadcrumbs"`
	Tags        map[string]any  `json:"tags"`
	Contexts    map[string]any  `json:"contexts"`
}

type sentryExceptionValue struct {
	Type       string `json:"type"`
	Value      string `json:"value"`
	Module     string `json:"module"`
	Stacktrace *struct {
		Frames []sentryStackFrame `json:"frames"`
	} `json:"stacktrace"`
}

type sentryStackFrame struct {
	Filename string `json:"filename"`
	AbsPath  string `json:"abs_path"`
	Function string `json:"function"`
	Module   string `json:"module"`
	LineNo   int    `json:"lineno"`
	ColNo    int    `json:"colno"`
	InApp    *bool  `json:"in_app"`
}

func parseSentryEnvelopeHeader(raw []byte) (eventID, dsnKey string, nextPos int, err error) {
	line, next := readEnvelopeLine(raw, 0)
	if len(line) == 0 {
		return "", "", 0, errors.New("empty sentry envelope")
	}
	if len(line) > 4096 {
		return "", "", 0, errors.New("sentry envelope header too large")
	}
	var hdr sentryEnvelopeHeader
	if err := json.Unmarshal(line, &hdr); err != nil {
		return "", "", 0, errors.New("invalid sentry envelope header")
	}
	eventID = strings.TrimSpace(hdr.EventID)
	if hdr.DSN != "" {
		if u, uerr := url.Parse(strings.TrimSpace(hdr.DSN)); uerr == nil && u.User != nil {
			dsnKey = u.User.Username()
		}
	}
	return eventID, dsnKey, next, nil
}

func parseSentryEnvelope(raw []byte) (eventID, dsnKey string, events []sentryEventPayload, err error) {
	hdrID, dsnKey, next, err := parseSentryEnvelopeHeader(raw)
	if err != nil {
		return "", "", nil, err
	}
	eventID, events, err = parseSentryEnvelopeItems(raw, next, hdrID)
	return eventID, dsnKey, events, err
}

func parseSentryEnvelopeItems(raw []byte, pos int, eventID string) (string, []sentryEventPayload, error) {
	n := len(raw)
	var events []sentryEventPayload

	for pos < n {
		// Skip blank separator lines between items.
		for pos < n && (raw[pos] == '\n' || raw[pos] == '\r') {
			pos++
		}
		if pos >= n {
			break
		}
		itemLine, afterHdr := readEnvelopeLine(raw, pos)
		if len(itemLine) == 0 {
			break
		}
		var ih sentryItemHeader
		if err := json.Unmarshal(itemLine, &ih); err != nil {
			return "", nil, errors.New("invalid sentry envelope item header")
		}
		pos = afterHdr

		var payload []byte
		if ih.Length != nil {
			// Check *ih.Length > n-pos (NOT pos+*ih.Length > n) to prevent signed integer overflow panic.
			if *ih.Length < 0 || *ih.Length > n-pos {
				return "", nil, errors.New("sentry envelope item length out of bounds")
			}
			payload = raw[pos : pos+*ih.Length]
			pos += *ih.Length
		} else {
			payload, pos = readEnvelopeLine(raw, pos)
		}

		if strings.EqualFold(strings.TrimSpace(ih.Type), "event") && len(bytes.TrimSpace(payload)) > 0 {
			var ev sentryEventPayload
			if err := json.Unmarshal(payload, &ev); err != nil {
				continue
			}
			if eventID == "" && ev.EventID != "" {
				eventID = strings.TrimSpace(ev.EventID)
			}
			events = append(events, ev)
			if len(events) >= MaxSentryEventsPerEnvelope {
				break
			}
		}
	}
	return eventID, events, nil
}

func readEnvelopeLine(b []byte, start int) ([]byte, int) {
	if start >= len(b) {
		return nil, len(b)
	}
	if idx := bytes.IndexByte(b[start:], '\n'); idx >= 0 {
		line := bytes.TrimSuffix(b[start:start+idx], []byte{'\r'})
		return line, start + idx + 1
	}
	return bytes.TrimSuffix(b[start:], []byte{'\r'}), len(b)
}

func (m *Manager) convertSentryEvent(
	ctx context.Context,
	orgID, orgSlug string,
	svc *core.Service,
	env *core.Environment,
	liveDepID, liveSHA string,
	liveDepAt int64,
	ev sentryEventPayload,
	now time.Time,
	smCache map[string]*otelstore.SourceMap,
) (otelstore.ExternalErrorInput, bool) {
	errType := ""
	message := ""
	stack := ""

	relKey := strings.TrimSpace(ev.Release)
	releases := []string{relKey, liveSHA, liveDepID}
	if smCache == nil {
		smCache = map[string]*otelstore.SourceMap{}
	}
	lookupMap := func(filePath string) *otelstore.SourceMap {
		norm := otelstore.NormalizeSourceMapPath(filePath)
		if norm == "" {
			return nil
		}
		ck := relKey + "\x00" + norm
		if sm, ok := smCache[ck]; ok {
			return sm
		}
		if len(smCache) >= MaxSentryEnvelopeMaps {
			return nil
		}
		sm, _ := m.cfg.Telemetry.LookupSourceMap(ctx, orgID, orgSlug, svc.ID, releases, norm)
		smCache[ck] = sm
		return sm
	}

	if ev.Exception != nil && len(ev.Exception.Values) > 0 {
		// Sentry places chained exceptions outermost-first; the last entry is the primary exception.
		primary := ev.Exception.Values[len(ev.Exception.Values)-1]
		errType = strings.TrimSpace(primary.Type)
		message = strings.TrimSpace(primary.Value)
		if primary.Stacktrace != nil && len(primary.Stacktrace.Frames) > 0 {
			stack = formatSentryStack(primary.Type, primary.Value, primary.Stacktrace.Frames, lookupMap)
		}
	}
	if message == "" && ev.LogEntry != nil {
		message = strings.TrimSpace(ev.LogEntry.Formatted)
		if message == "" {
			message = strings.TrimSpace(ev.LogEntry.Message)
		}
	}
	if message == "" && len(ev.Message) > 0 {
		var s string
		if json.Unmarshal(ev.Message, &s) == nil {
			message = strings.TrimSpace(s)
		} else {
			var obj struct {
				Formatted string `json:"formatted"`
				Message   string `json:"message"`
			}
			if json.Unmarshal(ev.Message, &obj) == nil {
				message = strings.TrimSpace(obj.Formatted)
				if message == "" {
					message = strings.TrimSpace(obj.Message)
				}
			}
		}
	}
	if errType == "" {
		if lvl := strings.TrimSpace(ev.Level); lvl != "" {
			r, sz := utf8.DecodeRuneInString(lvl)
			if r != utf8.RuneError && sz > 0 {
				errType = string(unicode.ToUpper(r)) + strings.ToLower(lvl[sz:])
			} else {
				errType = "Error"
			}
		} else {
			errType = "Error"
		}
	}
	if message == "" && stack == "" {
		return otelstore.ExternalErrorInput{}, false
	}
	if message == "" {
		message = errType
	}

	route := sanitizeSentryRoute(ev)
	traceID, spanID := extractSentryTrace(ev.Contexts)
	attrs := map[string]string{
		"berth.ingest": "sentry",
	}
	if ev.Platform != "" {
		attrs["sentry.platform"] = ev.Platform
	}
	if ev.Release != "" {
		attrs["service.version"] = ev.Release
	}
	if ev.Environment != "" {
		attrs["deployment.environment"] = ev.Environment
	}
	if ev.Level != "" {
		attrs["sentry.level"] = ev.Level
	}
	if ev.EventID != "" {
		attrs["sentry.event_id"] = ev.EventID
	}
	if ctxVal := formatSentryContext(ev.Contexts, "browser"); ctxVal != "" {
		attrs["sentry.browser"] = ctxVal
	}
	if ctxVal := formatSentryContext(ev.Contexts, "os"); ctxVal != "" {
		attrs["sentry.os"] = ctxVal
	}
	if ctxVal := formatSentryContext(ev.Contexts, "runtime"); ctxVal != "" {
		attrs["sentry.runtime"] = ctxVal
	}
	if ev.User != nil {
		if u := parseSentryUserID(ev.User.ID); u != "" {
			attrs["sentry.user"] = trimMax(u, 64)
		} else if u := strings.TrimSpace(ev.User.Username); u != "" {
			attrs["sentry.user"] = trimMax(u, 64)
		} else if e := maskSentryEmail(ev.User.Email); e != "" {
			attrs["sentry.user"] = trimMax(e, 80)
		}
	}
	if bc := extractSentryBreadcrumbs(ev.Breadcrumbs); bc != "" {
		attrs["berth.breadcrumbs"] = bc
	}
	tagCount := 0
	for k, v := range ev.Tags {
		if tagCount >= MaxSentryTagsPerEvent {
			break
		}
		kt := strings.TrimSpace(k)
		if kt == "" || len(kt) > 64 || core.LogSecretName(kt) {
			continue
		}
		sv := strings.TrimSpace(fmt.Sprint(v))
		if sv == "" {
			continue
		}
		attrs["tag."+kt] = trimMax(stripURLSecrets(sv), 256)
		tagCount++
	}

	tsMs := parseSentryTimestampMS(ev.Timestamp, now)
	commitSHA := liveSHA
	if commitSHA == "" {
		commitSHA = strings.TrimSpace(ev.Release)
	}
	return otelstore.ExternalErrorInput{
		ProjectID:           svc.ProjectID,
		ServiceID:           svc.ID,
		EnvironmentID:       env.ID,
		DeploymentID:        liveDepID,
		DeploymentCreatedAt: liveDepAt,
		CommitSHA:           commitSHA,
		TraceID:             traceID,
		SpanID:              spanID,
		TimestampMS:         tsMs,
		ErrorType:           errType,
		Message:             message,
		Stacktrace:          stack,
		Route:               route,
		SpanName:            strings.TrimSpace(ev.Transaction),
		Attributes:          attrs,
	}, true
}

// formatSentryStack converts Sentry's oldest-first frame list into standard innermost-first
// stacktrace lines, applying Source Map v3 symbolication whenever a matching map exists.
func formatSentryStack(errType, errVal string, frames []sentryStackFrame, lookup func(string) *otelstore.SourceMap) string {
	var b strings.Builder
	if errType != "" || errVal != "" {
		if errType != "" && errVal != "" {
			b.WriteString(errType)
			b.WriteString(": ")
			b.WriteString(errVal)
		} else if errType != "" {
			b.WriteString(errType)
		} else {
			b.WriteString(errVal)
		}
		b.WriteByte('\n')
	}
	// Sentry frames are ordered oldest -> newest (innermost culprit last); reverse so top frame is culprit.
	startIdx := len(frames) - 1
	minIdx := 0
	if len(frames) > MaxSentryFramesPerEvent {
		minIdx = len(frames) - MaxSentryFramesPerEvent
	}
	for i := startIdx; i >= minIdx; i-- {
		f := frames[i]
		file := strings.TrimSpace(f.AbsPath)
		if file == "" {
			file = strings.TrimSpace(f.Filename)
		}
		if file == "" {
			file = strings.TrimSpace(f.Module)
		}
		fn := strings.TrimSpace(f.Function)
		ln, col := f.LineNo, f.ColNo

		// Attempt Source Map v3 symbolication on frames with line + column coordinates.
		if file != "" && ln > 0 && col > 0 && lookup != nil {
			if sm := lookup(file); sm != nil {
				if loc, ok := sm.Lookup(ln, col); ok {
					file = loc.Source
					ln = loc.Line
					col = loc.Column
					if loc.Name != "" {
						fn = loc.Name
					}
				}
			}
		}

		// Strip userinfo credentials, query strings, and fragments from frame URLs.
		file = stripURLSecrets(file)
		b.WriteString("    at ")
		if fn != "" {
			b.WriteString(fn)
			if file != "" {
				b.WriteString(" (")
				writeFilePos(&b, file, ln, col)
				b.WriteByte(')')
			}
		} else if file != "" {
			writeFilePos(&b, file, ln, col)
		} else {
			b.WriteString("<anonymous>")
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func writeFilePos(b *strings.Builder, file string, ln, col int) {
	b.WriteString(file)
	if ln > 0 {
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(ln))
		if col > 0 {
			b.WriteByte(':')
			b.WriteString(strconv.Itoa(col))
		}
	}
}

func stripURLSecrets(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Scheme != "" {
			u.User = nil
			u.RawQuery = ""
			u.Fragment = ""
			return u.String()
		}
	}
	if idx := strings.IndexAny(s, "?#"); idx >= 0 {
		s = s[:idx]
	}
	return s
}

func parseSentryUserID(raw json.RawMessage) string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(t, &s) == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(t))
	dec.UseNumber()
	if dec.Decode(&n) == nil {
		return strings.TrimSpace(n.String())
	}
	return ""
}

func sanitizeSentryRoute(ev sentryEventPayload) string {
	if tx := strings.TrimSpace(ev.Transaction); tx != "" {
		return stripURLSecrets(tx)
	}
	if ev.Request != nil && strings.TrimSpace(ev.Request.URL) != "" {
		rawURL := strings.TrimSpace(ev.Request.URL)
		pathOnly := stripURLSecrets(rawURL)
		if u, err := url.Parse(rawURL); err == nil && (u.Path != "" || u.Host != "") {
			if u.Path != "" {
				pathOnly = u.Path
			} else {
				pathOnly = "/"
			}
		}
		if m := strings.ToUpper(strings.TrimSpace(ev.Request.Method)); m != "" {
			return m + " " + pathOnly
		}
		return pathOnly
	}
	return stripURLSecrets(ev.Culprit)
}

func extractSentryTrace(contexts map[string]any) (traceID, spanID string) {
	if contexts == nil {
		return "", ""
	}
	tr, ok := contexts["trace"].(map[string]any)
	if !ok {
		return "", ""
	}
	if v, ok := tr["trace_id"].(string); ok && validTraceID(strings.ToLower(strings.TrimSpace(v))) {
		traceID = strings.ToLower(strings.TrimSpace(v))
	}
	if v, ok := tr["span_id"].(string); ok {
		s := strings.ToLower(strings.TrimSpace(v))
		if len(s) == 16 {
			spanID = s
		}
	}
	return traceID, spanID
}

// Valid epoch window for Sentry timestamps: 2000-01-01 .. 2100-01-01 UTC (in ms).
const (
	minSentryEpochMS int64 = 946_684_800_000
	maxSentryEpochMS int64 = 4_102_444_800_000
)

func parseSentryTimestampMS(raw json.RawMessage, fallback time.Time) int64 {
	fb := int64(0)
	if !fallback.IsZero() {
		fb = fallback.UTC().UnixMilli()
	}
	if len(raw) == 0 {
		return fb
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil && f >= 946_684_800 && f <= 4_102_444_800_000 {
		ms := int64(f * 1000)
		if f >= 1e11 {
			// Already milliseconds (some clients/proxies emit ms instead of seconds).
			ms = int64(f)
		}
		if ms >= minSentryEpochMS && ms <= maxSentryEpochMS {
			return ms
		}
		return fb
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s)); err == nil {
			ms := t.UTC().UnixMilli()
			if ms >= minSentryEpochMS && ms <= maxSentryEpochMS {
				return ms
			}
		}
	}
	return fb
}

type sentryBreadcrumbIn struct {
	Timestamp json.RawMessage `json:"timestamp"`
	Type      string          `json:"type"`
	Category  string          `json:"category"`
	Level     string          `json:"level"`
	Message   string          `json:"message"`
	Data      map[string]any  `json:"data"`
}

type sanitizedBreadcrumb struct {
	TS   int64             `json:"ts,omitempty"`
	Type string            `json:"type,omitempty"`
	Cat  string            `json:"cat,omitempty"`
	Lvl  string            `json:"lvl,omitempty"`
	Msg  string            `json:"msg,omitempty"`
	Data map[string]string `json:"data,omitempty"`
}

// extractSentryBreadcrumbs extracts up to the latest 15 breadcrumbs, sanitizing messages and
// stripping query strings / sensitive keys, and caps serialized JSON at 3072 bytes cleanly.
func extractSentryBreadcrumbs(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var list []sentryBreadcrumbIn
	if trimmed[0] == '{' {
		var wrap struct {
			Values []sentryBreadcrumbIn `json:"values"`
		}
		if json.Unmarshal(trimmed, &wrap) != nil {
			return ""
		}
		list = wrap.Values
	} else if trimmed[0] == '[' {
		if json.Unmarshal(trimmed, &list) != nil {
			return ""
		}
	} else {
		return ""
	}
	if len(list) == 0 {
		return ""
	}
	if len(list) > 15 {
		list = list[len(list)-15:]
	}
	safeKeys := map[string]bool{"method": true, "status_code": true, "url": true, "from": true, "to": true, "reason": true}
	out := make([]sanitizedBreadcrumb, 0, len(list))
	for _, b := range list {
		item := sanitizedBreadcrumb{
			Type: trimMax(strings.TrimSpace(b.Type), 32),
			Cat:  trimMax(strings.TrimSpace(b.Category), 48),
			Lvl:  trimMax(strings.TrimSpace(b.Level), 16),
			Msg:  trimMax(stripURLSecrets(b.Message), 200),
		}
		if len(b.Timestamp) > 0 {
			if ts := parseSentryTimestampMS(b.Timestamp, time.Time{}); ts > 0 {
				item.TS = ts
			}
		}
		if len(b.Data) > 0 {
			dm := map[string]string{}
			for k, v := range b.Data {
				kl := strings.ToLower(strings.TrimSpace(k))
				if !safeKeys[kl] || v == nil {
					continue
				}
				sv := strings.TrimSpace(fmt.Sprint(v))
				if kl == "url" || kl == "from" || kl == "to" {
					sv = stripURLSecrets(sv)
				}
				if sv != "" {
					dm[kl] = trimMax(sv, 128)
				}
			}
			if len(dm) > 0 {
				item.Data = dm
			}
		}
		if item.Cat == "" && item.Msg == "" && len(item.Data) == 0 {
			continue
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return ""
	}
	const maxBytes = 3072
	for len(out) > 0 {
		b, err := json.Marshal(out)
		if err == nil && len(b) <= maxBytes {
			return string(b)
		}
		out = out[1:] // drop oldest breadcrumb to stay cleanly within budget
	}
	return ""
}

func formatSentryContext(contexts map[string]any, key string) string {
	if contexts == nil {
		return ""
	}
	m, ok := contexts[key].(map[string]any)
	if !ok {
		return ""
	}
	name, _ := m["name"].(string)
	ver, _ := m["version"].(string)
	name, ver = strings.TrimSpace(name), strings.TrimSpace(ver)
	if name == "" {
		return ""
	}
	if ver != "" {
		return trimMax(name+" "+ver, 80)
	}
	return trimMax(name, 80)
}

func maskSentryEmail(raw string) string {
	e := strings.TrimSpace(raw)
	local, dom, ok := strings.Cut(e, "@")
	if !ok || local == "" || dom == "" {
		return ""
	}
	if len(local) <= 2 {
		return local[:1] + "*@" + dom
	}
	return local[:2] + "***@" + dom
}

func trimMax(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
