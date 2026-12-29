package queues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// Execer runs commands in order on one connection, one reply per command: the
// agent's connection as the environment's user, or ValkeyExec as the admin user.
// Implementations must not reconnect or retry any command in the pipeline:
// WAITAOF confirms only the writes made on that same connection.
type Execer interface {
	Exec(ctx context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error)
}

// Errors the callers map to answers.
var (
	ErrQuota    = errors.New("queues: the environment's daily message limit is reached")
	ErrFull     = errors.New("queues: the project's Valkey memory limit is reached")
	ErrNotFound = errors.New("queues: not found")
)

func ms(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

func dms(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

var (
	cmdEVAL           = []byte("EVAL")
	cmdEVALSHA        = []byte("EVALSHA")
	cmdWAITAOF        = []byte("WAITAOF")
	argZero           = []byte("0")
	argOne            = []byte("1")
	argTwo            = []byte("2")
	argEmpty          = []byte{}
	argWaitAOFTimeout = []byte("5000")
)

type scriptCall struct {
	script luaScript
	cmd    [][]byte
}

func eval(script string, keys []string, args ...string) [][]byte {
	out := make([][]byte, 0, 3+len(keys)+len(args))
	out = append(out, cmdEVAL, []byte(script), []byte(strconv.Itoa(len(keys))))
	for _, k := range keys {
		out = append(out, []byte(k))
	}
	for _, a := range args {
		out = append(out, []byte(a))
	}
	return out
}

func callScript(sc luaScript, keys []string, args ...string) scriptCall {
	out := make([][]byte, 0, 3+len(keys)+len(args))
	var nk []byte
	switch len(keys) {
	case 0:
		nk = argZero
	case 1:
		nk = argOne
	case 2:
		nk = argTwo
	default:
		nk = []byte(strconv.Itoa(len(keys)))
	}
	out = append(out, cmdEVALSHA, sc.sha, nk)
	for _, k := range keys {
		out = append(out, []byte(k))
	}
	for _, a := range args {
		out = append(out, []byte(a))
	}
	return scriptCall{script: sc, cmd: out}
}

func oneScript(ctx context.Context, ex Execer, call scriptCall) (*agentpb.ValkeyReply, error) {
	r, err := ex.Exec(ctx, call.cmd)
	if err != nil {
		return nil, err
	}
	if len(r) != 1 {
		return nil, errors.New("queues: unexpected number of replies")
	}
	if isNoScript(r[0]) {
		call.cmd[0] = cmdEVAL
		call.cmd[1] = call.script.src
		r, err = ex.Exec(ctx, call.cmd)
		if err != nil {
			return nil, err
		}
		if len(r) != 1 {
			return nil, errors.New("queues: unexpected number of replies")
		}
	}
	return r[0], replyErr(r[0])
}

func one(ctx context.Context, ex Execer, cmd [][]byte) (*agentpb.ValkeyReply, error) {
	r, err := ex.Exec(ctx, cmd)
	if err != nil {
		return nil, err
	}
	if len(r) != 1 {
		return nil, errors.New("queues: unexpected number of replies")
	}
	return r[0], replyErr(r[0])
}

func replyErr(r *agentpb.ValkeyReply) error {
	e := r.GetError()
	switch {
	case e == "":
		return nil
	case strings.HasPrefix(e, "OOM"), strings.Contains(e, "OOM command not allowed"):
		return ErrFull
	case strings.Contains(e, "QUOTA"):
		return ErrQuota
	}
	return fmt.Errorf("valkey: %s", firstLine(e))
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// hashTTL keeps a message for its retention after it becomes due.
func hashTTL(ret, delay time.Duration) time.Duration {
	if delay < 0 {
		delay = 0
	}
	return ret + delay
}

// New is a message to store, already sealed for its id.
type New struct {
	ID      string
	Sealed  []byte
	Size    int // body bytes (stats, claim budget)
	Delay   time.Duration
	DedupID string
}

// Publish stores a message; for a dedup id seen within 24 h it returns the first id and true.
func Publish(ctx context.Context, ex Execer, d Def, m New, now time.Time, dailyLimit int) (string, bool, error) {
	out, err := PublishBatch(ctx, ex, d, []New{m}, now, dailyLimit)
	if err != nil {
		return "", false, err
	}
	return out[0].ID, out[0].Deduplicated, nil
}

// Published is the stable message identity returned after local persistence.
type Published struct {
	ID           string
	Deduplicated bool
}

// PublishBatch writes every message on one connection and waits once for local
// AOF persistence. Validation belongs to callers; a failure can leave a partial
// batch, so clients must keep each message's dedup_id when retrying.
func PublishBatch(ctx context.Context, ex Execer, d Def, messages []New, now time.Time, dailyLimit int) ([]Published, error) {
	if len(messages) == 0 || len(messages) > MaxBatch {
		return nil, errors.New("queues: 1 to 100 messages")
	}
	calls := make([]scriptCall, len(messages))
	// Pack all 15-arg command slices and formatted integers into flat slabs to cut allocations.
	argSlab := make([][]byte, len(messages)*15)
	numBuf := make([]byte, 0, len(messages)*16)
	baseBytes := []byte(d.Base())
	dayBytes := []byte(d.DayKey(now))
	nowBytes := []byte(ms(now))
	ret := d.retention()
	retBytes := []byte(dms(ret))
	limBytes := []byte(strconv.Itoa(dailyLimit))
	dedupWinBytes := []byte(dms(DedupWindow))
	for i, m := range messages {
		var dueBytes, ttlBytes []byte
		if m.Delay <= 0 {
			dueBytes = nowBytes
			ttlBytes = retBytes
		} else {
			start := len(numBuf)
			numBuf = strconv.AppendInt(numBuf, now.Add(m.Delay).UnixMilli(), 10)
			dueBytes = numBuf[start:len(numBuf):len(numBuf)]
			start = len(numBuf)
			numBuf = strconv.AppendInt(numBuf, hashTTL(ret, m.Delay).Milliseconds(), 10)
			ttlBytes = numBuf[start:len(numBuf):len(numBuf)]
		}
		dedupBytes := argEmpty
		if m.DedupID != "" {
			dedupBytes = []byte(m.DedupID)
		}
		sizeStart := len(numBuf)
		numBuf = strconv.AppendInt(numBuf, int64(m.Size), 10)
		sizeBytes := numBuf[sizeStart:len(numBuf):len(numBuf)]

		cmd := argSlab[i*15 : (i+1)*15 : (i+1)*15]
		cmd[0] = cmdEVALSHA
		cmd[1] = scPublish.sha
		cmd[2] = argTwo
		cmd[3] = baseBytes
		cmd[4] = dayBytes
		cmd[5] = []byte(m.ID)
		cmd[6] = nowBytes
		cmd[7] = dueBytes
		cmd[8] = m.Sealed
		cmd[9] = dedupBytes
		cmd[10] = ttlBytes
		cmd[11] = retBytes
		cmd[12] = limBytes
		cmd[13] = sizeBytes
		cmd[14] = dedupWinBytes
		calls[i] = scriptCall{script: scPublish, cmd: cmd}
	}
	replies, err := durableScripts(ctx, ex, calls...)
	if err != nil {
		return nil, err
	}
	out := make([]Published, 0, len(replies))
	for _, r := range replies {
		a := r.GetArray()
		if len(a) != 2 {
			return nil, ErrDurabilityUnknown
		}
		out = append(out, Published{ID: string(a[0].GetStr()), Deduplicated: a[1].GetInt() == 1})
	}
	return out, nil
}

// Claimed is a message handed to a delivery or a pull.
type Claimed struct {
	ID        string
	Sealed    []byte
	AlarmKey  string
	Attempt   int
	Published time.Time
	Due       time.Time // alarms: the scheduled time
}

// Lease is the claimed message's pull lease.
func (c Claimed) Lease() string { return Lease(c.ID, c.Attempt) }

// Claim takes up to max ready messages (after moving due and expired ones) and marks them in
// flight until now+visibility. limit > 0 caps the queue's in-flight messages (push: batches
// in flight times the batch size); wait > 0 holds back a partial batch whose oldest message
// is younger than wait.
func Claim(ctx context.Context, ex Execer, d Def, now time.Time, max int, visibility time.Duration, limit int, wait time.Duration, node string) ([]Claimed, error) {
	b := d.Base()
	nowMS := []byte(ms(now))
	dlqCutoff := []byte(ms(now.Add(-d.retention())))
	// Fast read-only check: skip scriptClaim on idle queues with nothing ready, due,
	// expired, or expired in the DLQ.
	check, err := each(ctx, ex, [][][]byte{
		{[]byte("XLEN"), []byte(b + "ready")},
		{[]byte("ZRANGEBYSCORE"), []byte(b + "delayed"), []byte("-inf"), nowMS, []byte("LIMIT"), []byte("0"), []byte("1")},
		{[]byte("ZRANGEBYSCORE"), []byte(b + "inflight"), []byte("-inf"), nowMS, []byte("LIMIT"), []byte("0"), []byte("1")},
		{[]byte("ZRANGEBYSCORE"), []byte(b + "dlq"), []byte("-inf"), dlqCutoff, []byte("LIMIT"), []byte("0"), []byte("1")},
	})
	if err != nil {
		return nil, err
	}
	if check[0].GetInt() == 0 && len(check[1].GetArray()) == 0 && len(check[2].GetArray()) == 0 && len(check[3].GetArray()) == 0 {
		return nil, nil
	}
	// Skip WAITAOF on single-node Valkey (at-least-once redelivery on crash), while preserving
	// WAITAOF whenever ReplicaAcks() > 0 so replicated failover never drops claimed state.
	r, err := replicatedOrFastScript(ctx, ex, callScript(scClaim, []string{b}, ms(now), strconv.Itoa(max), dms(visibility),
		strconv.Itoa(limit), strconv.Itoa(ClaimBudget), strconv.Itoa(d.maxAttempts()), dms(d.retention()), node, dms(wait)))
	if err != nil {
		return nil, err
	}
	var out []Claimed
	for _, e := range r.GetArray() {
		f := e.GetArray()
		if len(f) != 6 {
			return nil, errors.New("queues: unexpected claim reply")
		}
		c, _ := strconv.ParseInt(string(f[4].GetStr()), 10, 64)
		w, _ := strconv.ParseInt(string(f[5].GetStr()), 10, 64)
		cl := Claimed{ID: string(f[0].GetStr()), Sealed: f[1].GetStr(), AlarmKey: string(f[2].GetStr()),
			Attempt: int(f[3].GetInt()), Published: time.UnixMilli(c).UTC()}
		if w > 0 {
			cl.Due = time.UnixMilli(w).UTC()
		}
		out = append(out, cl)
	}
	return out, nil
}

// Tick moves due delayed messages to ready and expired in-flight ones back (or to the DLQ).
func Tick(ctx context.Context, ex Execer, d Def, now time.Time, node string) error {
	b := d.Base()
	nowMS := []byte(ms(now))
	dlqCutoff := []byte(ms(now.Add(-d.retention())))
	// Fast read-only check: skip scriptTick when 0 messages would move and no expired DLQ
	// entries need trimming.
	check, err := each(ctx, ex, [][][]byte{
		{[]byte("ZRANGEBYSCORE"), []byte(b + "delayed"), []byte("-inf"), nowMS, []byte("LIMIT"), []byte("0"), []byte("1")},
		{[]byte("ZRANGEBYSCORE"), []byte(b + "inflight"), []byte("-inf"), nowMS, []byte("LIMIT"), []byte("0"), []byte("1")},
		{[]byte("ZRANGEBYSCORE"), []byte(b + "dlq"), []byte("-inf"), dlqCutoff, []byte("LIMIT"), []byte("0"), []byte("1")},
	})
	if err != nil {
		return err
	}
	if len(check[0].GetArray()) == 0 && len(check[1].GetArray()) == 0 && len(check[2].GetArray()) == 0 {
		return nil
	}
	// Skip WAITAOF on single-node Valkey, while preserving WAITAOF whenever ReplicaAcks() > 0.
	_, err = replicatedOrFastScript(ctx, ex, callScript(scTick, []string{b}, ms(now), strconv.Itoa(d.maxAttempts()), dms(d.retention()), node))
	return err
}

// Outcome is what one delivery attempt (or a pull's ack / retry) reports.
type Outcome struct {
	Result   string // ok | failed | retry | ack
	Status   int
	Duration time.Duration
	Error    string
	Node     string
}

// Ack settles in-flight messages (delivered or acknowledged). ids are message ids or leases;
// those not in flight (or of an older attempt) are ignored.
func Ack(ctx context.Context, ex Execer, d Def, now time.Time, o Outcome, ids ...string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	args := []string{ms(now), o.Result, strconv.Itoa(o.Status), dms(o.Duration), o.Node}
	r, err := durableOneScript(ctx, ex, callScript(scAck, []string{d.Base()}, append(args, ids...)...))
	if err != nil {
		return 0, err
	}
	return int(r.GetInt()), nil
}

// Fail gives in-flight messages (ids or leases) another attempt after delay (< 0: the
// backoff), or dead-letters those that used their last attempt.
func Fail(ctx context.Context, ex Execer, d Def, now time.Time, o Outcome, delay time.Duration, ids ...string) (retried, dead int, err error) {
	if len(ids) == 0 {
		return 0, 0, nil
	}
	dl := "-1"
	if delay >= 0 {
		dl = dms(delay)
	}
	args := []string{ms(now), o.Result, strconv.Itoa(o.Status), dms(o.Duration), o.Node, o.Error,
		strconv.Itoa(d.maxAttempts()), dms(d.retention()), dl, dms(d.backoffBase())}
	r, err := durableOneScript(ctx, ex, callScript(scFail, []string{d.Base()}, append(args, ids...)...))
	if err != nil {
		return 0, 0, err
	}
	a := r.GetArray()
	if len(a) != 2 {
		return 0, 0, errors.New("queues: unexpected fail reply")
	}
	return int(a[0].GetInt()), int(a[1].GetInt()), nil
}

// Release gives back in-flight messages that never reached a consumer; the attempt does not
// count. A lease that ran out and was claimed again is left to its new holder.
func Release(ctx context.Context, ex Execer, d Def, now time.Time, delay time.Duration, reason string, leases ...string) error {
	if len(leases) == 0 {
		return nil
	}
	_, err := durableOneScript(ctx, ex, callScript(scRelease, []string{d.Base()}, append([]string{ms(now), dms(delay), reason}, leases...)...))
	return err
}

// SetAlarm replaces the key's pending alarm (d is the environment's alarm queue).
func SetAlarm(ctx context.Context, ex Execer, d Def, key string, m New, due, now time.Time, dailyLimit int) (bool, error) {
	r, err := durableOneScript(ctx, ex, callScript(scAlarmSet, []string{d.Base(), d.DayKey(now)},
		key, m.ID, ms(now), ms(due), string(m.Sealed), dms(hashTTL(d.retention(), due.Sub(now))), strconv.Itoa(m.Size), strconv.Itoa(dailyLimit)))
	if err != nil {
		return false, err
	}
	a := r.GetArray()
	if len(a) != 2 {
		return false, errors.New("queues: unexpected alarm reply")
	}
	return a[1].GetInt() == 1, nil
}

// Alarm is a pending alarm.
type Alarm struct {
	Key    string
	ID     string
	At     time.Time
	Sealed []byte
}

// GetAlarm returns the key's pending alarm (ErrNotFound when none).
func GetAlarm(ctx context.Context, ex Execer, d Def, key string) (*Alarm, error) {
	r, err := oneScript(ctx, ex, callScript(scAlarmGet, []string{d.Base()}, key))
	if err != nil {
		return nil, err
	}
	a := r.GetArray()
	if r.GetIsNil() || len(a) != 3 {
		return nil, ErrNotFound
	}
	due, _ := strconv.ParseFloat(string(a[1].GetStr()), 64)
	return &Alarm{Key: key, ID: string(a[0].GetStr()), At: time.UnixMilli(int64(due)).UTC(), Sealed: a[2].GetStr()}, nil
}

// CancelAlarm removes the key's pending alarm (ErrNotFound when none).
func CancelAlarm(ctx context.Context, ex Execer, d Def, key string) error {
	r, err := durableOneScript(ctx, ex, callScript(scAlarmCancel, []string{d.Base()}, key))
	if err != nil {
		return err
	}
	if r.GetInt() == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- management (the panel) ----

// Stats are a queue's current counts and its last hour.
type Stats struct {
	Ready       int64 `json:"ready"`
	InFlight    int64 `json:"in_flight"`
	Delayed     int64 `json:"delayed"`
	Dead        int64 `json:"dead"`
	Delivered1h int64 `json:"delivered_1h"`
	Failed1h    int64 `json:"failed_1h"`
}

// Minute is one minute of the series.
type Minute struct {
	Minute    time.Time `json:"minute"`
	Published int64     `json:"published"`
	Delivered int64     `json:"delivered"`
	Failed    int64     `json:"failed"`
}

// ReadStats reads the counts and the last 60 minutes (oldest first).
func ReadStats(ctx context.Context, ex Execer, d Def, now time.Time) (*Stats, []Minute, error) {
	b := d.Base()
	cmds := [][][]byte{
		{[]byte("XLEN"), []byte(b + "ready")},
		{[]byte("ZCARD"), []byte(b + "inflight")},
		{[]byte("ZCARD"), []byte(b + "delayed")},
		// Entries older than the retention have no message left.
		{[]byte("ZCOUNT"), []byte(b + "dlq"), []byte("(" + ms(now.Add(-d.retention()))), []byte("+inf")},
	}
	cur := now.UnixMilli() / 60000
	for i := int64(59); i >= 0; i-- {
		cmds = append(cmds, [][]byte{[]byte("HMGET"), []byte(b + "st:" + strconv.FormatInt(cur-i, 10)), []byte("pub"), []byte("ok"), []byte("fail")})
	}
	r, err := ex.Exec(ctx, cmds...)
	if err != nil {
		return nil, nil, err
	}
	if len(r) != len(cmds) {
		return nil, nil, errors.New("queues: unexpected number of replies")
	}
	for _, x := range r {
		if err := replyErr(x); err != nil {
			return nil, nil, err
		}
	}
	st := &Stats{Ready: r[0].GetInt(), InFlight: r[1].GetInt(), Delayed: r[2].GetInt(), Dead: r[3].GetInt()}
	series := make([]Minute, 0, 60)
	for i, x := range r[4:] {
		m := Minute{Minute: time.UnixMilli((cur - 59 + int64(i)) * 60000).UTC()}
		if f := x.GetArray(); len(f) == 3 {
			m.Published, m.Delivered, m.Failed = num(f[0]), num(f[1]), num(f[2])
		}
		st.Delivered1h += m.Delivered
		st.Failed1h += m.Failed
		series = append(series, m)
	}
	return st, series, nil
}

func num(r *agentpb.ValkeyReply) int64 {
	if r.GetIsInt() {
		return r.GetInt()
	}
	n, _ := strconv.ParseInt(string(r.GetStr()), 10, 64)
	return n
}

// Delivery is one record of the delivery log.
type Delivery struct {
	MessageID  string `json:"message_id"`
	Attempt    int    `json:"attempt"`
	Source     string `json:"source"`
	Result     string `json:"result"`
	Status     int    `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error"`
	At         int64  `json:"at"`
	NodeID     string `json:"node_id"`
}

// Deliveries returns the newest records of the delivery log.
func Deliveries(ctx context.Context, ex Execer, d Def, limit int) ([]Delivery, error) {
	r, err := one(ctx, ex, [][]byte{[]byte("LRANGE"), []byte(d.Base() + "log"), []byte("0"), []byte(strconv.Itoa(limit - 1))})
	if err != nil {
		return nil, err
	}
	out := []Delivery{}
	for _, e := range r.GetArray() {
		var dl Delivery
		if json.Unmarshal(e.GetStr(), &dl) == nil {
			out = append(out, dl)
		}
	}
	return out, nil
}

// Info is a stored message's metadata (and payload when asked).
type Info struct {
	ID         string
	AlarmKey   string
	Attempts   int
	Published  time.Time
	Size       int
	LastStatus int
	LastError  string
	Reason     string
	DeadAt     time.Time
	State      string // ready | in_flight | delayed | dead
	Sealed     []byte
}

var infoFields = []string{"k", "a", "c", "n", "ls", "le", "r", "x", "p"}

func infoCmds(b, id string, payload bool) [][][]byte {
	args := [][]byte{[]byte("HMGET"), []byte(b + "m:" + id)}
	n := len(infoFields)
	if !payload {
		n--
	}
	for _, f := range infoFields[:n] {
		args = append(args, []byte(f))
	}
	return [][][]byte{args,
		{[]byte("ZSCORE"), []byte(b + "inflight"), []byte(id)},
		{[]byte("ZSCORE"), []byte(b + "delayed"), []byte(id)},
		{[]byte("ZSCORE"), []byte(b + "dlq"), []byte(id)},
	}
}

func parseInfo(id string, r []*agentpb.ValkeyReply) *Info {
	f := r[0].GetArray()
	if len(f) < 8 || f[1].GetIsNil() {
		return nil
	}
	s := func(i int) string { return string(f[i].GetStr()) }
	n := func(i int) int64 { v, _ := strconv.ParseInt(s(i), 10, 64); return v }
	in := &Info{ID: id, AlarmKey: s(0), Attempts: int(n(1)), Published: time.UnixMilli(n(2)).UTC(), Size: int(n(3)),
		LastStatus: int(n(4)), LastError: s(5), Reason: s(6), State: "ready"}
	if x := n(7); x > 0 {
		in.DeadAt = time.UnixMilli(x).UTC()
	}
	if len(f) > 8 {
		in.Sealed = f[8].GetStr()
	}
	switch {
	case !r[3].GetIsNil():
		in.State = "dead"
	case !r[1].GetIsNil():
		in.State = "in_flight"
	case !r[2].GetIsNil():
		in.State = "delayed"
	}
	return in
}

// GetMessage returns a stored message with its payload (ErrNotFound when gone).
func GetMessage(ctx context.Context, ex Execer, d Def, id string) (*Info, error) {
	r, err := ex.Exec(ctx, infoCmds(d.Base(), id, true)...)
	if err != nil {
		return nil, err
	}
	if len(r) != 4 {
		return nil, errors.New("queues: unexpected number of replies")
	}
	in := parseInfo(id, r)
	if in == nil {
		return nil, ErrNotFound
	}
	return in, nil
}

// DeadLetters lists the DLQ newest first from offset; next is the following offset (0 at the end).
func DeadLetters(ctx context.Context, ex Execer, d Def, offset, limit int) ([]Info, int, error) {
	b := d.Base()
	r, err := one(ctx, ex, [][]byte{[]byte("ZREVRANGE"), []byte(b + "dlq"), []byte(strconv.Itoa(offset)), []byte(strconv.Itoa(offset + limit - 1))})
	if err != nil {
		return nil, 0, err
	}
	ids := r.GetArray()
	out := []Info{}
	if len(ids) == 0 {
		return out, 0, nil
	}
	var cmds [][][]byte
	for _, id := range ids {
		cmds = append(cmds, infoCmds(b, string(id.GetStr()), false)...)
	}
	rs, err := ex.Exec(ctx, cmds...)
	if err != nil {
		return nil, 0, err
	}
	if len(rs) != len(cmds) {
		return nil, 0, errors.New("queues: unexpected number of replies")
	}
	for i, id := range ids {
		if in := parseInfo(string(id.GetStr()), rs[4*i:4*i+4]); in != nil {
			out = append(out, *in)
		}
	}
	next := 0
	if len(ids) == limit {
		next = offset + limit
	}
	return out, next, nil
}

// Replay puts dead-lettered messages back (all: up to 1000 per call).
func Replay(ctx context.Context, ex Execer, d Def, now time.Time, all bool, ids ...string) (int, error) {
	r, err := durableOneScript(ctx, ex, callScript(scReplay, []string{d.Base()}, append([]string{ms(now), dms(d.retention()), flag(all)}, ids...)...))
	if err != nil {
		return 0, err
	}
	return int(r.GetInt()), nil
}

// Purge deletes dead-lettered messages (all: up to 1000 per call).
func Purge(ctx context.Context, ex Execer, d Def, all bool, ids ...string) (int, error) {
	r, err := durableOneScript(ctx, ex, callScript(scPurge, []string{d.Base()}, append([]string{flag(all)}, ids...)...))
	if err != nil {
		return 0, err
	}
	return int(r.GetInt()), nil
}

func flag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// Alarms lists pending alarms by due time from offset; next is the following offset (0 at
// the end).
func Alarms(ctx context.Context, ex Execer, d Def, offset, limit int) ([]Alarm, int, error) {
	b := d.Base()
	r, err := one(ctx, ex, [][]byte{[]byte("ZRANGE"), []byte(b + "alarms"), []byte(strconv.Itoa(offset)), []byte(strconv.Itoa(offset + limit - 1)), []byte("WITHSCORES")})
	if err != nil {
		return nil, 0, err
	}
	a := r.GetArray()
	out := []Alarm{}
	if len(a) == 0 {
		return out, 0, nil
	}
	var cmds [][][]byte
	for i := 0; i+1 < len(a); i += 2 {
		cmds = append(cmds, [][]byte{[]byte("GET"), []byte(b + "al:" + string(a[i].GetStr()))})
	}
	ids, err := ex.Exec(ctx, cmds...)
	if err != nil {
		return nil, 0, err
	}
	for i := 0; i+1 < len(a); i += 2 {
		due, _ := strconv.ParseFloat(string(a[i+1].GetStr()), 64)
		al := Alarm{Key: string(a[i].GetStr()), At: time.UnixMilli(int64(due)).UTC()}
		if j := i / 2; j < len(ids) {
			al.ID = string(ids[j].GetStr())
		}
		out = append(out, al)
	}
	next := 0
	if len(a)/2 == limit {
		next = offset + limit
	}
	return out, next, nil
}

// DeleteData removes every key of the queue (admin only: it scans).
func DeleteData(ctx context.Context, ex Execer, d Def) error {
	_, err := durableOneScript(ctx, ex, callScript(scDeleteQueue, nil, globEscape(d.Base())))
	return err
}

// DeleteEnvData removes every queue and alarm key of an environment (admin only).
func DeleteEnvData(ctx context.Context, ex Execer, envID string) error {
	return DeleteNamespaceData(ctx, ex, Prefix(envID))
}

// DeleteNamespaceData removes only the named environment generation's queues and alarms.
func DeleteNamespaceData(ctx context.Context, ex Execer, prefix string) error {
	_, err := durableOneScript(ctx, ex, callScript(scDeleteQueue, nil, globEscape(prefix+"q:")))
	return err
}

func globEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// AckEach is Ack with one result per lease (the Cloudflare compatibility layer reports a
// warning for each lease that settled nothing): one script call per lease in one pipeline.
func AckEach(ctx context.Context, ex Execer, d Def, now time.Time, o Outcome, leases ...string) ([]bool, error) {
	if len(leases) == 0 {
		return nil, nil
	}
	calls := make([]scriptCall, len(leases))
	baseBytes := []byte(d.Base())
	nowBytes := []byte(ms(now))
	resBytes := []byte(o.Result)
	statusBytes := []byte(strconv.Itoa(o.Status))
	durBytes := []byte(dms(o.Duration))
	nodeBytes := []byte(o.Node)
	for i, l := range leases {
		calls[i] = scriptCall{
			script: scAck,
			cmd:    [][]byte{cmdEVALSHA, scAck.sha, argOne, baseBytes, nowBytes, resBytes, statusBytes, durBytes, nodeBytes, []byte(l)},
		}
	}
	rs, err := durableScripts(ctx, ex, calls...)
	if err != nil {
		return nil, err
	}
	out := make([]bool, len(rs))
	for i, r := range rs {
		out[i] = r.GetInt() > 0
	}
	return out, nil
}

// FailEach is Fail with one delay and one result per lease: settled reports whether the
// lease was in flight (retried or, out of attempts, dead-lettered).
func FailEach(ctx context.Context, ex Execer, d Def, now time.Time, o Outcome, delays []time.Duration, leases ...string) (settled []bool, dead int, err error) {
	if len(leases) == 0 {
		return nil, 0, nil
	}
	if len(delays) != len(leases) {
		return nil, 0, errors.New("queues: one delay per lease")
	}
	calls := make([]scriptCall, len(leases))
	baseBytes := []byte(d.Base())
	nowBytes := []byte(ms(now))
	resBytes := []byte(o.Result)
	statusBytes := []byte(strconv.Itoa(o.Status))
	durBytes := []byte(dms(o.Duration))
	nodeBytes := []byte(o.Node)
	errBytes := []byte(o.Error)
	maxAttBytes := []byte(strconv.Itoa(d.maxAttempts()))
	retBytes := []byte(dms(d.retention()))
	backoffBytes := []byte(dms(d.backoffBase()))
	negOne := []byte("-1")
	for i, l := range leases {
		dl := negOne
		if delays[i] >= 0 {
			dl = []byte(dms(delays[i]))
		}
		calls[i] = scriptCall{
			script: scFail,
			cmd:    [][]byte{cmdEVALSHA, scFail.sha, argOne, baseBytes, nowBytes, resBytes, statusBytes, durBytes, nodeBytes, errBytes, maxAttBytes, retBytes, dl, backoffBytes, []byte(l)},
		}
	}
	rs, err := durableScripts(ctx, ex, calls...)
	if err != nil {
		return nil, 0, err
	}
	settled = make([]bool, len(rs))
	for i, r := range rs {
		a := r.GetArray()
		if len(a) != 2 {
			return nil, 0, errors.New("queues: unexpected fail reply")
		}
		settled[i] = a[0].GetInt()+a[1].GetInt() > 0
		dead += int(a[1].GetInt())
	}
	return settled, dead, nil
}

// each runs a pipeline and fails on the first error reply.
func each(ctx context.Context, ex Execer, cmds [][][]byte) ([]*agentpb.ValkeyReply, error) {
	rs, err := ex.Exec(ctx, cmds...)
	if err != nil {
		return nil, err
	}
	if len(rs) != len(cmds) {
		return nil, errors.New("queues: unexpected number of replies")
	}
	for _, r := range rs {
		if err := replyErr(r); err != nil {
			return nil, err
		}
	}
	return rs, nil
}

// Backlog is the number of messages not yet acknowledged: ready, in flight and delayed
// (Cloudflare's message_backlog_count), dead letters excluded.
func Backlog(ctx context.Context, ex Execer, d Def) (int64, error) {
	b := d.Base()
	rs, err := each(ctx, ex, [][][]byte{
		{[]byte("XLEN"), []byte(b + "ready")},
		{[]byte("ZCARD"), []byte(b + "inflight")},
		{[]byte("ZCARD"), []byte(b + "delayed")},
	})
	if err != nil {
		return 0, err
	}
	return rs[0].GetInt() + rs[1].GetInt() + rs[2].GetInt(), nil
}

// PullSeenWindow is how long after its last pull a pull queue's consumer still counts as being
// there (the panel's "has a consumer in this cell", used to route sends to the nearest cell with
// one). A pull consumer is any HTTP client, so presence can only be inferred from its pulls.
const PullSeenWindow = 5 * time.Minute

func pulledKey(d Def) []byte { return []byte(d.Base() + "pulled") }

// MarkPulled records that a consumer just pulled from the queue in this cell. The marker is a
// plain key with a TTL: it is a hint for routing, not a message, so it needs no durability wait.
func MarkPulled(ctx context.Context, ex Execer, d Def, now time.Time) error {
	_, err := one(ctx, ex, [][]byte{[]byte("SET"), pulledKey(d), []byte(ms(now)), []byte("PX"), []byte(dms(PullSeenWindow))})
	return err
}

// PulledRecently reports whether a consumer pulled from the queue in this cell within
// PullSeenWindow.
func PulledRecently(ctx context.Context, ex Execer, d Def) (bool, error) {
	r, err := one(ctx, ex, [][]byte{[]byte("EXISTS"), pulledKey(d)})
	if err != nil {
		return false, err
	}
	return num(r) > 0, nil
}
