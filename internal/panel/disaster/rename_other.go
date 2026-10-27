//go:build !linux && !darwin

package disaster

import "errors"

func renameExclusive(from, to string) error {
	return errors.New("atomic recovery publication requires Linux or macOS")
}
