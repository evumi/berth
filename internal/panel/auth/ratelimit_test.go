package auth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func loginReq(remote, xff string) *http.Request {
	r := httptest.NewRequest("POST", "/api/v1/auth/login", nil)
	r.RemoteAddr = remote
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	return r
}

func TestLoginBackoffPerPair(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLoginLimiter(func() time.Time { return now })
	r := loginReq("203.0.113.9:1234", "")
	for i := 0; i < loginFree; i++ {
		if ok, _ := l.AllowLogin(r, "ada@x.io", false); !ok {
			t.Fatalf("denied at %d", i)
		}
	}
	ok, wait := l.AllowLogin(r, " ADA@x.io ", false)
	if ok || wait != time.Second {
		t.Fatalf("11th: ok=%v wait=%v", ok, wait)
	}
	now = now.Add(time.Second)
	if ok, _ := l.AllowLogin(r, "ada@x.io", false); !ok {
		t.Fatal("not allowed after the backoff")
	}
	now = now.Add(time.Second)
	if ok, wait := l.AllowLogin(r, "ada@x.io", false); ok || wait != time.Second {
		t.Fatalf("backoff did not double: ok=%v wait=%v", ok, wait)
	}
	// a success forgets the pair
	l.LoginSucceeded(r, "ada@x.io")
	if ok, _ := l.AllowLogin(r, "ada@x.io", false); !ok {
		t.Fatal("still limited after a successful login")
	}
	// quiet time forgets it too
	for i := 0; i < 30; i++ {
		l.AllowLogin(r, "bob@x.io", false)
		now = now.Add(time.Minute)
	}
	now = now.Add(loginForget + time.Second)
	if ok, _ := l.AllowLogin(r, "bob@x.io", false); !ok {
		t.Fatal("not forgotten after quiet time")
	}
}

// One attacker hammering an account from many addresses must not lock its owner out: the owner's
// browser with a known-device cookie goes straight through, a fresh browser waits a bounded
// time. The per-email cap still stops the attacker's addresses.
func TestLoginAttackerCannotLockOutOwner(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLoginLimiter(func() time.Time { return now })
	for i := 0; i < loginEmailCap; i++ {
		r := loginReq(fmt.Sprintf("198.51.100.%d:1", i%50), "")
		if ok, _ := l.AllowLogin(r, "victim@x.io", false); !ok {
			t.Fatalf("attempt %d denied early", i)
		}
	}
	if ok, _ := l.AllowLogin(loginReq("198.51.100.1:1", ""), "victim@x.io", false); ok {
		t.Fatal("per-email cap not enforced for the attacker")
	}
	if ok, _ := l.AllowLogin(loginReq("192.0.2.77:1", ""), "victim@x.io", true); !ok {
		t.Fatal("owner with a known-device cookie locked out")
	}
	ok, wait := l.AllowLogin(loginReq("192.0.2.78:1", ""), "victim@x.io", false)
	if ok || wait <= 0 || wait > loginThrottleWait {
		t.Fatalf("fresh browser: ok=%v wait=%v", ok, wait)
	}
	now = now.Add(wait)
	if ok, _ := l.AllowLogin(loginReq("192.0.2.78:1", ""), "victim@x.io", false); !ok {
		t.Fatal("fresh browser still refused after its wait")
	}
}

// Review 2026-10-26 (round 2): the per-email cap applied only to pairs already seen and IPv6
// clients were keyed by full address, so 5,000 addresses of one /64 got 50,000 guesses in a
// window (reviewer: 5,090 allowed against a cap of 100).
func TestLoginIPv6RotationIsCapped(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLoginLimiter(func() time.Time { return now })
	allowed := 0
	for i := 0; i < 5000; i++ {
		r := loginReq("[::1]:5555", fmt.Sprintf("2001:db8:1:2::%x", i+1))
		for j := 0; j < loginFree; j++ {
			if ok, _ := l.AllowLogin(r, "owner@x.io", false); ok {
				allowed++
			}
		}
		now = now.Add(time.Millisecond)
	}
	// one /64 is one client: its free attempts plus a few backoff steps in these 5 seconds
	if allowed > loginFree+5 {
		t.Fatalf("one /64 got %d attempts on one email", allowed)
	}
}

