package logdrains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// Limits on a drain's configuration.
const (
	MaxHeaders     = 16
	maxHeaderValue = 4096
	maxDrainsOrg   = 10
)

// HeaderInput is one custom header. On update a nil Value keeps the saved value of the same
// name; headers left out are removed.
type HeaderInput struct {
	Name  string  `json:"name"`
	Value *string `json:"value"`
}

// Input creates or updates a drain.
type Input struct {
	Name             string        `json:"name"`
	Protocol         string        `json:"protocol"`
	Endpoint         string        `json:"endpoint"`
	Headers          []HeaderInput `json:"headers"`
	ProjectIDs       []string      `json:"project_ids"`
	IncludeBuildLogs bool          `json:"include_build_logs"`
	Enabled          *bool         `json:"enabled"`
}

// View is a drain as the API returns it: metadata, header names and last4, and status.
type View struct {
	core.LogDrain
	Status core.LogDrainStatus `json:"status"`
}

// Headers a drain may not set: the exporter owns them, or they would change how the request
// is routed or framed.
var reservedHeaders = []string{
	"host", "content-type", "content-length", "content-encoding", "transfer-encoding", "connection", "upgrade",
	"te", "trailer", "keep-alive", "user-agent", "expect", "proxy-authorization", "proxy-connection", "cookie",
	"grpc-encoding", "grpc-accept-encoding", "grpc-timeout", "grpc-message", "grpc-status",
}

func validHeaderName(n string) bool {
	if n == "" || len(n) > 128 {
		return false
	}
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", c)) {
			return false
		}
	}
	return true
}

func validHeaderValue(v string) bool {
	if v == "" || len(v) > maxHeaderValue || !utf8.ValidString(v) {
		return false
	}
	for _, c := range v {
		if c != '\t' && (c < 0x20 || c == 0x7f) {
			return false
		}
	}
	return true
}

func (in *Input) normalize() error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || utf8.RuneCountInString(in.Name) > 64 || strings.ContainsFunc(in.Name, unicode.IsControl) {
		return &InputError{Field: "name", Message: "name must be 1 to 64 characters without control characters"}
	}
	if in.Protocol == "" {
		in.Protocol = core.LogDrainHTTP
	}
	if in.Protocol != core.LogDrainHTTP && in.Protocol != core.LogDrainGRPC {
		return &InputError{Field: "protocol", Message: "protocol must be http or grpc"}
	}
	if len(in.Headers) > MaxHeaders {
		return &InputError{Field: "headers", Message: fmt.Sprintf("at most %d headers", MaxHeaders)}
	}
	seen := map[string]bool{}
	for i, h := range in.Headers {
		f := "headers[" + strconv.Itoa(i) + "]"
		in.Headers[i].Name = strings.TrimSpace(h.Name)
		n := strings.ToLower(in.Headers[i].Name)
		if !validHeaderName(n) {
			return &InputError{Field: f + ".name", Message: "header names are HTTP tokens of at most 128 characters"}
		}
		if slices.Contains(reservedHeaders, n) || strings.HasPrefix(n, "grpc-") || strings.HasPrefix(n, "proxy-") {
			return &InputError{Field: f + ".name", Message: "this header is set by Berth and cannot be configured"}
		}
		if seen[n] {
			return &InputError{Field: f + ".name", Message: "header names must be unique"}
		}
		seen[n] = true
		if h.Value != nil && !validHeaderValue(*h.Value) {
			return &InputError{Field: f + ".value", Message: "header values must be 1 to 4096 characters without line breaks or control characters"}
		}
	}
	if len(in.ProjectIDs) > 100 {
		return &InputError{Field: "project_ids", Message: "at most 100 projects"}
	}
	slices.Sort(in.ProjectIDs)
	in.ProjectIDs = slices.Compact(in.ProjectIDs)
	return nil
}

