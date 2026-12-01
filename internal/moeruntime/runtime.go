// Package moeruntime executes capability-free JavaScript hooks. Every kind uses
// `export default function(input) { return value }`; results must be synchronous
// JSON. Callers validate their kind-specific schema and enforce concurrency and
// process isolation. VM limits are approximate, not OS resource limits.
package moeruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/MoeForge/moejs"
)

const (
	Request        = "request"
	Webhook        = "webhook"
	Deploy         = "deploy"
	Notification   = "notification"
	OTelSampling   = "otel_sampling"
	OTelAlert      = "otel_alert"
	OTelErrorGroup = "otel_error_group"
)

// Limits may lower the defaults; larger values are clamped to those ceilings.
// Zero selects the default. Negative values are invalid.
type Limits struct {
	SourceBytes, InputBytes, OutputBytes, OutputNodes int
	MemoryBytes                                       int64
	Timeout, CompileTimeout                           time.Duration
}

// Error deliberately never retains engine errors, source, or input data.
type Error struct{ Code string }

func (e *Error) Error() string  { return "script " + e.Code }
func failure(code string) error { return &Error{Code: code} }

func bounded(v, ceiling int) int {
	if v == 0 || v > ceiling {
		return ceiling
	}
	return v
}
func (l Limits) normalize() (Limits, error) {
	if l.SourceBytes < 0 || l.InputBytes < 0 || l.OutputBytes < 0 || l.OutputNodes < 0 || l.MemoryBytes < 0 || l.Timeout < 0 || l.CompileTimeout < 0 {
		return l, failure("invalid_limits")
	}
	l.SourceBytes = bounded(l.SourceBytes, 64<<10)
	l.InputBytes = bounded(l.InputBytes, 128<<10)
	l.OutputBytes = bounded(l.OutputBytes, 32<<10)
	l.OutputNodes = bounded(l.OutputNodes, 4096)
	if l.MemoryBytes == 0 || l.MemoryBytes > 16<<20 {
		l.MemoryBytes = 16 << 20
	}
	if l.Timeout == 0 || l.Timeout > 250*time.Millisecond {
		l.Timeout = 250 * time.Millisecond
	}
	if l.CompileTimeout == 0 || l.CompileTimeout > time.Second {
		l.CompileTimeout = time.Second
	}
	return l, nil
}

// Execute installs no host globals, module resolver, timers, console, or I/O.
// The deadline includes compilation, module initialization, and serialization.
// Compilation has an additional deadline; its allocations are not VM-budgeted.
func Execute(ctx context.Context, kind, source string, input json.RawMessage, limits Limits) (out json.RawMessage, err error) {
	defer func() {
		if recover() != nil {
			out = nil
			err = failure("internal")
		}
	}()
	switch kind {
	case Request, Webhook, Deploy, Notification, OTelSampling, OTelAlert, OTelErrorGroup:
	default:
		return nil, failure("invalid_kind")
	}
	l, err := limits.normalize()
	if err != nil {
		return nil, err
	}
	if len(source) > l.SourceBytes {
		return nil, failure("source_limit")
	}
	if len(input) > l.InputBytes {
		return nil, failure("input_limit")
	}
	if !json.Valid(input) {
		return nil, failure("invalid_input")
	}
	ctx, cancel := context.WithTimeout(ctx, l.Timeout)
	defer cancel()
	compileCtx, stopCompile := context.WithTimeout(ctx, l.CompileTimeout)
	mod, err := moejs.CompileWith("hook.js", source, moejs.CompileOptions{Context: compileCtx})
	compileErr := compileCtx.Err()
	stopCompile()
	if compileErr != nil {
		return nil, failure("timeout")
	}
	if err != nil {
		return nil, failure("syntax")
	}
	mod, err = moejs.Link(mod, nil)
	if err != nil {
		return nil, failure("imports_disabled")
	}
	hook, err := mod.Hook("default")
	if err != nil {
		return nil, failure("invalid_export")
	}
	rt := moejs.NewRuntime(moejs.Options{MemoryLimit: l.MemoryBytes, DisableDynamicCode: true, TimeZone: time.UTC})
	stop := context.AfterFunc(ctx, func() { rt.Interrupt(context.DeadlineExceeded) })
	defer stop()
	classify := func(err error) error {
		if ctx.Err() != nil {
			return failure("timeout")
		}
		if errors.Is(err, moejs.ErrMemoryLimit) {
			return failure("memory_limit")
		}
		if errors.Is(err, moejs.ErrTooLarge) {
			return failure("output_limit")
		}
		return failure("execution_failed")
	}
	if err = rt.Load(mod); err != nil {
		return nil, classify(err)
	}
	arg, err := rt.ParseJSON(input)
	if err != nil {
		return nil, classify(err)
	}
	result, err := rt.Call(hook, arg)
	if err != nil {
		return nil, classify(err)
	}
	if _, _, promise := moejs.PromiseResult(result); promise {
		return nil, failure("async_result")
	}
	// Serialize once: getters and toJSON must not run twice with different results.
	// The VM memory budget and deadline remain active while they run.
	data, err := rt.AppendJSONWith(nil, result, moejs.JSONOptions{Strict: true})
	if err != nil {
		return nil, classify(err)
	}
	if len(data) > l.OutputBytes {
		return nil, failure("output_limit")
	}
	if err = countNodes(ctx, data, l.OutputNodes); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, failure("timeout")
	}
	return json.RawMessage(data), nil
}

// Counting serialized tokens avoids executing user getters a second time.
func countNodes(ctx context.Context, data []byte, limit int) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	nodes := 0
	// Stack tracks whether an object's next string token is a key.
	type frame struct{ object, key bool }
	var stack []frame
	for {
		if ctx.Err() != nil {
			return failure("timeout")
		}
		token, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return failure("invalid_result")
		}
		if d, ok := token.(json.Delim); ok && (d == '}' || d == ']') {
			stack = stack[:len(stack)-1]
			continue
		}
		if len(stack) > 0 && stack[len(stack)-1].object {
			f := &stack[len(stack)-1]
			if f.key {
				f.key = false
				continue
			}
			f.key = true
		}
		nodes++
		if nodes > limit {
			return failure("output_limit")
		}
		if d, ok := token.(json.Delim); ok {
			stack = append(stack, frame{object: d == '{', key: d == '{'})
		}
	}
}
