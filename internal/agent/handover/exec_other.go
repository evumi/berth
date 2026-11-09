//go:build !unix

package handover

import (
	"errors"
	"os"
)

// Supported: this platform can hand sockets to the next process.
const Supported = false

func adopt(uintptr, string) *os.File { return nil }

func adoptSocket(uintptr, string, bool) *os.File { return nil }

func execWith(string, []uintptr, []string) error {
	return errors.New("handover: not supported on this platform")
}
