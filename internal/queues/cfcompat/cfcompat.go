// Package cfcompat serves the message endpoints of Cloudflare's Queues REST API on top of the
// queue engine (docs/API.md "Cloudflare Queues compatibility"), so code written against
// api.cloudflare.com/client/v4 (curl, fetch, the official `cloudflare` SDKs) works against
// Berth by changing the base URL and the token:
//
//	POST /client/v4/accounts/{account_id}/queues/{queue_id}/messages        push
//	POST /client/v4/accounts/{account_id}/queues/{queue_id}/messages/batch  bulk push
//	POST /client/v4/accounts/{account_id}/queues/{queue_id}/messages/pull   pull (lease)
//	POST /client/v4/accounts/{account_id}/queues/{queue_id}/messages/ack    ack + retry
//
// Two places serve it with the same Handler: the agent's config listener (apps inside Berth,
// BERTH_CONFIG_TOKEN, the environment the request comes from) and the panel (anyone, with a
// project API token scoped to one environment). A Resolver authenticates the request and finds
// the queue; everything after that, the envelope, the error codes and the engine calls, is
// here.
package cfcompat

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/evumi/berth/internal/queues"
)

// Prefix is where the API is mounted.
const Prefix = "/client/v4"

// Perm is what a request needs from its token.
type Perm string

// Permissions of a token.
const (
	PermSend    Perm = "queues:send"    // push, bulk push
	PermConsume Perm = "queues:consume" // pull, ack
)

// ValidPerm reports whether p is a known permission.
func ValidPerm(p string) bool { return Perm(p) == PermSend || Perm(p) == PermConsume }

// Limits (docs/API.md "Cloudflare Queues compatibility").
const (
	DefaultPullBatch = 5 // Cloudflare's default batch_size
	MaxAcks          = 100
	maxPushRequest   = 1 << 20 // one message: 256 KiB of body, base64, JSON
	maxBatchRequest  = 4 << 20
	maxSmallRequest  = 64 << 10
	opTimeout        = 15 * time.Second
)

// Cloudflare error codes (developers.cloudflare.com/queues/reference/error-codes, and the
// API's generic 7003 and 10000).
const (
	CodeNoRoute          = 7003  // no route for the URI (also an account that is not the token's)
	CodeMethod           = 7001  // method not allowed
	CodeAuth             = 10000 // authentication error
	CodeQueueNotFound    = 10104 // QueueNotFound
	CodeUnauthorized     = 10106 // Unauthorized: the token may not do this
	CodeQueueIDMalformed = 10107 // QueueIDMalformed
	CodeMetadataInvalid  = 10203 // MessageMetadataInvalid: content type, delay
	CodeMessageSize      = 10204 // MessageSizeOutOfBounds
	CodeBatchSize        = 10205 // BatchSizeOutOfBounds (bytes)
	CodeBatchCount       = 10206 // BatchCountOutOfBounds
	CodeBodyInvalid      = 10207 // JSONRequestBodyInvalid
	CodeBodyMalformed    = 10208 // JSONRequestBodyMalformed
	CodeOverloaded       = 10250 // QueueOverloaded (rate limited)
	CodeStorageLimit     = 10251 // QueueStorageLimitExceeded (the project's Valkey is full)
	CodeLimitExceeded    = 10253 // FreeTierLimitExceeded (the environment's daily messages)
	CodeInternal         = 15000 // UnknownInternalError
)

// Error is a refusal in Cloudflare's shape.
type Error struct {
	Status  int
	Code    int
	Message string
	// RetryAfter sets Retry-After (seconds) when > 0.
	RetryAfter int
	// NoRetry prevents compatible SDKs from retrying an ambiguous mutation.
	NoRetry bool
}

func (e *Error) Error() string { return fmt.Sprintf("%d %d %s", e.Status, e.Code, e.Message) }

// Errf returns an *Error.
func Errf(status, code int, format string, a ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, a...)}
}

// Common refusals for resolvers.
var (
	ErrNoToken     = &Error{Status: http.StatusUnauthorized, Code: CodeAuth, Message: "Authentication error: an Authorization: Bearer <token> header is required"}
	ErrBadToken    = &Error{Status: http.StatusForbidden, Code: CodeAuth, Message: "Authentication error: the token is not valid (unknown, expired or revoked)"}
	ErrNoQueue     = &Error{Status: http.StatusNotFound, Code: CodeQueueNotFound, Message: "Queue does not exist in this environment"}
	ErrRateLimited = &Error{Status: http.StatusTooManyRequests, Code: CodeOverloaded, Message: "too many requests; back off and retry", RetryAfter: 1}
	ErrUnavailable = &Error{Status: http.StatusServiceUnavailable, Code: CodeInternal, Message: "the queue backend (the project's Valkey) is not available yet; retry shortly", RetryAfter: 5}
	ErrDisabled    = &Error{Status: http.StatusNotFound, Code: CodeQueueNotFound, Message: "queues are not enabled for this project"}
)

