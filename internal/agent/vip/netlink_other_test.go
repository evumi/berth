//go:build !linux

package vip

import (
	"errors"
	"testing"
)

func TestNewNetlinkUnsupported(t *testing.T) {
	if _, err := NewNetlink(DefaultLinkName); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
}
