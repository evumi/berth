package traefik

import (
	"bytes"
	"context"
	"syscall"
	"testing"
	"unsafe"

	"github.com/evumi/berth/internal/agentpb"
)

// TestApplyShowsTraefikOnlyTheRename watches the dynamic dir the way Traefik's file provider does
// (inotify on the directory, not recursive): an apply must not show a temp file there. Traefik
// reloads on every event and throttles reloads, so an event for a temp file (an unchanged
// config) would hold the real change back for the throttle duration.
func TestApplyShowsTraefikOnlyTheRename(t *testing.T) {
	w := newWriter(t, "")
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Skipf("inotify: %v", err)
	}
	defer syscall.Close(fd)
	if _, err := syscall.InotifyAddWatch(fd, w.Dir, syscall.IN_CREATE|syscall.IN_MOVED_TO|syscall.IN_MODIFY|syscall.IN_CLOSE_WRITE); err != nil {
		t.Fatal(err)
	}
	var names []string
	buf := make([]byte, 64<<10)
	for v := range 3 {
		if _, _, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{Version: string(rune('1' + v)), TraefikYaml: []byte("http: {}\n")}); err != nil {
			t.Fatal(err)
		}
		n, err := syscall.Read(fd, buf) // read each time: inotify merges identical unread events
		if err != nil {
			t.Fatal(err)
		}
		for off := 0; off+syscall.SizeofInotifyEvent <= n; {
			ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
			name := string(bytes.TrimRight(buf[off+syscall.SizeofInotifyEvent:off+syscall.SizeofInotifyEvent+int(ev.Len)], "\x00"))
			names = append(names, name)
			if ev.Mask&syscall.IN_MOVED_TO == 0 || name != configFile {
				t.Errorf("event %#x on %q in the watched dir", ev.Mask, name)
			}
			off += syscall.SizeofInotifyEvent + int(ev.Len)
		}
	}
	if len(names) != 3 {
		t.Fatalf("events %q, want one rename per apply", names)
	}
}
