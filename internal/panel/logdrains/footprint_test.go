package logdrains

import (
	"reflect"
	"testing"
)

// Every panel builds a Manager, most never configure a drain: the intake's 4*QueueSize slots
// must be pointers, not items, or an empty intake preallocates megabytes (issue #93; 7 MiB).
func TestIntakeQueuesPointers(t *testing.T) {
	m := New(Config{})
	if k := reflect.TypeOf(m.intake).Elem().Kind(); k != reflect.Pointer {
		t.Fatalf("intake element kind %v, want a pointer", k)
	}
}
