package moeruntime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
)

func TestExecute(t *testing.T) {
	for _, kind := range []string{Request, Webhook, Deploy, Notification, OTelSampling, OTelAlert, OTelErrorGroup} {
		out, err := Execute(context.Background(), kind, `export default function(input) { return {ok:input.ok,n:[1,null,true]}; }`, json.RawMessage(`{"ok":"yes"}`), Limits{})
		if err != nil || string(out) != `{"ok":"yes","n":[1,null,true]}` {
			t.Fatalf("%s: %s %v", kind, out, err)
		}
	}
	if _, err := Execute(context.Background(), "unknown_kind", `export default function(x){return x}`, json.RawMessage(`{}`), Limits{}); err == nil {
		t.Fatal("accepted unknown kind")
	}
}
func TestFailures(t *testing.T) {
	tests := []struct {
		name, source, input, code string
		limits                    Limits
	}{
		{name: "loop", source: `export default function(x){while(true){}}`, code: "timeout", limits: Limits{Timeout: 20 * time.Millisecond}},
		{name: "load loop", source: `while(true){}; export default function(x){return x}`, code: "timeout", limits: Limits{Timeout: 20 * time.Millisecond}},
		{name: "getter loop", source: `export default function(){return {get x(){while(true){}}}}`, code: "timeout", limits: Limits{Timeout: 20 * time.Millisecond}},
		{name: "memory", source: `export default function(){let a=[];while(true){a.push({a:[1,2,3,4,5]})}}`, code: "memory_limit", limits: Limits{MemoryBytes: 256 << 10}},
		{name: "import", source: `import x from 'node:fs'; export default function(){return x}`, code: "imports_disabled"},
		{name: "eval", source: `export default function(){return eval('1')}`, code: "execution_failed"},
		{name: "Function", source: `export default function(){return new Function('return 1')()}`, code: "execution_failed"},
		{name: "async", source: `export default async function(){return 1}`, code: "async_result"},
		{name: "dynamic import", source: `export default function(){return import('node:fs')}`, code: "async_result"},
		{name: "input", source: `export default function(x){return x}`, input: `"too big"`, code: "input_limit", limits: Limits{InputBytes: 2}},
		{name: "output", source: `export default function(){return 'a'.repeat(100)}`, code: "output_limit", limits: Limits{OutputBytes: 32}},
		{name: "nodes", source: `export default function(){return {a:[1,2,3],b:4}}`, code: "output_limit", limits: Limits{OutputNodes: 5}},
		{name: "secret", source: `export default function(x){throw new Error(x.secret)}`, input: `{"secret":"PRIVATE_SECRET"}`, code: "execution_failed"},
		{name: "undefined", source: `export default function(){}`, code: "execution_failed"},
		{name: "source", source: strings.Repeat(" ", 100), code: "source_limit", limits: Limits{SourceBytes: 10}},
		// Unbounded recursion stops at the engine's call depth (4096) or, with a small budget,
		// at the memory limit, which counts the register stack: never a Go stack overflow.
		{name: "recursion", source: `function f(n){return f(n+1)+1} export default function(){return f(0)}`, code: "execution_failed"},
		{name: "recursion memory", source: `function f(n){return f(n+1)+1} export default function(){return f(0)}`, code: "memory_limit", limits: Limits{MemoryBytes: 256 << 10}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := tt.input
			if input == "" {
				input = `{}`
			}
			out, err := Execute(context.Background(), Request, tt.source, json.RawMessage(input), tt.limits)
			var e *Error
			if !errors.As(err, &e) || e.Code != tt.code || out != nil {
				t.Fatalf("output=%s err=%v want=%s", out, err, tt.code)
			}
			if strings.Contains(err.Error(), "PRIVATE_SECRET") {
				t.Fatal("leaked secret")
			}
		})
	}
}

