//go:build linux

package handover

import (
	"os"

	"golang.org/x/sys/unix"
)

const bundlesSupported = true

const stateSeals = unix.F_SEAL_WRITE | unix.F_SEAL_GROW | unix.F_SEAL_SHRINK | unix.F_SEAL_SEAL

// newStateFile writes data into a sealed anonymous memory file (close-on-exec; Exec clears
// that for the call). Only the agent's own user can open it through /proc.
func newStateFile(data []byte) (*os.File, error) {
	fd, err := unix.MemfdCreate("berth-handover", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "berth-handover")
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, stateSeals); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// readStateFile reads and closes the manifest. Anything but a memfd sealed the way
// newStateFile seals it is left alone, so a stray number never closes an unrelated file.
func readStateFile(fd uintptr) ([]byte, bool) {
	seals, err := unix.FcntlInt(fd, unix.F_GET_SEALS, 0)
	if err != nil || seals&stateSeals != stateSeals {
		return nil, false
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(fd), &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size < 0 || st.Size > maxStateSize {
		return nil, false
	}
	f := os.NewFile(fd, "berth-handover")
	defer f.Close()
	data := make([]byte, st.Size)
	if _, err := f.ReadAt(data, 0); err != nil {
		return nil, true
	}
	return data, true
}