func (m *Manager) seal(ctx context.Context, org, id string, values map[string]string) (store.SealedSecret, []core.LogDrainHeader, error) {
	meta := []core.LogDrainHeader{}
	if len(values) == 0 {
		return store.SealedSecret{}, meta, nil
	}
	if m.cfg.Box == nil {
		return store.SealedSecret{}, nil, fmt.Errorf("log drain headers: no secrets box")
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return store.SealedSecret{}, nil, err
	}
	c, n, err := m.cfg.Box.SealOrgSecret(ctx, org, HeaderPurpose, id, raw)
	if err != nil {
		return store.SealedSecret{}, nil, fmt.Errorf("seal log drain headers: %w", err)
	}
	for k, v := range values {
		meta = append(meta, core.LogDrainHeader{Name: k, Last4: secrets.Last4(v)})
	}
	slices.SortFunc(meta, func(a, b core.LogDrainHeader) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return store.SealedSecret{Cipher: c, Nonce: n}, meta, nil
}

// checkProjects refuses a scope that names a project that is not the org's.
func checkProjects(ctx context.Context, os store.OrgStore, ids []string) error {
	for _, id := range ids {
		if _, err := os.Project(ctx, id); err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return &InputError{Field: "project_ids", Message: "unknown project " + strconv.Quote(id)}
			}
			return err
		}
	}
	return nil
}

// List returns the org's drains with their status.
func (m *Manager) List(ctx context.Context, os store.OrgStore) ([]View, error) {
	ds, err := os.LogDrains(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]View, 0, len(ds))
	for _, d := range ds {
		out = append(out, View{LogDrain: d, Status: m.Status(d)})
	}
	return out, nil
}

// Get returns one drain of the org.
func (m *Manager) Get(ctx context.Context, os store.OrgStore, id string) (*View, error) {
	d, err := os.LogDrain(ctx, id)
	if err != nil {
		return nil, err
	}
	return &View{LogDrain: *d, Status: m.Status(*d)}, nil
}

// Create validates, checks the endpoint's addresses, seals the headers and stores the drain.
func (m *Manager) Create(ctx context.Context, os store.OrgStore, in Input, userID string) (*View, error) {
	if err := in.normalize(); err != nil {
		return nil, err
	}
	e, err := parseEndpoint(in.Protocol, in.Endpoint)
	if err != nil {
		return nil, err
	}
	if err := m.checkHost(ctx, e); err != nil {
		return nil, err
	}
	if err := checkProjects(ctx, os, in.ProjectIDs); err != nil {
		return nil, err
	}
	existing, err := os.LogDrains(ctx)
	if err != nil {
		return nil, err
	}
	if len(existing) >= maxDrainsOrg {
		return nil, &InputError{Field: "name", Message: fmt.Sprintf("an organization can have at most %d log drains", maxDrainsOrg)}
	}
	values := map[string]string{}
	for i, h := range in.Headers {
		if h.Value == nil {
			return nil, &InputError{Field: "headers[" + strconv.Itoa(i) + "].value", Message: "a new header needs a value"}
		}
		values[h.Name] = *h.Value
	}
	d := &core.LogDrain{ID: ids.New("ldr"), Name: in.Name, Protocol: in.Protocol, Endpoint: e.url.String(),
		ProjectIDs: in.ProjectIDs, IncludeBuildLogs: in.IncludeBuildLogs, Enabled: in.Enabled == nil || *in.Enabled,
		CreatedBy: userID, CreatedAt: m.cfg.Now().UTC()}
	if d.ProjectIDs == nil {
		d.ProjectIDs = []string{}
	}
	sealed, meta, err := m.seal(ctx, os.OrgID(), d.ID, values)
	if err != nil {
		return nil, err
	}
	d.Headers = meta
	if err := os.CreateLogDrain(ctx, d, sealed); err != nil {
		return nil, err
	}
	if err := m.reloadRetry(ctx, os.OrgID()); err != nil {
		return nil, err
	}
	return &View{LogDrain: *d, Status: m.Status(*d)}, nil
}

func origin(e *endpoint) string { return e.url.Scheme + "://" + strings.ToLower(e.host) }