// Ordinary deep recursion fits (moejs v0.1.0's call depth is 4096), and a regular expression
// that backtracks exponentially in a backtracking engine finishes well within the deadline.
func TestDepthAndRegex(t *testing.T) {
	for _, tt := range []struct{ source, want string }{
		{`function f(n){return n==0?0:f(n-1)+1} export default function(){return f(3000)}`, `3000`},
		{`export default function(){return /(a+)+$/.test('a'.repeat(40)+'b')}`, `false`},
	} {
		// The first run in a process is many times slower, on a busy machine with the race detector
		// over 100 ms: it only warms up. The deadline is the one scripts have.
		_, _ = Execute(context.Background(), Request, tt.source, json.RawMessage(`{}`), Limits{})
		out, err := Execute(context.Background(), Request, tt.source, json.RawMessage(`{}`), Limits{})
		if err != nil || string(out) != tt.want {
			t.Fatalf("%s: %s %v", tt.source, out, err)
		}
	}
}
func TestIsolation(t *testing.T) {
	source := `let calls=0;export default function(){globalThis.mine=(globalThis.mine||0)+1;return {calls:++calls,mine:globalThis.mine,env:typeof process,net:typeof fetch,fs:typeof require,console:typeof console,timer:typeof setTimeout}}`
	for range 2 {
		out, err := Execute(context.Background(), Deploy, source, json.RawMessage(`{}`), Limits{})
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err = json.Unmarshal(out, &got); err != nil {
			t.Fatal(err)
		}
		if got["calls"] != float64(1) || got["mine"] != float64(1) {
			t.Fatalf("state leaked: %s", out)
		}
		for _, key := range []string{"env", "net", "fs", "console", "timer"} {
			if got[key] != "undefined" {
				t.Fatalf("capability %s present: %s", key, out)
			}
		}
	}
}
func TestCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Execute(ctx, Deploy, `export default function(x){return x}`, json.RawMessage(`{}`), Limits{})
	var e *Error
	if !errors.As(err, &e) || e.Code != "timeout" {
		t.Fatal(err)
	}
}
func TestNodeCount(t *testing.T) {
	for _, data := range []string{`{"a":[1,2],"b":{"c":true}}`, `[{},[],"x",null,1]`} {
		if err := countNodes(context.Background(), []byte(data), 6); err != nil {
			t.Fatal(err)
		}
		if err := countNodes(context.Background(), []byte(data), 5); err == nil {
			t.Fatal("missing node limit")
		}
	}
}

func TestCompiledModCacheByteCap(t *testing.T) {
	const capBytes = 100 << 10
	c := newCompiledModCache(compiledModCacheMax, capBytes)
	pad := strings.Repeat("a", 8<<10) // ~36 KiB estimated per entry
	var keys [][32]byte
	var sources []string
	for i := range 10 {
		src := fmt.Sprintf("export default function(){ return '%s-%d'; }", pad, i)
		key := sha256.Sum256([]byte(src))
		keys = append(keys, key)
		sources = append(sources, src)
		c.put(key, src, nil, moejs.Hook{})
		if c.bytes > capBytes {
			t.Fatalf("after put %d: cache bytes %d exceeded cap %d", i, c.bytes, capBytes)
		}
	}
	if len(c.entries) >= 10 || len(c.entries) == 0 {
		t.Fatalf("expected byte-cap eviction before 256 entries, got len=%d bytes=%d", len(c.entries), c.bytes)
	}
	if _, _, ok := c.get(keys[0], sources[0]); ok {
		t.Fatal("oldest entry should have been evicted by byte cap")
	}
	if _, _, ok := c.get(keys[len(keys)-1], sources[len(sources)-1]); !ok {
		t.Fatal("newest entry should remain cached")
	}
	// Oversized entry exceeding maxByte must not evict existing entries.
	prevLen := len(c.entries)
	huge := strings.Repeat("x", capBytes)
	hugeKey := sha256.Sum256([]byte(huge))
	c.put(hugeKey, huge, nil, moejs.Hook{})
	if len(c.entries) != prevLen {
		t.Fatalf("oversized entry should not evict existing entries: got %d, want %d", len(c.entries), prevLen)
	}
}