// NoPerm refuses a token without p.
func NoPerm(p Perm) *Error {
	return Errf(http.StatusForbidden, CodeUnauthorized, "Unauthorized: the token does not have the %s permission", p)
}

var projectIDRE = regexp.MustCompile(`^prj_[a-z2-7]{20}$`)

// CheckAccount accepts any account_id except a Berth project id other than projectID (the
// token's project), which is "not found" like an account the token cannot reach.
func CheckAccount(accountID, projectID string) error {
	if projectIDRE.MatchString(accountID) && accountID != projectID {
		return Errf(http.StatusNotFound, CodeNoRoute, "Could not route to /accounts/%s: the account is not this token's project", accountID)
	}
	return nil
}

// Queue is the queue a request reaches, found and authorized by a Resolver.
type Queue struct {
	Def    queues.Def
	Exec   queues.Execer
	Key    []byte // the environment's message key
	AAD    func(id string) queues.AAD
	PerDay int    // the environment's daily message limit (0: none)
	Node   string // delivery log
	// Sent runs after messages were stored (the agent wakes its dispatcher); may be nil.
	Sent func()
}

// Resolver authenticates r for perm, checks the account (CheckAccount) and finds the queue
// (queueID is a queue name). Refusals are *Error; any other error is a 500.
type Resolver interface {
	Resolve(r *http.Request, accountID, queueID string, perm Perm) (*Queue, error)
}

// Handler serves Prefix.
type Handler struct {
	Resolver Resolver
	Now      func() time.Time
	Log      *slog.Logger
}

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// ---- envelope ----

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type envelope struct {
	Success  bool       `json:"success"`
	Errors   []apiError `json:"errors"`
	Messages []string   `json:"messages"`
	Result   any        `json:"result"`
}

func writeEnv(w http.ResponseWriter, status int, e envelope) {
	if e.Errors == nil {
		e.Errors = []apiError{}
	}
	if e.Messages == nil {
		e.Messages = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(e)
}

func ok(w http.ResponseWriter, result any) {
	writeEnv(w, http.StatusOK, envelope{Success: true, Result: result})
}

// WriteError answers err in Cloudflare's envelope (an *Error, or a 500 for anything else).
func WriteError(w http.ResponseWriter, err error) {
	var e *Error
	if !errors.As(err, &e) {
		e = &Error{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "internal error"}
	}
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", fmt.Sprint(e.RetryAfter))
	}
	if e.NoRetry {
		w.Header().Set("X-Should-Retry", "false")
	}
	writeEnv(w, e.Status, envelope{Errors: []apiError{{Code: e.Code, Message: e.Message}}})
}

// ---- routing ----

var queueIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	rest, found := strings.CutPrefix(r.URL.Path, Prefix+"/accounts/")
	parts := strings.Split(rest, "/")
	// {account}/queues/{queue}/messages[/op]
	if !found || len(parts) < 4 || len(parts) > 5 || parts[1] != "queues" || parts[3] != "messages" || parts[0] == "" {
		WriteError(w, Errf(http.StatusNotFound, CodeNoRoute, "No route for the URI"))
		return
	}
	account, queueID, op := parts[0], parts[2], ""
	if len(parts) == 5 {
		op = parts[4]
	}
	var perm Perm
	switch op {
	case "", "batch":
		perm = PermSend
	case "pull", "ack":
		perm = PermConsume
	case "peek", "purge":
		WriteError(w, Errf(http.StatusNotImplemented, CodeNoRoute, "messages/%s is not supported by Berth's Cloudflare Queues compatibility layer; use the queue's page in the Berth panel", op))
		return
	default:
		WriteError(w, Errf(http.StatusNotFound, CodeNoRoute, "No route for the URI"))
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		WriteError(w, Errf(http.StatusMethodNotAllowed, CodeMethod, "Method not allowed: use POST"))
		return
	}
	if !queueIDRE.MatchString(queueID) {
		WriteError(w, Errf(http.StatusBadRequest, CodeQueueIDMalformed, "The queue ID in the request URL is not a valid queue identifier (the queue name)"))
		return
	}
	q, err := h.Resolver.Resolve(r, account, queueID, perm)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), opTimeout)
	defer cancel()
	switch op {
	case "":
		err = h.push(ctx, w, r, q)
	case "batch":
		err = h.batch(ctx, w, r, q)
	case "pull":
		err = h.pull(ctx, w, r, q)
	case "ack":
		err = h.ack(ctx, w, r, q)
	}
	if err != nil {
		h.fail(w, r, err)
	}
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	var e *Error
	if !errors.As(err, &e) && h.Log != nil {
		h.Log.Warn("cloudflare queues compat", "path", r.URL.Path, "err", err)
	}
	WriteError(w, err)
}

