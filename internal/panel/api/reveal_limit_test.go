package api

import (
	"testing"
	"time"
)

// A refusal by one key must not spend another key's budget.
func TestRevealLimiterAllowAll(t *testing.T) {
	l := &revealLimiter{limit: 2, window: time.Minute}
	now := time.Unix(1000, 0)
	for i := 0; i < 2; i++ {
		if ok, _ := l.allowAll(now, "channel:a", "user:u"); !ok {
			t.Fatal("refused early")
		}
	}
	if ok, wait := l.allowAll(now, "channel:b", "user:u"); ok || wait <= 0 {
		t.Fatalf("user over budget: %v %v", ok, wait)
	}
	if ok, _ := l.allowAll(now, "channel:b", "user:v"); !ok {
		t.Fatal("channel b was charged by the refused call")
	}
	if ok, _ := l.allowAll(now, "channel:b", "user:w"); !ok {
		t.Fatal("channel b second call")
	}
	if ok, _ := l.allowAll(now.Add(61*time.Second), "channel:a", "user:u"); !ok {
		t.Fatal("window did not slide")
	}
}
