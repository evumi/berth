// Package queues is the engine of project queues and alarms (ARCHITECTURE "Queues and
// alarms"), shared by the agent (the app API and the push dispatcher) and the panel (the
// management API): key layout, the Lua scripts that move messages between states atomically,
// the sealed payload, input validation and the retry schedule. Everything lives in the
// project's Valkey under the environment's prefix, so the panel and any number of agents can
// work on the same queue at once and a restart loses nothing.
//
// Per queue (b = e:<env>:q:<name>:):
//
//	b+"ready"     stream    messages waiting for a consumer (m = id, t = queued at, ms)
//	b+"delayed"   zset      id -> due (ms): delays, retry backoff, alarms
//	b+"inflight"  zset      id -> deadline (ms): handed to a push delivery or a pull
//	b+"dlq"       zset      id -> dead-lettered at (ms)
//	b+"m:"+id     hash      p sealed payload, k alarm key, w alarm due, a attempts, c sent (ms), d dedup
//	                        id, n body size, ls/le last status/error, r reason, x dead at;
//	                        expires with the retention
//	b+"dd:"+dedup string    the first message's id, 24 h
//	b+"al:"+key   string    the pending alarm's message id
//	b+"alarms"    zset      alarm key -> due (ms)
//	b+"log"       list      the newest 200 delivery records (JSON)
//	b+"st:"+min   hash      pub/ok/fail counters of one minute, 2 h
//
// and per environment e:<env>:qday:<yyyymmdd>, the messages and alarms sent that day (quota).
// An environment's alarms are the internal queue AlarmQueue: each alarm is a delayed message
// with its key, so alarms get the same delivery, retries and dead letters.
//
// In-flight messages are tracked with a deadline in a sorted set rather than a stream
// consumer group's pending list: a pull's visibility differs per request and push concurrency
// is a limit across every agent, and both are a ZCARD / ZRANGEBYSCORE on that set.
package queues

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Limits and defaults (docs/API.md "Queues and alarms").
const (
	MaxBody            = 256 << 10
	MaxQueuesPerEnv    = 20
	MaxBatch           = 100
	MaxDedupID         = 200
	DedupWindow        = 24 * time.Hour
	MaxDelay           = 7 * 24 * time.Hour
	MaxAlarmAhead      = 365 * 24 * time.Hour
	DefaultVisibility  = 30 * time.Second
	MinVisibility      = time.Second
	MaxVisibility      = 12 * time.Hour
	DefaultPullBatch   = 10
	DefaultBatchSize   = 10
	MaxBatchSize       = 100
	DefaultBatchWait   = 5 * time.Second
	MaxBatchWait       = 60 * time.Second
	DefaultConcurrency = 10
	MaxConcurrency     = 100
	DefaultMaxAttempts = 5
	MaxMaxAttempts     = 20
	DefaultTimeout     = 30 * time.Second
	MaxTimeout         = 900 * time.Second
	DefaultRetention   = 7 * 24 * time.Hour
	MinRetention       = time.Hour
	LogKeep            = 200
	// DefaultMessagesPerDay is the per-environment daily limit unless the panel sets another
	// (--queue-messages-per-day).
	DefaultMessagesPerDay = 100000
	// ClaimBudget bounds the payload bytes one claim returns (under the RESP client's 3 MB).
	ClaimBudget = 2 << 20
	// Backoff bounds.
	BackoffBase = 10 * time.Second
	BackoffMax  = time.Hour
	// Alarms are retried 6 times, 2 s doubling, like Durable Object alarms.
	AlarmAttempts    = 7
	AlarmBackoffBase = 2 * time.Second
	// AlarmQueue is the internal queue of an environment's alarms; queue names cannot start
	// with "_".
	AlarmQueue = "_alarms"
)

// Modes.
const (
	ModePush = "push"
	ModePull = "pull"
)

// Sources (Berth-Source).
const (
	SourceQueue = "queue"
	SourceAlarm = "alarm"
)

var (
	nameRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	alarmKeyRE = regexp.MustCompile(`^[A-Za-z0-9._:@-]{1,200}$`)
	idRE       = regexp.MustCompile(`^msg_[a-z2-7]{26}$`)
)

// ValidName reports whether s is a queue name.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// ValidAlarmKey reports whether s is an alarm key.
func ValidAlarmKey(s string) bool { return alarmKeyRE.MatchString(s) }

// ValidID reports whether s looks like a message id.
func ValidID(s string) bool { return idRE.MatchString(s) }

// Lease is a pull lease: the message id and the attempt it was handed out for, so an ack
// after the visibility timeout (the message was handed out again) does nothing.
func Lease(id string, attempt int) string { return id + "." + strconv.Itoa(attempt) }