// Update applies in to an existing drain. A header without a value keeps its saved value, but
// only while the endpoint's origin stays the same: saved credentials are never sent to a host
// they were not entered for.
func (m *Manager) Update(ctx context.Context, os store.OrgStore, id string, in Input) (*View, error) {
	cur, err := os.LogDrain(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := in.normalize(); err != nil {
		return nil, err
	}
	e, err := parseEndpoint(in.Protocol, in.Endpoint)
	if err != nil {
		return nil, err
	}
	if err := m.checkHost(ctx, e); err != nil {
		return nil, err
	}
	if err := checkProjects(ctx, os, in.ProjectIDs); err != nil {
		return nil, err
	}
	old, err := parseEndpoint(cur.Protocol, cur.Endpoint)
	sameOrigin := err == nil && origin(old) == origin(e) && cur.Protocol == in.Protocol
	saved := map[string]string{}
	keepsAny := slices.ContainsFunc(in.Headers, func(h HeaderInput) bool { return h.Value == nil })
	if keepsAny {
		if saved, err = m.openHeaders(ctx, os.OrgID(), id); err != nil {
			return nil, err
		}
	}
	values := map[string]string{}
	for i, h := range in.Headers {
		if h.Value != nil {
			values[h.Name] = *h.Value
			continue
		}
		f := "headers[" + strconv.Itoa(i) + "].value"
		var v string
		found := false
		for k, sv := range saved {
			if strings.EqualFold(k, h.Name) {
				v, found = sv, true
			}
		}
		if !found {
			return nil, &InputError{Field: f, Message: "a new header needs a value"}
		}
		if !sameOrigin {
			return nil, &InputError{Field: f, Message: "re-enter header values when the endpoint host or protocol changes"}
		}
		values[h.Name] = v
	}
	d := *cur
	d.Name, d.Protocol, d.Endpoint = in.Name, in.Protocol, e.url.String()
	d.ProjectIDs, d.IncludeBuildLogs = in.ProjectIDs, in.IncludeBuildLogs
	if d.ProjectIDs == nil {
		d.ProjectIDs = []string{}
	}
	if in.Enabled != nil {
		d.Enabled = *in.Enabled
	}
	// The header set is resealed on every update so names, values and last4 stay in step.
	sealed, meta, err := m.seal(ctx, os.OrgID(), d.ID, values)
	if err != nil {
		return nil, err
	}
	d.Headers = meta
	if err := os.UpdateLogDrain(ctx, &d, &sealed); err != nil {
		return nil, err
	}
	if err := m.reloadRetry(ctx, os.OrgID()); err != nil {
		return nil, err
	}
	return m.Get(ctx, os, id)
}

// reloadRetry applies a saved change to the running workers, once more after a failure. The
// change is saved either way; the error says it is not running (the old configuration is
// stopped, never left exporting).
func (m *Manager) reloadRetry(ctx context.Context, org string) error {
	err := m.Reload(ctx, org)
	if err != nil && ctx.Err() == nil {
		err = m.Reload(ctx, org)
	}
	if err != nil {
		return fmt.Errorf("the drain was saved but could not be started: %w", err)
	}
	return nil
}

// Delete removes a drain and stops its worker, by id, whether or not a reload succeeds.
func (m *Manager) Delete(ctx context.Context, os store.OrgStore, id string) error {
	if err := os.DeleteLogDrain(ctx, id); err != nil {
		return err
	}
	m.stopDrain(os.OrgID(), id)
	if err := m.Reload(ctx, os.OrgID()); err != nil {
		m.cfg.Log.Warn("reload log drains after delete", "org", os.OrgID(), "err", err)
	}
	return nil
}

// Test sends one record to the drain now, without retries, and records the outcome.
func (m *Manager) Test(ctx context.Context, os store.OrgStore, id string) (core.LogDrainTestResult, error) {
	d, err := os.LogDrain(ctx, id)
	if err != nil {
		return core.LogDrainTestResult{}, err
	}
	s, err := m.senderFor(ctx, *d)
	if err != nil {
		return core.LogDrainTestResult{}, err
	}
	defer s.close()
	now := m.cfg.Now()
	res := resource{OrgID: d.OrgID, ServiceName: "berth-log-drain-test"}
	rec := &record{res: res, at: now, observed: now, line: "Berth log drain test: if you can read this, the drain " + strconv.Quote(d.Name) + " works"}
	sctx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	defer cancel()
	_, err = s.send(sctx, buildRequest([]*record{rec}, m.cfg.Version))
	out := core.LogDrainTestResult{OK: err == nil}
	class := ""
	if err != nil {
		se, ok := err.(*sendError)
		if !ok {
			se = classifyNetErr(err)
		}
		out.ErrorClass, out.StatusCode, class = se.class, se.status, se.class
	}
	m.mu.RLock()
	c := m.status[d.ID]
	m.mu.RUnlock()
	if c != nil {
		w := &worker{m: m, drain: *d, c: c}
		w.record(ctx, class)
	}
	return out, nil
}
