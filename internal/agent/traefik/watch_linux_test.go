package traefik

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/evumi/berth/internal/agentpb"
)

type watchEvent struct {
	mask uint32
	name string
}

func watchDynamicDir(t *testing.T, dir string) int {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Fatalf("inotify init: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if _, err := syscall.InotifyAddWatch(fd, dir, syscall.IN_CREATE|syscall.IN_MOVED_TO|syscall.IN_MODIFY|syscall.IN_CLOSE_WRITE); err != nil {
		t.Fatalf("inotify watch: %v", err)
	}
	return fd
}

func readWatchEvents(t *testing.T, fd int) ([]watchEvent, bool) {
	t.Helper()
	buf := make([]byte, 64<<10)
	n, err := syscall.Read(fd, buf)
	if errors.Is(err, syscall.EAGAIN) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("read inotify: %v", err)
	}
	var events []watchEvent
	for off := 0; off+syscall.SizeofInotifyEvent <= n; {
		ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
		name := string(bytes.TrimRight(buf[off+syscall.SizeofInotifyEvent:off+syscall.SizeofInotifyEvent+int(ev.Len)], "\x00"))
		events = append(events, watchEvent{mask: ev.Mask, name: name})
		off += syscall.SizeofInotifyEvent + int(ev.Len)
	}
	return events, true
}

func expectSingleConfigRename(t *testing.T, fd int) {
	t.Helper()
	events, ok := readWatchEvents(t, fd)
	if !ok {
		t.Fatalf("expected one IN_MOVED_TO event on %q, got no event (EAGAIN)", configFile)
	}
	for _, ev := range events {
		if ev.mask != syscall.IN_MOVED_TO || ev.name != configFile {
			t.Errorf("event %#x on %q in the watched dir", ev.mask, ev.name)
		}
	}
	if len(events) != 1 {
		t.Fatalf("events %+v, want exactly one rename of %q", events, configFile)
	}
}

func expectNoWatchEvents(t *testing.T, fd int) {
	t.Helper()
	if events, ok := readWatchEvents(t, fd); ok {
		t.Fatalf("unexpected watch events in dynamic dir: %+v", events)
	}
}

// TestApplyShowsTraefikOnlyTheRename watches the dynamic dir the way Traefik's file provider does
// (inotify on the directory, not recursive): each real change must show only one atomic rename of
// berth.yaml and never a temp file. Traefik reloads on every event and throttles reloads, so an
// event for a temp file (an unchanged config) would hold the real change back for the throttle
// duration.
func TestApplyShowsTraefikOnlyTheRename(t *testing.T) {
	w := newWriter(t, "")
	fd := watchDynamicDir(t, w.Dir)
	docs := []string{
		"http:\n  services:\n    svc-1:\n      loadBalancer:\n        servers:\n          - url: http://127.0.0.1:8001\n",
		"http:\n  services:\n    svc-2:\n      loadBalancer:\n        servers:\n          - url: http://127.0.0.1:8002\n",
		"http:\n  services:\n    svc-3:\n      loadBalancer:\n        servers:\n          - url: http://127.0.0.1:8003\n",
	}
	var names []string
	for v, doc := range docs {
		if _, _, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
			Version:     string(rune('1' + v)),
			TraefikYaml: []byte(doc),
		}); err != nil {
			t.Fatal(err)
		}
		events, ok := readWatchEvents(t, fd) // read each time: inotify merges identical unread events
		if !ok {
			t.Fatalf("apply %d: expected rename event, got EAGAIN", v+1)
		}
		for _, ev := range events {
			names = append(names, ev.name)
			if ev.mask != syscall.IN_MOVED_TO || ev.name != configFile {
				t.Errorf("event %#x on %q in the watched dir", ev.mask, ev.name)
			}
		}
	}
	if len(names) != len(docs) {
		t.Fatalf("events %q, want one rename per apply", names)
	}
}

func TestApplyUnchangedSkipsWatchEvent(t *testing.T) {
	ft := newFakeTraefik(t)
	ft.services.Store([]string{"api@internal", "svc-a@file"})
	w := newWriter(t, ft.srv.URL)
	fd := watchDynamicDir(t, w.Dir)

	doc := []byte("tls:\n  certificates:\n    - certFile: ${BERTH_CERT_DIR}/c1.crt\n      keyFile: ${BERTH_CERT_DIR}/c1.key\nhttp:\n  services:\n    svc-a:\n      loadBalancer:\n        servers:\n          - url: http://127.0.0.1:8001\n")
	certs := []*agentpb.CertFile{{Name: "c1", CertPem: []byte("CERT-1"), KeyPem: []byte("KEY-1")}}

	res, warn, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version: "1", TraefikYaml: doc, Certs: certs, ExpectServices: []string{"svc-a"},
	})
	if err != nil || warn != "" || !res.Confirmed {
		t.Fatalf("initial apply: res=%+v warn=%q err=%v", res, warn, err)
	}
	expectSingleConfigRename(t, fd)

	// Re-applying identical YAML and certs with the same or newer version must not emit events.
	for _, ver := range []string{"1", "2"} {
		res, warn, err = w.Apply(context.Background(), &agentpb.ApplyRoutes{
			Version: ver, TraefikYaml: doc, Certs: certs, ExpectServices: []string{"svc-a"},
		})
		if err != nil || warn != "" || !res.Confirmed {
			t.Fatalf("unchanged apply v%s: res=%+v warn=%q err=%v", ver, res, warn, err)
		}
		expectNoWatchEvents(t, fd)
	}
}