// ParseLease splits a lease; ok is false for anything else.
func ParseLease(l string) (id string, attempt int, ok bool) {
	if len(l) < 6 {
		return "", 0, false
	}
	for i := len(l) - 1; i >= 0; i-- {
		if l[i] == '.' {
			n, err := strconv.Atoi(l[i+1:])
			if err != nil || n < 1 || !ValidID(l[:i]) {
				return "", 0, false
			}
			return l[:i], n, true
		}
	}
	return "", 0, false
}

// Backoff is the delay before attempt+1 after attempt failed (attempt >= 1): 10 s doubling,
// capped at 1 h. The Lua scripts compute the same.
func Backoff(attempt int) time.Duration { return BackoffFrom(BackoffBase, attempt) }

// BackoffFrom doubles base per attempt, capped at 1 h.
func BackoffFrom(base time.Duration, attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := base
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= BackoffMax {
			return BackoffMax
		}
	}
	return d
}

// Prefix is the environment's key prefix (the same as the KV's).
func Prefix(envID string) string { return "e:" + envID + ":" }

// Base is the key prefix of one queue.
func Base(envID, queue string) string { return Prefix(envID) + "q:" + queue + ":" }

// DayKey counts the environment's messages sent on t's UTC day.
func DayKey(envID string, t time.Time) string {
	return Prefix(envID) + "qday:" + t.UTC().Format("20060102")
}

var idEnc = base32Lower()

// NewID returns a new message id: msg_ + 26 base32 characters (130 random bits).
func NewID() string {
	b := make([]byte, 17)
	if _, err := rand.Read(b); err != nil {
		panic("queues: crypto/rand failed: " + err.Error())
	}
	return "msg_" + idEnc.EncodeToString(b)[:26]
}

// ---- payload ----

// Content types of a message body (Cloudflare Queues' contentType; v8 is not supported).
const (
	ContentJSON  = "json"
	ContentText  = "text"
	ContentBytes = "bytes"
)

// Payload is what a message carries: the body bytes and how to read them (JSON text, a UTF-8
// string or raw bytes).
type Payload struct {
	Body        []byte
	ContentType string
}

// AAD binds a sealed payload to where it belongs, so a ciphertext copied into another
// environment's or queue's key (or another message) does not open.
type AAD struct {
	Org, Project, Env, Queue, ID string
}

func (a AAD) appendBytes(dst []byte) []byte {
	dst = append(dst, "berth-queue/v1\x00"...)
	dst = append(dst, a.Org...)
	dst = append(dst, 0)
	dst = append(dst, a.Project...)
	dst = append(dst, 0)
	dst = append(dst, a.Env...)
	dst = append(dst, 0)
	dst = append(dst, a.Queue...)
	dst = append(dst, 0)
	dst = append(dst, a.ID...)
	return dst
}

// KeySize is the size of an environment's message key (AES-256).
const KeySize = 32

// NewKey returns a new random message key.
func NewKey() ([]byte, error) {
	k := make([]byte, KeySize)
	_, err := rand.Read(k)
	return k, err
}

// Seal encrypts p with the environment's message key: nonce (12 bytes) || AES-GCM ciphertext
// of one content-type byte followed by the body.
func Seal(key []byte, aad AAD, p Payload) ([]byte, error) {
	g, err := gcm(key)
	if err != nil {
		return nil, err
	}
	ns := g.NonceSize()
	plainLen := 1 + len(p.Body)
	out := make([]byte, ns+plainLen, ns+plainLen+g.Overhead())
	nonce := out[:ns]
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	// Stage plaintext in-place at out[ns:] so g.Seal encrypts with exact overlap and zero extra copy.
	plain := out[ns:]
	plain[0] = ctByte(p.ContentType)
	copy(plain[1:], p.Body)
	var aadBuf [256]byte
	return g.Seal(out[:ns], nonce, plain, aad.appendBytes(aadBuf[:0])), nil
}

func ctByte(ct string) byte {
	switch ct {
	case ContentText:
		return 't'
	case ContentBytes:
		return 'b'
	}
	return 'j'
}

// ErrOpen is returned for a payload that does not open with the key and AAD.
var ErrOpen = errors.New("queues: message payload does not decrypt")

// Open decrypts a payload sealed by Seal.
func Open(key []byte, aad AAD, sealed []byte) (Payload, error) {
	g, err := gcm(key)
	if err != nil {
		return Payload{}, err
	}
	ns := g.NonceSize()
	if len(sealed) < ns {
		return Payload{}, ErrOpen
	}
	var aadBuf [256]byte
	plain, err := g.Open(nil, sealed[:ns], sealed[ns:], aad.appendBytes(aadBuf[:0]))
	if err != nil || len(plain) < 1 {
		return Payload{}, ErrOpen
	}
	p := Payload{Body: plain[1:], ContentType: ContentJSON}
	switch plain[0] {
	case 't':
		p.ContentType = ContentText
	case 'b':
		p.ContentType = ContentBytes
	}
	return p, nil
}