// engineErr maps the engine's errors.
func engineErr(err error) error {
	switch {
	case errors.Is(err, queues.ErrDurabilityUnknown):
		return &Error{Status: http.StatusServiceUnavailable, Code: CodeInternal, Message: queues.ErrDurabilityUnknown.Error(), NoRetry: true}
	case errors.Is(err, queues.ErrFull):
		return Errf(http.StatusTooManyRequests, CodeStorageLimit, "Queue storage limit exceeded: the project's Valkey memory limit is reached")
	case errors.Is(err, queues.ErrQuota):
		return Errf(http.StatusTooManyRequests, CodeLimitExceeded, "the environment's daily message limit is reached")
	case errors.Is(err, context.DeadlineExceeded):
		return Errf(http.StatusGatewayTimeout, CodeInternal, "the queue backend did not answer in time")
	}
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return Errf(http.StatusBadGateway, CodeInternal, "the queue backend (the project's Valkey) did not answer")
}

// readBody decodes the JSON body (empty: {}) into v.
func readBody(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	var b []byte
	if r.Body != nil {
		var err error
		b, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				return Errf(http.StatusRequestEntityTooLarge, CodeBatchSize, "the request body is larger than %d bytes", limit)
			}
			return Errf(http.StatusBadRequest, CodeBodyMalformed, "could not read the request body")
		}
	}
	if len(bytes.TrimSpace(b)) == 0 {
		b = []byte("{}")
	}
	if err := json.Unmarshal(b, v); err != nil {
		var synErr *json.SyntaxError
		if errors.As(err, &synErr) {
			return Errf(http.StatusBadRequest, CodeBodyMalformed, "Request body is not valid JSON")
		}
		return Errf(http.StatusBadRequest, CodeBodyInvalid, "Request JSON body does not match the expected schema: %s", schemaMsg(err))
	}
	return nil
}

func schemaMsg(err error) string {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) && te.Field != "" {
		return fmt.Sprintf("%s must be %s", te.Field, jsonKind(te.Type.Kind().String()))
	}
	return "wrong types"
}

func jsonKind(k string) string {
	switch {
	case strings.HasPrefix(k, "int"), strings.HasPrefix(k, "uint"), strings.HasPrefix(k, "float"):
		return "a number"
	case k == "slice":
		return "an array"
	case k == "struct", k == "map":
		return "an object"
	case k == "string":
		return "a string"
	}
	return "of another type"
}

// ---- push ----

// message is one message in Cloudflare's shape (plus Berth's dedup_id).
type message struct {
	Body         json.RawMessage `json:"body"`
	ContentType  string          `json:"content_type"`
	DelaySeconds *float64        `json:"delay_seconds"`
	DedupID      string          `json:"dedup_id"`
}

func parse(m message, def *float64, field string) (queues.Message, error) {
	if m.ContentType == "v8" {
		return queues.Message{}, Errf(http.StatusBadRequest, CodeMetadataInvalid,
			"%scontent_type v8: v8 serialization is only available between Workers; send json, text or bytes", prefix(field))
	}
	out, ierr := queues.ParseMessage(queues.MessageInput{Body: m.Body, ContentType: m.ContentType, DelaySeconds: m.DelaySeconds, DedupID: m.DedupID}, def, field)
	if ierr == nil {
		return out, nil
	}
	switch {
	case ierr.TooLarge:
		return queues.Message{}, Errf(http.StatusRequestEntityTooLarge, CodeMessageSize, "Message size out of bounds: %s", ierr.Error())
	case strings.HasSuffix(ierr.Field, "content_type"), strings.HasSuffix(ierr.Field, "delay_seconds"):
		return queues.Message{}, Errf(http.StatusBadRequest, CodeMetadataInvalid, "Invalid message metadata: %s", ierr.Error())
	}
	return queues.Message{}, Errf(http.StatusBadRequest, CodeBodyInvalid, "Request JSON body does not match the expected schema: %s", ierr.Error())
}

