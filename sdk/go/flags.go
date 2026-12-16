package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FlagStatus is a feature flag's lifecycle state.
type FlagStatus string

const (
	FlagOff       FlagStatus = "off"
	FlagRunning   FlagStatus = "running"
	FlagCompleted FlagStatus = "completed"
)

// FlagCondition matches one attribute in EvalContext.Attributes.
type FlagCondition struct {
	Attribute string   `json:"attribute"`
	Op        string   `json:"op"`
	Values    []string `json:"values"`
}

// FlagRule is an ordered targeting rule.
type FlagRule struct {
	ID          string          `json:"id"`
	Description string          `json:"description,omitempty"`
	Conditions  []FlagCondition `json:"conditions"`
	Variant     string          `json:"variant,omitempty"`
	Percentage  *float64        `json:"percentage,omitempty"`
}

// Flag defines one feature flag synced from /v1/flags.
type Flag struct {
	Key             string                     `json:"key"`
	Name            string                     `json:"name,omitempty"`
	Description     string                     `json:"description,omitempty"`
	Status          FlagStatus                 `json:"status"`
	Percentage      float64                    `json:"percentage"`
	Variants        map[string]int             `json:"variants,omitempty"`
	Payloads        map[string]json.RawMessage `json:"payloads,omitempty"`
	Salt            string                     `json:"salt"`
	Overrides       map[string]string          `json:"overrides,omitempty"`
	InternalVariant string                     `json:"internal_variant,omitempty"`
	Rules           []FlagRule                 `json:"rules,omitempty"`
	HoldoutRequired bool                       `json:"holdout_required,omitempty"`
	ClientExposed   bool                       `json:"client_exposed,omitempty"`
}

// FlagsDocument is the payload returned by GET /v1/flags.
type FlagsDocument struct {
	Flags []Flag `json:"flags"`
}

