package core

import "testing"

func TestCPURequestDefaultsAndExplicitReservation(t *testing.T) {
	for _, tt := range []struct{ limit, request, want int }{{1000, 0, 100}, {50, 0, 50}, {0, 0, 100}, {2000, 450, 450}} {
		if got := (Resources{CPUMilli: tt.limit, CPURequestMilli: tt.request}).CPURequest(); got != tt.want {
			t.Fatalf("%+v: %d", tt, got)
		}
	}
}