const maxGCMCache = 512

var (
	gcmCacheMu sync.RWMutex
	gcmCache   = map[[KeySize]byte]cipher.AEAD{}
)

func gcm(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, errors.New("queues: message key must be 32 bytes")
	}
	var k [KeySize]byte
	copy(k[:], key)
	gcmCacheMu.RLock()
	if a, ok := gcmCache[k]; ok {
		gcmCacheMu.RUnlock()
		return a, nil
	}
	gcmCacheMu.RUnlock()

	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	a, err := cipher.NewGCM(b)
	if err != nil {
		return nil, err
	}
	gcmCacheMu.Lock()
	if len(gcmCache) >= maxGCMCache {
		clear(gcmCache)
	}
	gcmCache[k] = a
	gcmCacheMu.Unlock()
	return a, nil
}

// Body is a payload's body as JSON for an API answer or a delivery: the JSON value, the
// string, or base64 of the bytes.
func Body(p Payload) json.RawMessage {
	switch p.ContentType {
	case ContentText:
		b, _ := json.Marshal(string(p.Body))
		return b
	case ContentBytes:
		b, _ := json.Marshal(base64.StdEncoding.EncodeToString(p.Body))
		return b
	}
	if json.Valid(p.Body) {
		return json.RawMessage(p.Body)
	}
	return json.RawMessage("null")
}

// ---- input ----

// InputError is a refusal of an app's or a member's input; Field names the JSON field.
type InputError struct {
	Field, Msg string
	TooLarge   bool
}

func (e *InputError) Error() string { return e.Field + ": " + e.Msg }

func bad(field, msg string) *InputError { return &InputError{Field: field, Msg: msg} }

// MessageInput is one message as an app sends it (Cloudflare Queues REST field names).
type MessageInput struct {
	Body         json.RawMessage `json:"body"`
	ContentType  string          `json:"content_type"`
	DelaySeconds *float64        `json:"delay_seconds"`
	DedupID      string          `json:"dedup_id"`
}

// ParsePayload validates a body for its content type.
func ParsePayload(body json.RawMessage, contentType, field string) (Payload, *InputError) {
	pre := field
	if pre != "" {
		pre += "."
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return Payload{}, bad(pre+"body", "body is required")
	}
	var p Payload
	switch contentType {
	case "", ContentJSON:
		var buf bytes.Buffer
		if err := json.Compact(&buf, body); err != nil {
			return Payload{}, bad(pre+"body", "body is not valid JSON")
		}
		p = Payload{Body: buf.Bytes(), ContentType: ContentJSON}
	case ContentText:
		var s string
		if err := json.Unmarshal(body, &s); err != nil {
			return Payload{}, bad(pre+"body", "with content_type text the body must be a string")
		}
		p = Payload{Body: []byte(s), ContentType: ContentText}
	case ContentBytes:
		var s string
		if err := json.Unmarshal(body, &s); err != nil {
			return Payload{}, bad(pre+"body", "with content_type bytes the body must be a base64 string")
		}
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return Payload{}, bad(pre+"body", "body is not valid base64")
		}
		p = Payload{Body: b, ContentType: ContentBytes}
	case "v8":
		return Payload{}, bad(pre+"content_type", "content_type v8 is not supported; use json, text or bytes")
	default:
		return Payload{}, bad(pre+"content_type", "content_type must be json, text or bytes")
	}
	if len(p.Body) > MaxBody {
		return Payload{}, &InputError{Field: pre + "body", Msg: "the body is larger than 256 KiB", TooLarge: true}
	}
	return p, nil
}