func prefix(field string) string {
	if field == "" {
		return ""
	}
	return field + "."
}

func (h *Handler) publish(ctx context.Context, q *Queue, ms []queues.Message) error {
	now := h.now()
	messages := make([]queues.New, 0, len(ms))
	for _, m := range ms {
		id := queues.NewID()
		sealed, err := queues.Seal(q.Key, q.AAD(id), m.Payload)
		if err != nil {
			return err
		}
		messages = append(messages, queues.New{ID: id, Sealed: sealed, Size: len(m.Payload.Body), Delay: m.Delay, DedupID: m.DedupID})
	}
	if _, err := queues.PublishBatch(ctx, q.Exec, q.Def, messages, now, q.PerDay); err != nil {
		return engineErr(err)
	}
	if q.Sent != nil {
		q.Sent()
	}
	return nil
}

func (h *Handler) push(ctx context.Context, w http.ResponseWriter, r *http.Request, q *Queue) error {
	var in message
	if err := readBody(w, r, maxPushRequest, &in); err != nil {
		return err
	}
	m, err := parse(in, nil, "")
	if err != nil {
		return err
	}
	if err := h.publish(ctx, q, []queues.Message{m}); err != nil {
		return err
	}
	ok(w, struct{}{})
	return nil
}

func (h *Handler) batch(ctx context.Context, w http.ResponseWriter, r *http.Request, q *Queue) error {
	var in struct {
		Messages     []message `json:"messages"`
		DelaySeconds *float64  `json:"delay_seconds"`
	}
	if err := readBody(w, r, maxBatchRequest, &in); err != nil {
		return err
	}
	if len(in.Messages) == 0 || len(in.Messages) > queues.MaxBatch {
		return Errf(http.StatusBadRequest, CodeBatchCount, "Batch count out of bounds: messages must hold 1 to %d messages", queues.MaxBatch)
	}
	if _, ierr := queues.ParseDelaySeconds(in.DelaySeconds, queues.MaxDelay, "delay_seconds"); ierr != nil {
		return Errf(http.StatusBadRequest, CodeMetadataInvalid, "Invalid batch delay: %s", ierr.Error())
	}
	ms := make([]queues.Message, 0, len(in.Messages))
	for i, m := range in.Messages {
		pm, err := parse(m, in.DelaySeconds, fmt.Sprintf("messages[%d]", i))
		if err != nil {
			return err
		}
		ms = append(ms, pm)
	}
	if err := h.publish(ctx, q, ms); err != nil {
		return err
	}
	ok(w, struct{}{})
	return nil
}

// ---- pull ----

type pulled struct {
	ID          string            `json:"id"`
	LeaseID     string            `json:"lease_id"`
	Body        string            `json:"body"`
	Attempts    int               `json:"attempts"`
	TimestampMS int64             `json:"timestamp_ms"`
	Metadata    map[string]string `json:"metadata"`
}

// PullBody is a pulled message's body as Cloudflare's REST API sends it: text as the string,
// json and bytes base64 (RFC 4648 standard alphabet) of the JSON text or the bytes.
func PullBody(p queues.Payload) string {
	if p.ContentType == queues.ContentText {
		return string(p.Body)
	}
	return base64.StdEncoding.EncodeToString(p.Body)
}

