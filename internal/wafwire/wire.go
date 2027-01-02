// Package wafwire is the bounded, versioned local plugin protocol. It never imports the WAF engine.
package wafwire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

const Protocol = 2
const MaxProfiles = 32
const MaxMessage = 4 << 20

// Concurrency is how many concurrent Coraza inspections the engine runs for a given CPU
// budget (cpu_limit / GOMAXPROCS). Both berth-waf and the agent's admission size themselves
// from this helper so they agree without an extra round trip.
//
// Inspecting is pure CPU work: more of them at once finish no sooner, they only share the CPU and
// reach their deadlines together (four 3 KiB bodies on one CPU: none finished in time with four
// slots, two thirds with one). One more than there are CPUs keeps a small request from waiting
// for a large one; the edge leaves that one to small bodies.
func Concurrency(cpu int) int { return min(max(cpu, 1)+1, 64) }

// BudgetHeader tells the engine how many milliseconds the caller will wait, so that a request
// waits for a slot and then answers "engine_wait" instead of being given up in silence. A header
// and not a field: an engine of an older release refuses fields it does not know.
const BudgetHeader = "X-Berth-Budget-Ms"

// Timing is how long a request waited for a slot of the engine and how long its rules ran.
type Timing struct {
	WaitUS int64 `json:"wait_us"`
	RunUS  int64 `json:"run_us"`
}

// ResponseTransactions is how many inspected requests the engine keeps while their responses
// are awaited (response_headers), for a plugin memory budget in MiB. The engine sizes itself
// with it (from GOMEMLIMIT, which the agent sets from the budget) and the agent admits no more
// than it, so the two agree without a round trip. A kept transaction of a request without a
// body is about 70 KiB, so budget/2 of them are a few percent of the budget; the floor is the
// fixed limit this replaced, so no budget keeps fewer than before.
func ResponseTransactions(memoryMB int) int { return min(max(memoryMB/2, 128), 2048) }

type Hello struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
}
type Configure struct {
	Profiles []core.WAFProfile `json:"profiles"`
}

// ConfigureResult reports per-profile failures. A /configure call that reaches the engine at
// all applies every profile that compiled, regardless of whether others in the same call did
// not: this is never an all-or-nothing operation, and a non-empty Failed is not itself a
// transport-level error (see Client.Call's 200 status).
type ConfigureResult struct {
	Failed []core.WAFConfigureFailure `json:"failed,omitempty"`
}
type Request struct {
	Transaction string      `json:"transaction,omitempty"`
	ProfileID   string      `json:"profile_id"`
	RequestID   string      `json:"request_id"`
	Method      string      `json:"method"`
	URI         string      `json:"uri"`
	Protocol    string      `json:"protocol"`
	Host        string      `json:"host"`
	ClientIP    string      `json:"client_ip"`
	Headers     http.Header `json:"headers"`
	Body        []byte      `json:"body"`
	Truncated   bool        `json:"truncated"`
}
type Response struct {
	Transaction string      `json:"transaction"`
	ProfileID   string      `json:"profile_id"`
	Status      int         `json:"status"`
	Protocol    string      `json:"protocol"`
	Headers     http.Header `json:"headers"`
}
type Release struct {
	Transaction string `json:"transaction"`
	ProfileID   string `json:"profile_id"`
}
type Verdict struct {
	Action  string          `json:"action"`
	Matches []core.WAFMatch `json:"matches"`
	Timing  *Timing         `json:"timing,omitempty"`
}

// Outcome names what a failed call to the engine means (core.WAFOutcome*). The engine says it in
// the body of its answer; without one, ctx tells a caller that left from a budget that ended.
func Outcome(ctx context.Context, err error) string {
	if err == nil {
		return core.WAFOutcomeOK
	}
	if o, ok := errors.AsType[interface {
		error
		WAFOutcome() string
	}](err); ok {
		return o.WAFOutcome()
	}
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return core.WAFOutcomeCanceled
	case ctx.Err() != nil:
		return core.WAFOutcomeEngineRun
	}
	return core.WAFOutcomeRPC
}

// StatusError is returned by Client.Call when the plugin responded with a non-200 status: the
// process is reachable and answered, it just rejected the request. Callers use this to tell
// "the process is fine, the request/data was bad" apart from a transport-level failure (process
// unreachable, crashed, timed out) — the latter alone is reason to consider a restart.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("WAF plugin responded %d: %s", e.Code, e.Body)
}

// WAFOutcome is the reason the engine gave.
func (e *StatusError) WAFOutcome() string {
	switch o := strings.TrimSpace(e.Body); o {
	case core.WAFOutcomeEngineWait, core.WAFOutcomeEngineRun, core.WAFOutcomeProfile, core.WAFOutcomeCanceled:
		return o
	}
	return core.WAFOutcomeError
}

type Client struct{ HTTP *http.Client }

func NewClient(socket string) *Client {
	return &Client{HTTP: &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}, MaxIdleConns: 64, MaxIdleConnsPerHost: 64, IdleConnTimeout: time.Minute}, Timeout: 30 * time.Second}}
}
func (c *Client) Close() { c.HTTP.CloseIdleConnections() }
func (c *Client) Call(ctx context.Context, path string, in, out any) error {
	var b []byte
	var err error
	method := http.MethodGet
	if in != nil {
		b, err = json.Marshal(in)
		if err != nil {
			return errors.New("encode plugin request")
		}
		method = http.MethodPost
	}
	if len(b) > MaxMessage {
		return errors.New("plugin request too large")
	}
	r, err := http.NewRequestWithContext(ctx, method, "http://plugin"+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	if d, ok := ctx.Deadline(); ok {
		// A little less than there is, so that the engine's answer arrives before the end.
		left := time.Until(d)
		r.Header.Set(BudgetHeader, strconv.FormatFloat(float64(left-min(3*time.Millisecond, left/10))/1e6, 'f', 1, 64))
	}
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return errors.New("WAF plugin unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		eb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &StatusError{Code: resp.StatusCode, Body: string(eb)}
	}
	b, err = io.ReadAll(io.LimitReader(resp.Body, MaxMessage+1))
	if err != nil || len(b) > MaxMessage {
		return errors.New("invalid plugin response")
	}
	if out != nil && json.Unmarshal(b, out) != nil {
		return errors.New("invalid plugin response")
	}
	return nil
}