// Rotating across many /64s and IPv4 /24s: after loginEmailCap attempts every new client has
// to wait, so the attacker gets the cap and nothing more in a burst.
func TestLoginRotationAcrossBlocksIsCapped(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLoginLimiter(func() time.Time { return now })
	allowed := 0
	for i := 0; i < 5000; i++ {
		var r *http.Request
		if i%2 == 0 {
			r = loginReq(fmt.Sprintf("10.%d.%d.%d:1", i/65536%256, i/256%256, i%256), "")
		} else {
			r = loginReq(fmt.Sprintf("[2001:db8:%x:%x::1]:1", i/65536, i%65536), "")
		}
		if ok, _ := l.AllowLogin(r, "owner@x.io", false); ok {
			allowed++
		}
		now = now.Add(time.Millisecond)
	}
	if allowed > loginEmailCap {
		t.Fatalf("%d attempts on one email from rotating clients (cap %d)", allowed, loginEmailCap)
	}
	// Over a whole window each rotated client gets a handful at most.
	start := now
	allowed = 0
	for now.Sub(start) < loginCapWindow-time.Minute {
		for i := 0; i < 200; i++ {
			if ok, _ := l.AllowLogin(loginReq(fmt.Sprintf("172.16.%d.1:1", i), ""), "owner@x.io", false); ok {
				allowed++
			}
		}
		now = now.Add(5 * time.Second)
	}
	if allowed > 200*6 {
		t.Fatalf("%d attempts from 200 clients in one window", allowed)
	}
}

// During a sustained attack the owner's known browser always gets in, and a fresh browser of
// the owner gets in after at most loginThrottleWait, however long the attack lasts.
func TestLoginOwnerDuringSustainedAttack(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLoginLimiter(func() time.Time { return now })
	attack := func(rounds int) {
		for k := 0; k < rounds; k++ {
			for i := 0; i < 300; i++ {
				l.AllowLogin(loginReq(fmt.Sprintf("10.%d.%d.1:1", k%200, i), ""), "owner@x.io", false)
			}
			now = now.Add(time.Second)
		}
	}
	attack(60)
	owner := loginReq("[2001:db8:ffff::1]:1", "")
	if ok, _ := l.AllowLogin(owner, "owner@x.io", true); !ok {
		t.Fatal("known device refused during the attack")
	}
	l.LoginSucceeded(owner, "owner@x.io")
	fresh := loginReq("203.0.113.200:1", "")
	ok, wait := l.AllowLogin(fresh, "owner@x.io", false)
	if ok || wait > loginThrottleWait {
		t.Fatalf("fresh browser: ok=%v wait=%v", ok, wait)
	}
	// the attack goes on while the owner waits; retrying early does not extend the wait
	for waited := time.Second; waited < loginThrottleWait; waited += time.Second {
		attack(1)
		if ok, w := l.AllowLogin(fresh, "owner@x.io", false); ok || w > loginThrottleWait-waited {
			t.Fatalf("at %v: ok=%v wait=%v", waited, ok, w)
		}
	}
	attack(1)
	if ok, w := l.AllowLogin(fresh, "owner@x.io", false); !ok {
		t.Fatalf("fresh browser still refused: %v", w)
	}
	// the known device is still subject to its own pair backoff
	for i := 0; i < loginFree; i++ {
		l.AllowLogin(owner, "owner@x.io", true)
	}
	if ok, _ := l.AllowLogin(owner, "owner@x.io", true); ok {
		t.Fatal("known device skipped the pair backoff")
	}
}

func TestClientKeys(t *testing.T) {
	for in, want := range map[string][2]string{
		"203.0.113.9":            {"203.0.113.9", "203.0.113.0/24"},
		"::ffff:203.0.113.9":     {"203.0.113.9", "203.0.113.0/24"},
		"2001:db8:1:2::abcd":     {"2001:db8:1:2::/64", "2001:db8:1::/48"},
		"2001:db8:1:2:ffff::1%0": {"2001:db8:1:2::/64", "2001:db8:1::/48"},
		"garbage":                {"garbage", "garbage"},
	} {
		c, s := clientKeys(in)
		if c != want[0] || s != want[1] {
			t.Errorf("clientKeys(%q) = %s, %s; want %v", in, c, s, want)
		}
	}
}