func (h *Handler) pull(ctx context.Context, w http.ResponseWriter, r *http.Request, q *Queue) error {
	var in struct {
		BatchSize           *int   `json:"batch_size"`
		VisibilityTimeoutMS *int64 `json:"visibility_timeout_ms"`
	}
	if err := readBody(w, r, maxSmallRequest, &in); err != nil {
		return err
	}
	if q.Def.Mode != queues.ModePull {
		return Errf(http.StatusConflict, CodeBodyInvalid, "queue %s has a push consumer (Berth POSTs its batches to a service); switch it to pull on the queue's page to pull it over HTTP", q.Def.Name)
	}
	n, vis := DefaultPullBatch, queues.DefaultVisibility
	if in.BatchSize != nil {
		if *in.BatchSize < 1 || *in.BatchSize > queues.MaxBatch {
			return Errf(http.StatusBadRequest, CodeBodyInvalid, "batch_size must be 1 to %d", queues.MaxBatch)
		}
		n = *in.BatchSize
	}
	if in.VisibilityTimeoutMS != nil {
		v := time.Duration(*in.VisibilityTimeoutMS) * time.Millisecond
		if v < queues.MinVisibility || v > queues.MaxVisibility {
			return Errf(http.StatusBadRequest, CodeBodyInvalid, "visibility_timeout_ms must be %d to %d", queues.MinVisibility.Milliseconds(), queues.MaxVisibility.Milliseconds())
		}
		vis = v
	}
	cl, err := queues.Claim(ctx, q.Exec, q.Def, h.now(), n, vis, 0, 0, q.Node)
	if err != nil {
		return engineErr(err)
	}
	out := make([]pulled, 0, len(cl))
	for _, c := range cl {
		p, err := queues.Open(q.Key, q.AAD(c.ID), c.Sealed)
		if err != nil {
			continue // a payload that does not open: it expires to the DLQ
		}
		out = append(out, pulled{ID: c.ID, LeaseID: c.Lease(), Body: PullBody(p), Attempts: c.Attempt, TimestampMS: c.Published.UnixMilli(),
			Metadata: map[string]string{"CF-Content-Type": p.ContentType, "CF-sourceMessageSource": "api"}})
	}
	res := map[string]any{"messages": out}
	if len(cl) == 0 {
		// Claim found no messages; skip the extra Backlog round-trip.
		res["message_backlog_count"] = int64(0)
	} else if b, err := queues.Backlog(ctx, q.Exec, q.Def); err == nil {
		res["message_backlog_count"] = b
	}
	ok(w, res)
	return nil
}

// ---- ack ----

// leaseRef is {"lease_id"} (a bare string is accepted too).
type leaseRef struct {
	LeaseID      string   `json:"lease_id"`
	DelaySeconds *float64 `json:"delay_seconds"`
}

func (l *leaseRef) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		l.LeaseID = s
		return nil
	}
	type plain leaseRef
	return json.Unmarshal(b, (*plain)(l))
}

const (
	warnUnknown = "lease not found: it expired (the message is visible again or was handed out with a new lease), was already settled, or is not a lease of this queue"
	warnFormat  = "not a Berth lease_id"
)

func (h *Handler) ack(ctx context.Context, w http.ResponseWriter, r *http.Request, q *Queue) error {
	var in struct {
		Acks    []leaseRef `json:"acks"`
		Retries []leaseRef `json:"retries"`
	}
	if err := readBody(w, r, maxSmallRequest, &in); err != nil {
		return err
	}
	if len(in.Acks) > MaxAcks || len(in.Retries) > MaxAcks {
		return Errf(http.StatusBadRequest, CodeBatchCount, "at most %d acks and %d retries per request", MaxAcks, MaxAcks)
	}
	warnings := map[string]string{}
	var acks, retries []string
	var delays []time.Duration
	for _, a := range in.Acks {
		if _, _, valid := queues.ParseLease(a.LeaseID); !valid {
			warnings[a.LeaseID] = warnFormat
			continue
		}
		acks = append(acks, a.LeaseID)
	}
	for _, rt := range in.Retries {
		if _, _, valid := queues.ParseLease(rt.LeaseID); !valid {
			warnings[rt.LeaseID] = warnFormat
			continue
		}
		d := time.Duration(-1) // the queue's backoff
		if rt.DelaySeconds != nil {
			dd, ierr := queues.ParseDelaySeconds(rt.DelaySeconds, queues.MaxDelay, "retries.delay_seconds")
			if ierr != nil {
				return Errf(http.StatusBadRequest, CodeMetadataInvalid, "Invalid message metadata: %s", ierr.Error())
			}
			d = dd
		}
		retries = append(retries, rt.LeaseID)
		delays = append(delays, d)
	}
	now := h.now()
	res := struct {
		AckCount   int               `json:"ackCount"`
		RetryCount int               `json:"retryCount"`
		Warnings   map[string]string `json:"warnings"`
	}{Warnings: warnings}
	done, err := queues.AckEach(ctx, q.Exec, q.Def, now, queues.Outcome{Result: "ack", Node: q.Node}, acks...)
	if err != nil {
		return engineErr(err)
	}
	for i, d := range done {
		if d {
			res.AckCount++
		} else {
			warnings[acks[i]] = warnUnknown
		}
	}
	settled, _, err := queues.FailEach(ctx, q.Exec, q.Def, now, queues.Outcome{Result: "retry", Node: q.Node}, delays, retries...)
	if err != nil {
		return engineErr(err)
	}
	for i, s := range settled {
		if s {
			res.RetryCount++
		} else {
			warnings[retries[i]] = warnUnknown
		}
	}
	ok(w, res)
	return nil
}
