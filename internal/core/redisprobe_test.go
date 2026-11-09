package core

import "testing"

// The member scripts compute the same values with sha256sum:
//
//	p=$(printf 'berth-probe:%s' "$REDIS_PASSWORD" | sha256sum | cut -c1-64)
//	h=$(printf '%s' "$p" | sha256sum | cut -c1-64)
func TestRedisProbePassword(t *testing.T) {
	if got := RedisProbePassword("secret"); got != "5f5401c420b8042c250dc56e204866d22ade2d1a837f0867be463ff2d8c1385e" {
		t.Fatalf("probe password %q", got)
	}
	if got := RedisProbePasswordHash("secret"); got != "9660d70d8e13d82719bbe23d097fdb3b5f7bf1e54d507aa5ed1ccf10aa624eac" {
		t.Fatalf("probe password hash %q", got)
	}
}