func TestDeviceToken(t *testing.T) {
	key := DeviceKey([]byte("master key bytes"))
	now := time.Unix(1_800_000_000, 0)
	tok := NewDeviceToken(key, "usr_1", "Ada@X.io", now.Add(DeviceTTL))
	if uid, ok := VerifyDeviceToken(key, tok, " ada@x.io ", now); !ok || uid != "usr_1" {
		t.Fatalf("valid token: %q %v", uid, ok)
	}
	cases := []struct {
		name, tok, email string
		at               time.Time
		key              []byte
	}{
		{"other email", tok, "bob@x.io", now, key},
		{"expired", tok, "ada@x.io", now.Add(DeviceTTL), key},
		{"other key", tok, "ada@x.io", now, DeviceKey([]byte("x"))},
		{"no key", tok, "ada@x.io", now, nil},
		{"tampered uid", strings.Replace(tok, "d1.", "d1.x", 1), "ada@x.io", now, key},
		{"garbage", "d1.a.b.c", "ada@x.io", now, key},
		{"too long", tok + strings.Repeat("A", 300), "ada@x.io", now, key},
	}
	for _, c := range cases {
		if _, ok := VerifyDeviceToken(c.key, c.tok, c.email, c.at); ok {
			t.Errorf("%s: accepted", c.name)
		}
	}
	// a later expiry with the old MAC is refused
	parts := strings.Split(tok, ".")
	parts[2] = fmt.Sprint(now.Add(2 * DeviceTTL).Unix())
	if _, ok := VerifyDeviceToken(key, strings.Join(parts, "."), "ada@x.io", now); ok {
		t.Error("extended expiry accepted")
	}
}

// --trusted-proxy used to replace the loopback default, so naming a load balancer made every
// request through Traefik on the host key as 127.0.0.1; IPv4-mapped prefixes never matched.
func TestParseTrustedProxies(t *testing.T) {
	has := func(ps []netip.Prefix, a string) bool { return inPrefixes(netip.MustParseAddr(a), ps) }
	ps, err := ParseTrustedProxies("10.0.0.0/8, 192.0.2.7")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"127.0.0.1", "::1", "10.9.9.9", "192.0.2.7"} {
		if !has(ps, a) {
			t.Errorf("%s not trusted", a)
		}
	}
	if has(ps, "192.0.2.8") {
		t.Error("192.0.2.8 trusted")
	}
	if ps, _ := ParseTrustedProxies(""); !has(ps, "127.0.0.1") || len(ps) != 2 {
		t.Errorf("default %v", ps)
	}
	if ps, err := ParseTrustedProxies("none"); err != nil || ps == nil || len(ps) != 0 {
		t.Errorf("none: %v %v", ps, err)
	}
	ps, err = ParseTrustedProxies("::ffff:10.0.0.0/104")
	if err != nil || !has(ps, "10.1.2.3") {
		t.Fatalf("mapped prefix: %v %v", ps, err)
	}
	if got := clientIP(loginReq("[::ffff:10.1.2.3]:1", "203.0.113.5"), ps); got != "203.0.113.5" {
		t.Errorf("mapped peer: %s", got)
	}
	if got := clientIP(loginReq("127.0.0.1:1", "203.0.113.5"), ps); got != "203.0.113.5" {
		t.Errorf("loopback dropped: %s", got)
	}
	for _, v := range []string{"none,10.0.0.0/8", "10.0.0.0/33", "nope", "::ffff:0.0.0.0/8", "fe80::1%eth0/128"} {
		if _, err := ParseTrustedProxies(v); err == nil {
			t.Errorf("%q accepted", v)
		}
	}
}

