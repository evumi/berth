package otel

import (
	"reflect"
	"testing"
)

// Every panel builds an OTel Manager even when the plugin is disabled: channels must hold
// pointers or zero-sized signals so an idle manager does not preallocate megabytes.
func TestIdleFootprint(t *testing.T) {
	m := New(Config{})
	if k := reflect.TypeOf(m.pruneCh).Elem().Kind(); k != reflect.Pointer {
		t.Fatalf("pruneCh element kind = %v, want pointer", k)
	}
	if sz := reflect.TypeOf(m.wake).Elem().Size(); sz != 0 {
		t.Fatalf("wake element size = %d, want 0", sz)
	}
	if cap(m.pruneCh) > 64 {
		t.Fatalf("pruneCh cap = %d, want <= 64", cap(m.pruneCh))
	}
}
