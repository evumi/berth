package valkey

import (
	"errors"
	"strings"
)

// CheckPersistence checks the INFO persistence fields without exposing the
// backend's raw reply. WAITAOF, not this health snapshot, confirms each write.
func CheckPersistence(info string) error {
	fields := map[string]string{}
	for line := range strings.SplitSeq(info, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if ok {
			fields[k] = v
		}
	}
	if fields["aof_enabled"] != "1" {
		return errors.New("Valkey AOF persistence is disabled or could not be verified")
	}
	if fields["aof_last_write_status"] != "ok" {
		return errors.New("Valkey AOF writes are failing or could not be verified; check the data volume and free disk space")
	}
	return nil
}
