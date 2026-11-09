//go:build !linux

package handover

import (
	"errors"
	"os"
)

const bundlesSupported = false

func newStateFile([]byte) (*os.File, error) {
	return nil, errors.New("handover: socket bundles need Linux")
}

func readStateFile(uintptr) ([]byte, bool) { return nil, false }