func TestApplyCertRotationEmitsSingleRename(t *testing.T) {
	ft := newFakeTraefik(t)
	ft.services.Store([]string{"api@internal", "svc-a@file"})
	w := newWriter(t, ft.srv.URL)
	fd := watchDynamicDir(t, w.Dir)

	doc := []byte("tls:\n  certificates:\n    - certFile: ${BERTH_CERT_DIR}/c1.crt\n      keyFile: ${BERTH_CERT_DIR}/c1.key\nhttp:\n  services:\n    svc-a:\n      loadBalancer:\n        servers:\n          - url: http://127.0.0.1:8001\n")
	apply := func(ver, certPEM, keyPEM string) {
		t.Helper()
		res, warn, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
			Version:        ver,
			TraefikYaml:    doc,
			Certs:          []*agentpb.CertFile{{Name: "c1", CertPem: []byte(certPEM), KeyPem: []byte(keyPEM)}},
			ExpectServices: []string{"svc-a"},
		})
		if err != nil || warn != "" || !res.Confirmed {
			t.Fatalf("apply v%s: res=%+v warn=%q err=%v", ver, res, warn, err)
		}
	}

	apply("1", "CERT-1", "KEY-1")
	expectSingleConfigRename(t, fd)

	// Unchanged cert and YAML: no reload.
	apply("2", "CERT-1", "KEY-1")
	expectNoWatchEvents(t, fd)

	// Cert-only rotation under the same path must trigger a single rename of berth.yaml.
	apply("3", "CERT-2", "KEY-1")
	expectSingleConfigRename(t, fd)

	// Key-only rotation under the same path must also trigger a single rename of berth.yaml.
	apply("4", "CERT-2", "KEY-2")
	expectSingleConfigRename(t, fd)

	// Repeating the rotated state emits no further rename.
	apply("5", "CERT-2", "KEY-2")
	expectNoWatchEvents(t, fd)
}

func TestApplyReloadsAfterConfirmFailureAndServiceLoss(t *testing.T) {
	w := newWriter(t, "")
	w.ConfirmTimeout = 25 * time.Millisecond
	w.PollInterval = 5 * time.Millisecond
	configPath := filepath.Join(w.Dir, configFile)
	fd := watchDynamicDir(t, w.Dir)

	var ready atomic.Bool
	var requireRewrite atomic.Bool
	past := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/http/services/svc-a@file" {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		ok := ready.Load()
		if requireRewrite.Load() {
			st, err := os.Lstat(configPath)
			ok = err == nil && !st.ModTime().Equal(past)
		}
		if ok {
			rw.WriteHeader(http.StatusOK)
			_, _ = rw.Write([]byte(`{"name":"svc-a@file"}`))
			return
		}
		rw.WriteHeader(http.StatusNotFound)
		_, _ = rw.Write([]byte("service not found: svc-a@file"))
	}))
	t.Cleanup(srv.Close)
	w.APIURL = srv.URL

	doc := []byte("http:\n  services:\n    svc-a:\n      loadBalancer:\n        servers:\n          - url: http://127.0.0.1:8001\n")

	// 1. Initial apply fails service confirmation.
	res, warn, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version: "1", TraefikYaml: doc, ExpectServices: []string{"svc-a"},
	})
	if err != nil || res.Confirmed || warn == "" {
		t.Fatalf("unconfirmed apply: res=%+v warn=%q err=%v", res, warn, err)
	}
	expectSingleConfigRename(t, fd)

	// 2. Retrying the same version and identical YAML after failed confirmation must still rename
	// berth.yaml to nudge Traefik to reload.
	ready.Store(true)
	res, warn, err = w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version: "1", TraefikYaml: doc, ExpectServices: []string{"svc-a"},
	})
	if err != nil || warn != "" || !res.Confirmed {
		t.Fatalf("retry apply: res=%+v warn=%q err=%v", res, warn, err)
	}
	expectSingleConfigRename(t, fd)

	// 3. Once confirmed, an unchanged apply emits no event.
	res, warn, err = w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version: "2", TraefikYaml: doc, ExpectServices: []string{"svc-a"},
	})
	if err != nil || warn != "" || !res.Confirmed {
		t.Fatalf("steady apply: res=%+v warn=%q err=%v", res, warn, err)
	}
	expectNoWatchEvents(t, fd)

	// 4. If Traefik stops reporting the expected service (e.g. after a restart), an unchanged
	// apply must detect it, emit one rename, and confirm once Traefik reloads.
	if err := os.Chtimes(configPath, past, past); err != nil {
		t.Fatal(err)
	}
	expectNoWatchEvents(t, fd)
	requireRewrite.Store(true)
	w.ConfirmTimeout = 300 * time.Millisecond
	res, warn, err = w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version: "3", TraefikYaml: doc, ExpectServices: []string{"svc-a"},
	})
	if err != nil || warn != "" || !res.Confirmed {
		t.Fatalf("recovery apply: res=%+v warn=%q err=%v", res, warn, err)
	}
	expectSingleConfigRename(t, fd)

	// 5. After recovery confirms, unchanged input suppresses redundant renames again.
	requireRewrite.Store(false)
	ready.Store(true)
	res, warn, err = w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version: "4", TraefikYaml: doc, ExpectServices: []string{"svc-a"},
	})
	if err != nil || warn != "" || !res.Confirmed {
		t.Fatalf("post-recovery steady apply: res=%+v warn=%q err=%v", res, warn, err)
	}
	expectNoWatchEvents(t, fd)
}
