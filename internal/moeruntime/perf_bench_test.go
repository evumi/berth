package moeruntime

import (
	"context"
	"encoding/json"
	"testing"
)

func BenchmarkMoEExecuteRepeated(b *testing.B) {
	const source = `
const blockedPrefixes = ["/internal", "/admin/debug", "/.env", "/wp-admin"];
const apiPattern = /^\/api\/v[12]\/[a-z0-9_-]+/;

export default function(input) {
  const p = input.path || "/";
  for (let i = 0; i < blockedPrefixes.length; i++) {
    if (p.startsWith(blockedPrefixes[i])) {
      return { action: "block", status: 403 };
    }
  }
  if (input.method === "GET" && apiPattern.test(p)) {
    return { action: "allow" };
  }
  if (p === "/old-home") {
    return { action: "redirect", status: 301, location: "/home" };
  }
  return { action: "allow" };
}
`
	input := json.RawMessage(`{"method":"GET","host":"app.example.com","path":"/api/v1/items","client_ip":"203.0.113.10","service_id":"svc_1","environment_id":"env_1"}`)
	ctx := context.Background()

	out, err := Execute(ctx, Request, source, input, Limits{})
	if err != nil || string(out) != `{"action":"allow"}` {
		b.Fatalf("warmup failed: out=%s err=%v", out, err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := Execute(ctx, Request, source, input, Limits{})
		if err != nil || len(out) == 0 {
			b.Fatalf("Execute failed: out=%s err=%v", out, err)
		}
	}
}
