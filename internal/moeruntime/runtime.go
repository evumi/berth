// Package moeruntime executes capability-free JavaScript hooks. Every kind uses
// `export default function(input) { return value }`; results must be synchronous
// JSON. Callers validate their kind-specific schema and enforce concurrency and
// process isolation. VM limits are approximate, not OS resource limits.
package moeruntime

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/MoeForge/moejs"
)

const (
	compiledModCacheMax      = 256
	compiledModCacheMaxBytes = 8 << 20
)

type compiledModEntry struct {
	key    [32]byte
	source string
	bytes  int
	mod    *moejs.Module
	hook   moejs.Hook
	elem   *list.Element
}

type compiledModCache struct {
	mu      sync.RWMutex
	lru     *list.List
	entries map[[32]byte]*compiledModEntry
	bytes   int
	maxEnts int
	maxByte int
}

func newCompiledModCache(maxEntries, maxBytes int) *compiledModCache {
	return &compiledModCache{
		lru:     list.New(),
		entries: make(map[[32]byte]*compiledModEntry, 64),
		maxEnts: maxEntries,
		maxByte: maxBytes,
	}
}

var modCache = newCompiledModCache(compiledModCacheMax, compiledModCacheMaxBytes)

func estimatedModBytes(source string) int {
	return len(source)*4 + 4096
}

func (c *compiledModCache) get(key [32]byte, source string) (*moejs.Module, moejs.Hook, bool) {
	c.mu.RLock()
	e, ok := c.entries[key]
	var mod *moejs.Module
	var hook moejs.Hook
	if ok && e.source == source {
		mod, hook = e.mod, e.hook
	} else {
		ok = false
	}
	c.mu.RUnlock()
	if !ok {
		return nil, moejs.Hook{}, false
	}
	if c.mu.TryLock() {
		if cur, exists := c.entries[key]; exists && cur.mod == mod {
			c.lru.MoveToFront(cur.elem)
		}
		c.mu.Unlock()
	}
	return mod, hook, true
}

func (c *compiledModCache) put(key [32]byte, source string, mod *moejs.Module, hook moejs.Hook) {
	est := estimatedModBytes(source)
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur, ok := c.entries[key]; ok {
		if cur.source == source {
			c.lru.MoveToFront(cur.elem)
			return
		}
		c.lru.Remove(cur.elem)
		c.bytes -= cur.bytes
		delete(c.entries, key)
	}
	if c.maxByte > 0 && est > c.maxByte {
		return
	}
	e := &compiledModEntry{key: key, source: source, bytes: est, mod: mod, hook: hook}
	e.elem = c.lru.PushFront(e)
	c.entries[key] = e
	c.bytes += est
	for (c.maxEnts > 0 && c.lru.Len() > c.maxEnts) || (c.maxByte > 0 && c.bytes > c.maxByte) {
		back := c.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*compiledModEntry)
		c.lru.Remove(back)
		c.bytes -= old.bytes
		delete(c.entries, old.key)
	}
}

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
	if ctx.Err() != nil {
		return nil, failure("timeout")
	}
	// Compiled, linked moejs.Module and moejs.Hook values are immutable and safe to
	// reuse across fresh per-execution moejs.Runtime instances.
	srcKey := sha256.Sum256([]byte(source))
	mod, hook, cached := modCache.get(srcKey, source)
	if !cached {
		compileCtx, stopCompile := context.WithTimeout(ctx, l.CompileTimeout)
		mod, err = moejs.CompileWith("hook.js", source, moejs.CompileOptions{Context: compileCtx})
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
		hook, err = mod.Hook("default")
		if err != nil {
			return nil, failure("invalid_export")
		}
		modCache.put(srcKey, source, mod, hook)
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
// Uses a zero-allocation byte scanner over strict JSON emitted by moejs.
func countNodes(ctx context.Context, data []byte, limit int) error {
	if ctx.Err() != nil {
		return failure("timeout")
	}
	// Stack frames: 'K' = object expecting key, 'V' = object expecting value, '[' = array.
	var stackBuf [64]byte
	stack := stackBuf[:0]
	nodes := 0
	n := len(data)
	for i := 0; i < n; {
		c := data[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',' || c == ':' {
			i++
			continue
		}
		if c == '}' {
			if len(stack) == 0 || (stack[len(stack)-1] != 'K' && stack[len(stack)-1] != 'V') {
				return failure("invalid_result")
			}
			stack = stack[:len(stack)-1]
			i++
			continue
		}
		if c == ']' {
			if len(stack) == 0 || stack[len(stack)-1] != '[' {
				return failure("invalid_result")
			}
			stack = stack[:len(stack)-1]
			i++
			continue
		}
		if len(stack) > 0 && stack[len(stack)-1] == 'K' {
			if c != '"' {
				return failure("invalid_result")
			}
			i++
			for i < n && data[i] != '"' {
				if data[i] == '\\' {
					i += 2
				} else {
					i++
				}
			}
			if i >= n {
				return failure("invalid_result")
			}
			i++ // closing quote
			stack[len(stack)-1] = 'V'
			continue
		}
		if len(stack) > 0 && stack[len(stack)-1] == 'V' {
			stack[len(stack)-1] = 'K'
		}
		nodes++
		if nodes > limit {
			return failure("output_limit")
		}
		if nodes&255 == 0 && ctx.Err() != nil {
			return failure("timeout")
		}
		switch c {
		case '{':
			stack = append(stack, 'K')
			i++
		case '[':
			stack = append(stack, '[')
			i++
		case '"':
			i++
			for i < n && data[i] != '"' {
				if data[i] == '\\' {
					i += 2
				} else {
					i++
				}
			}
			if i >= n {
				return failure("invalid_result")
			}
			i++
		case 't', 'f', 'n', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			i++
			for i < n {
				ch := data[i]
				if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == ',' || ch == '}' || ch == ']' {
					break
				}
				i++
			}
		default:
			return failure("invalid_result")
		}
	}
	if len(stack) != 0 {
		return failure("invalid_result")
	}
	return nil
}
