package runtimelogs

import (
	"reflect"
	"testing"

	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// Every panel builds a collector, idle or not: the queue's slots must be pointers, not line
// values, or an empty queue preallocates megabytes (issue #93; 3 MiB).
func TestQueueHoldsPointers(t *testing.T) {
	c := New(memstore.New(), &fakeSource{}, nil, Config{})
	if k := reflect.TypeOf(c.in).Elem().Kind(); k != reflect.Pointer {
		t.Fatalf("queue element kind %v, want a pointer", k)
	}
}