func printable(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// ParseDelaySeconds checks a delay_seconds (absent: 0).
func ParseDelaySeconds(v *float64, max time.Duration, field string) (time.Duration, *InputError) {
	if v == nil {
		return 0, nil
	}
	if *v != *v || *v < 0 || *v > max.Seconds() {
		return 0, bad(field, fmt.Sprintf("delay_seconds must be 0 to %d", int64(max.Seconds())))
	}
	return time.Duration(*v * float64(time.Second)), nil
}

// Message is a parsed, validated message ready to send.
type Message struct {
	Payload Payload
	Delay   time.Duration
	DedupID string
}

// ParseMessage validates one MessageInput; def is the delay of a message without its own.
func ParseMessage(in MessageInput, def *float64, field string) (Message, *InputError) {
	pre := field
	if pre != "" {
		pre += "."
	}
	p, ierr := ParsePayload(in.Body, in.ContentType, field)
	if ierr != nil {
		return Message{}, ierr
	}
	ds := in.DelaySeconds
	if ds == nil {
		ds = def
	}
	d, ierr := ParseDelaySeconds(ds, MaxDelay, pre+"delay_seconds")
	if ierr != nil {
		return Message{}, ierr
	}
	if len(in.DedupID) > MaxDedupID || !printable(in.DedupID) {
		return Message{}, bad(pre+"dedup_id", "dedup_id is at most 200 printable characters")
	}
	return Message{Payload: p, Delay: d, DedupID: in.DedupID}, nil
}

// AlarmInput is PUT /v1/alarms/{key}.
type AlarmInput struct {
	ScheduledTime json.RawMessage `json:"scheduled_time"`
	Data          json.RawMessage `json:"data"`
}

// ParseAlarm validates an AlarmInput; it returns the data and the due time.
func ParseAlarm(in AlarmInput, now time.Time) (Payload, time.Time, *InputError) {
	var at time.Time
	raw := bytes.TrimSpace(in.ScheduledTime)
	const msg = "scheduled_time must be Unix milliseconds or an RFC 3339 time"
	switch {
	case len(raw) == 0 || string(raw) == "null":
		return Payload{}, time.Time{}, bad("scheduled_time", "scheduled_time is required (Unix milliseconds)")
	case raw[0] == '"':
		var s string
		_ = json.Unmarshal(raw, &s)
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return Payload{}, time.Time{}, bad("scheduled_time", msg)
		}
		at = t
	default:
		f, err := strconv.ParseFloat(string(raw), 64)
		if err != nil || f < 0 || f > 1e15 {
			return Payload{}, time.Time{}, bad("scheduled_time", msg)
		}
		at = time.UnixMilli(int64(f))
	}
	if at.After(now.Add(MaxAlarmAhead)) {
		return Payload{}, time.Time{}, bad("scheduled_time", "at most 365 days ahead")
	}
	data := in.Data
	if len(bytes.TrimSpace(data)) == 0 {
		data = json.RawMessage("null")
	}
	p, ierr := ParsePayload(data, ContentJSON, "")
	if ierr != nil {
		ierr.Field = "data"
		return Payload{}, time.Time{}, ierr
	}
	return p, at.UTC(), nil
}

// Def is a queue definition as the engine needs it.
type Def struct {
	Namespace   string // empty keeps the legacy environment prefix
	Env         string
	Name        string
	Mode        string
	BatchSize   int
	BatchWait   time.Duration
	Concurrency int // batches in flight
	MaxAttempts int
	Timeout     time.Duration
	Retention   time.Duration
	// BackoffBase is the first retry delay (default BackoffBase; alarms AlarmBackoffBase).
	BackoffBase time.Duration
}

// Base is the queue's key prefix.
func (d Def) Prefix() string {
	if d.Namespace != "" {
		return d.Namespace
	}
	return Prefix(d.Env)
}
func (d Def) Base() string              { return d.Prefix() + "q:" + d.Name + ":" }
func (d Def) WakeChannel() string       { return d.Base() + "wake" }
func (d Def) DayKey(t time.Time) string { return d.Prefix() + "qday:" + t.UTC().Format("20060102") }

// IsAlarms reports whether d is the environment's alarm queue.
func (d Def) IsAlarms() bool { return d.Name == AlarmQueue }

func (d Def) maxAttempts() int {
	if d.MaxAttempts > 0 {
		return d.MaxAttempts
	}
	return DefaultMaxAttempts
}

func (d Def) retention() time.Duration {
	if d.Retention > 0 {
		return d.Retention
	}
	return DefaultRetention
}

func (d Def) backoffBase() time.Duration {
	if d.BackoffBase > 0 {
		return d.BackoffBase
	}
	return BackoffBase
}

// AlarmDef is the environment's alarm queue with a target's timeout.
func AlarmDef(envID string, timeout time.Duration) Def {
	return Def{Env: envID, Name: AlarmQueue, Mode: ModePush, BatchSize: 1, Concurrency: DefaultConcurrency,
		MaxAttempts: AlarmAttempts, Timeout: timeout, Retention: DefaultRetention, BackoffBase: AlarmBackoffBase}
}

// String is for logs.
func (d Def) String() string { return d.Env + "/" + d.Name }

// ValidPrefix binds a generated namespace to one environment, without Redis glob syntax.
func ValidPrefix(env, prefix string) bool {
	if prefix == Prefix(env) {
		return true
	}
	base := "e-g:" + env + ":"
	if !strings.HasPrefix(prefix, base) || !strings.HasSuffix(prefix, ":") {
		return false
	}
	generation := strings.TrimSuffix(strings.TrimPrefix(prefix, base), ":")
	if len(generation) != 20 {
		return false
	}
	for _, r := range generation {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}