// EvalContext describes the subject and attributes for flag evaluation.
type EvalContext struct {
	Subject    string            `json:"subject,omitempty"`
	Subjects   []string          `json:"subjects,omitempty"`
	Internal   bool              `json:"internal,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// FlagResult is the evaluated outcome for one flag.
type FlagResult struct {
	Key     string          `json:"key"`
	Enabled bool            `json:"enabled"`
	Variant string          `json:"variant"`
	Value   json.RawMessage `json:"value"`
	Reason  string          `json:"reason"`
	RuleID  string          `json:"rule_id,omitempty"`
}

// Bucket10000 hashes input with SHA-256 and returns the 256-bit big-endian integer mod 10000.
func Bucket10000(input string) int {
	sum := sha256.Sum256([]byte(input))
	rem := 0
	for _, b := range sum {
		rem = (rem*256 + int(b)) % 10000
	}
	return rem
}

func roundPct(p float64) float64 {
	if math.IsNaN(p) || math.IsInf(p, 0) {
		return 0
	}
	return math.Round(p*100) / 100
}

func winnerVariant(f Flag) string {
	if len(f.Variants) == 0 {
		return "treatment"
	}
	names := make([]string, 0, len(f.Variants))
	for k := range f.Variants {
		names = append(names, k)
	}
	sort.Strings(names)
	best, bestW := names[0], f.Variants[names[0]]
	for _, n := range names[1:] {
		if f.Variants[n] > bestW {
			best, bestW = n, f.Variants[n]
		}
	}
	return best
}

func pickArm(salt, key, subject string, variants map[string]int) string {
	if len(variants) == 0 {
		return "treatment"
	}
	total := 0
	names := make([]string, 0, len(variants))
	for k, w := range variants {
		if w > 0 {
			total += w
		}
		names = append(names, k)
	}
	if total <= 0 {
		return "treatment"
	}
	sort.Strings(names)
	armVal := Bucket10000(salt + ":" + key + ":" + subject + ":arm")
	cum := 0
	for _, n := range names[:len(names)-1] {
		cum += variants[n]
		if armVal < (cum*10000)/total {
			return n
		}
	}
	return names[len(names)-1]
}

func buildFlagResult(f Flag, variant, reason, ruleID string) FlagResult {
	enabled := variant != "control" && variant != ""
	var val json.RawMessage
	if f.Payloads != nil {
		if raw, ok := f.Payloads[variant]; ok && len(raw) > 0 {
			val = bytes.Clone(raw)
		}
	}
	if val == nil {
		if len(f.Variants) == 0 {
			if enabled {
				val = json.RawMessage("true")
			} else {
				val = json.RawMessage("false")
			}
		} else {
			b, _ := json.Marshal(variant)
			val = b
		}
	}
	return FlagResult{Key: f.Key, Enabled: enabled, Variant: variant, Value: val, Reason: reason, RuleID: ruleID}
}

func matchFlagRule(r FlagRule, attrs map[string]string) bool {
	if len(r.Conditions) == 0 {
		return false
	}
	for _, c := range r.Conditions {
		val, ok := attrs[c.Attribute]
		switch c.Op {
		case "eq":
			if !ok || len(c.Values) == 0 || val != c.Values[0] {
				return false
			}
		case "neq":
			if ok && len(c.Values) > 0 && val == c.Values[0] {
				return false
			}
		case "in":
			if !ok || !slices.Contains(c.Values, val) {
				return false
			}
		case "not_in":
			if ok && slices.Contains(c.Values, val) {
				return false
			}
		case "contains":
			if !ok || !slices.ContainsFunc(c.Values, func(s string) bool { return strings.Contains(val, s) }) {
				return false
			}
		case "prefix":
			if !ok || !slices.ContainsFunc(c.Values, func(s string) bool { return strings.HasPrefix(val, s) }) {
				return false
			}
		case "suffix":
			if !ok || !slices.ContainsFunc(c.Values, func(s string) bool { return strings.HasSuffix(val, s) }) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// EvaluateFlag evaluates a single flag locally with deterministic sticky hashing.
func EvaluateFlag(f Flag, ctx EvalContext) FlagResult {
	if f.Status == "" || f.Status == FlagOff {
		return buildFlagResult(f, "control", "off", "")
	}
	if f.Status == FlagCompleted {
		return buildFlagResult(f, winnerVariant(f), "completed", "")
	}
	if len(f.Overrides) > 0 {
		if ctx.Subject != "" {
			if v, ok := f.Overrides[ctx.Subject]; ok {
				return buildFlagResult(f, v, "override", "")
			}
		}
		for _, sub := range ctx.Subjects {
			if sub != "" {
				if v, ok := f.Overrides[sub]; ok {
					return buildFlagResult(f, v, "override", "")
				}
			}
		}
	}
	if ctx.Internal && f.InternalVariant != "" {
		return buildFlagResult(f, f.InternalVariant, "internal", "")
	}
	for _, r := range f.Rules {
		if !matchFlagRule(r, ctx.Attributes) {
			continue
		}
		if r.Percentage != nil {
			th := int(math.Round(roundPct(*r.Percentage) * 100))
			if th <= 0 {
				return buildFlagResult(f, "control", "rule", r.ID)
			}
			if th < 10000 {
				if ctx.Subject == "" {
					return buildFlagResult(f, "control", "default", r.ID)
				}
				if Bucket10000(f.Salt+":"+f.Key+":rule:"+r.ID+":"+ctx.Subject) >= th {
					return buildFlagResult(f, "control", "rule", r.ID)
				}
			}
		}
		if r.Variant != "" {
			return buildFlagResult(f, r.Variant, "rule", r.ID)
		}
		if len(f.Variants) == 0 {
			return buildFlagResult(f, "treatment", "rule", r.ID)
		}
		if ctx.Subject == "" {
			return buildFlagResult(f, "control", "default", r.ID)
		}
		return buildFlagResult(f, pickArm(f.Salt, f.Key, ctx.Subject, f.Variants), "rule", r.ID)
	}
	th := int(math.Round(roundPct(f.Percentage) * 100))
	if th <= 0 {
		return buildFlagResult(f, "control", "rollout", "")
	}
	if th >= 10000 && len(f.Variants) == 0 {
		return buildFlagResult(f, "treatment", "rollout", "")
	}
	if ctx.Subject == "" {
		return buildFlagResult(f, "control", "default", "")
	}
	if th < 10000 && Bucket10000(f.Salt+":"+f.Key+":"+ctx.Subject) >= th {
		return buildFlagResult(f, "control", "rollout", "")
	}
	return buildFlagResult(f, pickArm(f.Salt, f.Key, ctx.Subject, f.Variants), "rollout", "")
}

// FlagsOptions configures FlagsClient.
type FlagsOptions struct {
	URL        string
	Token      string
	Fallback   *FlagsDocument
	Timeout    time.Duration
	Wait       time.Duration
	NoPoll     bool
	MinBackoff time.Duration
	MaxBackoff time.Duration
	HTTPClient *http.Client
	OnError    func(error)
}

// FlagsClient caches /v1/flags in memory with background long-poll sync and evaluates locally.
type FlagsClient struct {
	opts     FlagsOptions
	endpoint string
	token    string
	hc       *http.Client

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	doc      *FlagsDocument
	rawBody  []byte
	etag     string
	version  int64
	loading  *attempt
	polling  bool
	closed   bool
	watchers map[int]func(FlagsDocument)
	nextID   int
}

func cloneFlagsDoc(in *FlagsDocument) *FlagsDocument {
	if in == nil {
		return nil
	}
	out := &FlagsDocument{Flags: make([]Flag, len(in.Flags))}
	for i, f := range in.Flags {
		cp := f
		if len(f.Variants) > 0 {
			cp.Variants = make(map[string]int, len(f.Variants))
			for k, v := range f.Variants {
				cp.Variants[k] = v
			}
		}
		if len(f.Payloads) > 0 {
			cp.Payloads = make(map[string]json.RawMessage, len(f.Payloads))
			for k, v := range f.Payloads {
				cp.Payloads[k] = bytes.Clone(v)
			}
		}
		if len(f.Overrides) > 0 {
			cp.Overrides = make(map[string]string, len(f.Overrides))
			for k, v := range f.Overrides {
				cp.Overrides[k] = v
			}
		}
		if len(f.Rules) > 0 {
			cp.Rules = make([]FlagRule, len(f.Rules))
			for j, r := range f.Rules {
				rc := r
				if r.Percentage != nil {
					p := *r.Percentage
					rc.Percentage = &p
				}
				if len(r.Conditions) > 0 {
					rc.Conditions = make([]FlagCondition, len(r.Conditions))
					for k, c := range r.Conditions {
						cc := c
						cc.Values = slices.Clone(c.Values)
						rc.Conditions[k] = cc
					}
				}
				cp.Rules[j] = rc
			}
		}
		out.Flags[i] = cp
	}
	return out
}

// NewFlags builds a FlagsClient. The first evaluation fetches /v1/flags and starts background polling.
func NewFlags(opts FlagsOptions) (*FlagsClient, error) {
	if opts.URL == "" {
		opts.URL = os.Getenv("BERTH_CONFIG_URL")
	}
	if opts.Token == "" {
		opts.Token = os.Getenv("BERTH_CONFIG_TOKEN")
	}
	if (opts.URL == "" || opts.Token == "") && opts.Fallback == nil {
		return nil, &Error{Code: "missing_env", Message: "BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN are not set and no fallback was given"}
	}
	opts.Timeout = orDefault(opts.Timeout, 5*time.Second)
	opts.Wait = min(60*time.Second, max(time.Second, orDefault(opts.Wait, 55*time.Second)))
	opts.MinBackoff = orDefault(opts.MinBackoff, time.Second)
	opts.MaxBackoff = orDefault(opts.MaxBackoff, 30*time.Second)
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}
	c := &FlagsClient{opts: opts, token: opts.Token, hc: hc, watchers: map[int]func(FlagsDocument){}}
	if opts.Fallback != nil {
		c.opts.Fallback = cloneFlagsDoc(opts.Fallback)
	}
	if opts.URL != "" && opts.Token != "" {
		base := strings.TrimSuffix(strings.TrimRight(opts.URL, "/"), "/v1")
		c.endpoint = base + "/v1/flags"
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	return c, nil
}

func (c *FlagsClient) ensure(ctx context.Context) (*FlagsDocument, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	if c.doc != nil {
		d := c.doc
		c.mu.Unlock()
		return d, nil
	}
	if c.loading == nil {
		a := &attempt{done: make(chan struct{})}
		c.loading = a
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			a.err = c.load()
			close(a.done)
		}()
	}
	a := c.loading
	c.mu.Unlock()
	select {
	case <-a.done:
		if a.err != nil {
			return nil, a.err
		}
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, ErrClosed
		}
		d := c.doc
		c.mu.Unlock()
		return d, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *FlagsClient) load() error {
	defer func() {
		c.mu.Lock()
		c.loading = nil
		c.mu.Unlock()
	}()
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed || c.ctx.Err() != nil {
		return ErrClosed
	}
	if c.endpoint == "" {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return ErrClosed
		}
		c.doc = cloneFlagsDoc(c.opts.Fallback)
		c.mu.Unlock()
		return nil
	}
	if _, err := c.fetchOnce(c.ctx, false); err != nil {
		if errors.Is(err, ErrClosed) || c.ctx.Err() != nil {
			return ErrClosed
		}
		if c.opts.Fallback != nil && isTransient(err) {
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				return ErrClosed
			}
			c.doc = cloneFlagsDoc(c.opts.Fallback)
			c.mu.Unlock()
			c.report(err)
		} else {
			return err
		}
	}
	c.mu.Lock()
	if !c.opts.NoPoll && !c.polling && !c.closed {
		c.polling = true
		c.wg.Add(1)
		go c.pollLoop()
	}
	c.mu.Unlock()
	return nil
}

func isTransient(err error) bool {
	var ce *Error
	if !errors.As(err, &ce) {
		return true
	}
	switch ce.Code {
	case "network", "timeout", "unavailable", "rate_limited", "invalid_response":
		return true
	}
	return false
}

func (c *FlagsClient) fetchOnce(parent context.Context, longPoll bool) (bool, error) {
	url := c.endpoint
	timeout := c.opts.Timeout
	if longPoll {
		url += "?wait=" + strconv.Itoa(int(c.opts.Wait/time.Second))
		timeout += c.opts.Wait
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	c.mu.Lock()
	etag := c.etag
	c.mu.Unlock()
	if longPoll && etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if c.ctx.Err() != nil {
			return false, ErrClosed
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return false, &Error{Code: "timeout", Message: "flags request timed out", Err: err}
		}
		return false, &Error{Code: "network", Message: err.Error(), Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if c.ctx.Err() != nil {
			return false, ErrClosed
		}
		return false, &Error{Code: "network", Message: err.Error(), Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return false, responseError(resp.StatusCode, body, resp.Header)
	}
	var doc FlagsDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return false, &Error{Code: "invalid_response", Status: 200, Message: "malformed flags JSON", Err: err}
	}
	nextEtag := resp.Header.Get("ETag")
	ver, _ := strconv.ParseInt(resp.Header.Get("Berth-Flags-Version"), 10, 64)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false, ErrClosed
	}
	var changed bool
	if c.doc == nil {
		changed = true
	} else if nextEtag != "" {
		changed = nextEtag != c.etag
	} else {
		changed = !bytes.Equal(body, c.rawBody)
	}
	c.doc = &doc
	c.rawBody = bytes.Clone(body)
	c.etag = nextEtag
	c.version = ver
	c.mu.Unlock()
	return changed, nil
}

func (c *FlagsClient) report(err error) {
	if c.opts.OnError != nil {
		c.opts.OnError(err)
	}
}

func (c *FlagsClient) notify(doc *FlagsDocument) {
	c.mu.Lock()
	ws := make([]func(FlagsDocument), 0, len(c.watchers))
	for _, w := range c.watchers {
		ws = append(ws, w)
	}
	c.mu.Unlock()
	for _, w := range ws {
		func() {
			defer func() {
				if r := recover(); r != nil {
					c.report(&Error{Code: "watcher", Message: "Watch callback panicked"})
				}
			}()
			w(*cloneFlagsDoc(doc))
		}()
	}
}

func (c *FlagsClient) pollLoop() {
	defer c.wg.Done()
	delay := c.opts.MinBackoff
	for c.ctx.Err() == nil {
		started := time.Now()
		changed, err := c.fetchOnce(c.ctx, true)
		if c.ctx.Err() != nil {
			return
		}
		var wait time.Duration
		if err != nil {
			c.report(err)
			wait = time.Duration(float64(delay) * (0.5 + rand.Float64()/2))
			delay = min(c.opts.MaxBackoff, delay*2)
			var ce *Error
			if errors.As(err, &ce) && ce.Code == "rate_limited" && ce.RetryAfter > 0 {
				wait = min(ce.RetryAfter, 5*time.Minute)
			}
		} else {
			delay = c.opts.MinBackoff
			if changed {
				c.mu.Lock()
				d := c.doc
				c.mu.Unlock()
				if d != nil {
					c.notify(d)
				}
			}
			wait = c.opts.MinBackoff - time.Since(started)
		}
		if wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-t.C:
			case <-c.ctx.Done():
				t.Stop()
				return
			}
		}
	}
}

// Evaluate evaluates one flag locally against the cached document.
func (c *FlagsClient) Evaluate(ctx context.Context, key string, ectx EvalContext) (FlagResult, error) {
	doc, err := c.ensure(ctx)
	if err != nil {
		return FlagResult{}, err
	}
	for _, f := range doc.Flags {
		if f.Key == key {
			return EvaluateFlag(f, ectx), nil
		}
	}
	return FlagResult{Key: key, Enabled: false, Variant: "control", Value: json.RawMessage("false"), Reason: "not_found"}, nil
}

// IsEnabled returns whether flag key evaluates as enabled for ectx.
func (c *FlagsClient) IsEnabled(ctx context.Context, key string, ectx EvalContext) (bool, error) {
	res, err := c.Evaluate(ctx, key, ectx)
	return res.Enabled, err
}

// Variant returns the evaluated variant name for key.
func (c *FlagsClient) Variant(ctx context.Context, key string, ectx EvalContext) (string, error) {
	res, err := c.Evaluate(ctx, key, ectx)
	return res.Variant, err
}

// EvaluateAll evaluates all flags (or only keys when non-empty).
func (c *FlagsClient) EvaluateAll(ctx context.Context, ectx EvalContext, keys ...string) (map[string]FlagResult, error) {
	doc, err := c.ensure(ctx)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		out := make(map[string]FlagResult, len(doc.Flags))
		for _, f := range doc.Flags {
			out[f.Key] = EvaluateFlag(f, ectx)
		}
		return out, nil
	}
	byKey := make(map[string]Flag, len(doc.Flags))
	for _, f := range doc.Flags {
		byKey[f.Key] = f
	}
	out := make(map[string]FlagResult, len(keys))
	for _, k := range keys {
		if f, ok := byKey[k]; ok {
			out[k] = EvaluateFlag(f, ectx)
		} else {
			out[k] = FlagResult{Key: k, Enabled: false, Variant: "control", Value: json.RawMessage("false"), Reason: "not_found"}
		}
	}
	return out, nil
}

// Watch registers a callback invoked whenever flags change and ensures background polling
// starts even if Evaluate has not been called yet. Returns an unsubscribe function.
func (c *FlagsClient) Watch(fn func(FlagsDocument)) func() {
	c.mu.Lock()
	id := c.nextID
	c.nextID++
	c.watchers[id] = fn
	needLoad := !c.closed && c.doc == nil && c.loading == nil
	if needLoad {
		a := &attempt{done: make(chan struct{})}
		c.loading = a
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			if err := c.load(); err != nil && !errors.Is(err, ErrClosed) {
				c.report(err)
			}
			close(a.done)
		}()
	}
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.watchers, id)
		c.mu.Unlock()
	}
}

// Close stops background polling.
func (c *FlagsClient) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.cancel()
	c.wg.Wait()
	return nil
}