// Behind Traefik every request comes from loopback: the key must be the forwarded client, and
// a direct client's X-Forwarded-For must be ignored.
func TestLoginKeyBehindProxy(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLoginLimiter(func() time.Time { return now })
	for i := 0; i < loginFree+1; i++ {
		l.AllowLogin(loginReq("127.0.0.1:5000", "203.0.113.66"), "victim@x.io", false)
	}
	if ok, _ := l.AllowLogin(loginReq("127.0.0.1:5000", "203.0.113.66"), "victim@x.io", false); ok {
		t.Fatal("attacker not limited")
	}
	if ok, _ := l.AllowLogin(loginReq("127.0.0.1:5001", "192.0.2.10"), "victim@x.io", false); !ok {
		t.Fatal("victim behind the same proxy locked out")
	}

	tests := []struct {
		remote, xff string
		trusted     []netip.Prefix
		want        string
	}{
		{"127.0.0.1:1", "1.2.3.4", nil, "127.0.0.1"},
		{"127.0.0.1:1", "1.2.3.4", DefaultTrustedProxies(), "1.2.3.4"},
		{"127.0.0.1:1", "6.6.6.6, 1.2.3.4", DefaultTrustedProxies(), "1.2.3.4"}, // left entries are client supplied
		{"127.0.0.1:1", "1.2.3.4, 127.0.0.1", DefaultTrustedProxies(), "1.2.3.4"},
		{"127.0.0.1:1", "garbage", DefaultTrustedProxies(), "127.0.0.1"},
		{"10.0.0.1:1", "1.2.3.4", DefaultTrustedProxies(), "10.0.0.1"},
		{"10.0.0.1:1", "1.2.3.4", []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, "1.2.3.4"},
		{"[::1]:1", "2001:db8::5", DefaultTrustedProxies(), "2001:db8::5"},
	}
	for _, tt := range tests {
		if got := clientIP(loginReq(tt.remote, tt.xff), tt.trusted); got != tt.want {
			t.Errorf("clientIP(%s, %q) = %s, want %s", tt.remote, tt.xff, got, tt.want)
		}
	}
}

func TestLimiterTablesAreBounded(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLoginLimiter(func() time.Time { return now })
	l.SetMaxKeys(100)
	for i := 0; i < 5000; i++ {
		l.AllowLogin(loginReq(fmt.Sprintf("10.%d.%d.1:1", i/250, i%250), ""), fmt.Sprintf("u%d@x.io", i), false)
		l.Allow(fmt.Sprintf("k%d", i))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pairs) > 100 || len(l.emails) > 100 || len(l.ips) > 100 || len(l.subnets) > 100 || len(l.hits) > 100 {
		t.Fatalf("tables grew: pairs %d emails %d ips %d hits %d", len(l.pairs), len(l.emails), len(l.ips), len(l.hits))
	}
	// keys are fixed-size hashes, whatever the input length
	for k := range l.pairs {
		if len(k) != 32 {
			t.Fatal("unhashed key")
		}
	}
}

// A proxy source (the panel's ingress nodes) makes X-Forwarded-For from those peers name the
// client, so users behind one ingress get their own login keys; other peers' headers are
// still ignored.
func TestTrustedProxySource(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLoginLimiter(func() time.Time { return now })
	ingress := netip.MustParsePrefix("100.64.0.2/32")
	l.SetTrustedProxySource(func() []netip.Prefix { return []netip.Prefix{ingress} })
	for i := 0; i < loginFree+1; i++ {
		l.AllowLogin(loginReq("100.64.0.2:5000", "203.0.113.66"), "victim@x.io", false)
	}
	if ok, _ := l.AllowLogin(loginReq("100.64.0.2:5000", "203.0.113.66"), "victim@x.io", false); ok {
		t.Fatal("attacker behind the ingress not limited")
	}
	if ok, _ := l.AllowLogin(loginReq("100.64.0.2:5001", "192.0.2.10"), "victim@x.io", false); !ok {
		t.Fatal("another client behind the same ingress locked out")
	}
	// A worker's forwarded header is not believed: its own address is the key.
	if got := l.clientIPLocked(loginReq("100.64.0.3:1", "203.0.113.66")); got != "100.64.0.3" {
		t.Fatalf("non-ingress peer client = %s", got)
	}
	if got := l.clientIPLocked(loginReq("100.64.0.2:1", "203.0.113.66")); got != "203.0.113.66" {
		t.Fatalf("ingress peer client = %s", got)
	}
	// Loopback from SetTrustedProxies stays trusted next to the source.
	if got := l.clientIPLocked(loginReq("127.0.0.1:1", "198.51.100.7")); got != "198.51.100.7" {
		t.Fatalf("loopback peer client = %s", got)
	}
}
