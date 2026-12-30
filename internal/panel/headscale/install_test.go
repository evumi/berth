package headscale

import (
	"database/sql"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func (w *world) installInput() Input {
	crt, key := testCert(w.t, testDomain, w.now.Add(80*24*time.Hour))
	return Input{ID: "op_i", Domain: testDomain, CertPEM: crt, KeyPEM: key}
}

func TestInstallSetsUpAHeadscaleBerthCanManage(t *testing.T) {
	w := bareWorld(t)
	in := w.installInput()
	must(t, w.h.Install(bg, in))
	w.boot(w.find("berth-headscale"))
	d, err := w.h.Describe(bg)
	must(t, err)
	if !d.Running || !d.Labelled || len(d.Problems) != 0 || d.Version != core.HeadscaleVersion || d.ServerURL != "https://"+testDomain ||
		d.Endpoint.Addr != "127.0.0.1:8085" || d.CertDisk == nil || d.CertServed == nil || d.CertDisk.SHA256 != d.CertServed.SHA256 || d.Fingerprint != w.journal().After {
		t.Fatalf("describe: %+v", d)
	}
	if st, err := os.Stat(filepath.Join(w.h.ConfigDir, "tls.key")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("the private key's mode: %v %v", st, err)
	}
	// A second one changes nothing.
	if err := w.h.Install(bg, in); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a second installation: %v", err)
	}
	if !w.find("berth-headscale").State.Running {
		t.Fatal("the running Headscale was touched")
	}
	// Nodes joined: giving the set-up up no longer removes it.
	if err := w.h.Cleanup(bg, Input{UndoSetup: true}); err == nil || w.find("berth-headscale") == nil {
		t.Fatalf("undo with nodes: %v", err)
	}
	// Right after a start none is connected yet; they are registered all the same.
	w.offline[core.HeadscaleVersion] = []uint64{1, 2, 3, 4}
	if err := w.h.Cleanup(bg, Input{UndoSetup: true}); err == nil || w.find("berth-headscale") == nil {
		t.Fatalf("undo with nodes that are away: %v", err)
	}
	w.nodes = 1 // this machine
	must(t, w.h.Cleanup(bg, Input{UndoSetup: true}))
	if _, err := os.Stat(w.h.DataDir); !os.IsNotExist(err) || len(w.list) != 0 {
		t.Fatalf("undo left things behind: %v %d", err, len(w.list))
	}
}

func TestInstallFailuresLeaveTheMachineAsItWas(t *testing.T) {
	clean := bareWorld(t)
	must(t, clean.h.Install(bg, clean.installInput()))
	for i := range len(clean.calls) {
		w, n := bareWorld(t), 0
		w.failOn = func(string) error { n++; return failIf(n == i+1) }
		if err := w.h.Install(bg, w.installInput()); err == nil {
			t.Fatalf("call %d: no error", i+1)
		}
		if _, err := os.Stat(w.h.ConfigDir); !os.IsNotExist(err) || len(w.list) != 0 || w.journal().State != StateFailed {
			t.Fatalf("call %d left things behind: %v, %d containers, %+v", i+1, err, len(w.list), w.journal())
		}
	}
	w := bareWorld(t)
	must(t, os.Mkdir(w.h.DataDir, 0o700))
	must(t, os.WriteFile(filepath.Join(w.h.DataDir, "db.sqlite"), []byte("someone's"), 0o600))
	if err := w.h.Install(bg, w.installInput()); err == nil {
		t.Fatal("installed over existing data")
	}
	if b, _ := os.ReadFile(filepath.Join(w.h.DataDir, "db.sqlite")); string(b) != "someone's" {
		t.Fatal("existing data was touched")
	}
}

func TestCertificateIsReplacedOrPutBack(t *testing.T) {
	served := func(w *world) string { return certInfo(w.served[w.find("berth-headscale").ID]).SHA256 }
	w := newWorld(t)
	first := served(w)
	in := w.installInput()
	in.Fingerprint = w.fingerprint()
	must(t, w.h.Certificate(bg, in))
	w.expect("0.29.6")
	second := served(w)
	if second == first || w.fingerprint() != in.Fingerprint {
		t.Fatal("the new certificate is not served, or the container changed")
	}

	// The panel missed that end and sends it again with its older record.
	again := in
	again.InstalledCert = first
	must(t, w.h.Certificate(bg, again))
	if served(w) != second {
		t.Fatal("the certificate changed")
	}

	// Something else renewed the file: it is not overwritten.
	other, otherKey := testCert(t, testDomain, w.now.Add(70*24*time.Hour))
	must(t, os.WriteFile(filepath.Join(w.h.ConfigDir, "tls.crt"), []byte(other), 0o600))
	must(t, os.WriteFile(filepath.Join(w.h.ConfigDir, "tls.key"), []byte(otherKey), 0o600))
	next := w.installInput()
	next.Fingerprint, next.InstalledCert = in.Fingerprint, second
	if err := w.h.Certificate(bg, next); err == nil || w.journal().ErrorCode != "cert_overwritten" {
		t.Fatalf("overwrote: %v %+v", err, w.journal())
	}

	// A certificate for another name, or of another key, never gets there.
	bad := next
	bad.InstalledCert = ""
	bad.CertPEM, bad.KeyPEM = testCert(t, "other.example.com", w.now.Add(time.Hour))
	if err := w.h.Certificate(bg, bad); err == nil || !strings.Contains(err.Error(), "not for") {
		t.Fatalf("another name: %v", err)
	}
	bad = next
	bad.InstalledCert, bad.KeyPEM = "", otherKey
	if err := w.h.Certificate(bg, bad); err == nil || !strings.Contains(err.Error(), "belong together") {
		t.Fatalf("another key: %v", err)
	}

	// A start that fails once brings the old pair back.
	w = newWorld(t)
	first = served(w)
	in = w.installInput()
	in.Fingerprint = w.fingerprint()
	failed := false
	w.failOn = func(c string) error {
		if strings.HasPrefix(c, "start") && !failed {
			failed = true
			return failIf(true)
		}
		return nil
	}
	if err := w.h.Certificate(bg, in); err == nil || w.journal().State != StateRolledBack || served(w) != first {
		t.Fatalf("not put back: %v %+v", err, w.journal())
	}
	w.expect("0.29.6")
	if _, err := os.Stat(filepath.Join(w.h.Dir, "certificate")); !os.IsNotExist(err) {
		t.Fatal("a copy of the private key was left behind")
	}
}

func TestAPIKey(t *testing.T) {
	w := newWorld(t)
	k, err := w.h.APIKey(bg, Input{Fingerprint: w.fingerprint()})
	must(t, err)
	if k.Key != "hskey-api-abc-secret" || !k.ExpiresAt.Equal(w.now.Add(keyValidity)) {
		t.Fatalf("key: %+v", k)
	}
	if _, err := w.h.APIKey(bg, Input{Fingerprint: "other"}); err == nil {
		t.Fatal("a changed container was used")
	}
}

func TestPreflightFindsAnotherMesh(t *testing.T) {
	w := bareWorld(t)
	s, err := w.h.Preflight(bg)
	must(t, err)
	if !slices.ContainsFunc(s.Blocked, func(r Reason) bool { return r.Code == "address_range_in_use" }) {
		t.Fatalf("blocked: %+v", s.Blocked)
	}
	head := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n"
	for line, want := range map[string]bool{
		"eth0\t00000000\t0100000A\t0003\t0\t0\t0\t00000000\t0\t0\t0\n": false,
		"wg0\t00004064\t00000000\t0001\t0\t0\t0\t0000C0FF\t0\t0\t0\n":  true,
		"eth0\t0000000A\t00000000\t0001\t0\t0\t0\t000000FF\t0\t0\t0\n": false,
	} {
		if got := routesInto(head+line, netip.MustParsePrefix("100.64.0.0/10")); got != want {
			t.Errorf("%q: %v", line, got)
		}
	}
}

// The configuration a set-up writes is the deployment guide's.
func TestConfigMatchesTheGuide(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/DEPLOYMENT.md")
	must(t, err)
	m := regexp.MustCompile("(?s)```yaml\n(server_url: .*?)```").FindStringSubmatch(string(doc))
	if m == nil {
		t.Fatal("the guide has no Headscale configuration")
	}
	strip := func(s string) string {
		var out []string
		for _, l := range strings.Split(s, "\n") {
			if i := strings.Index(l, "#"); i >= 0 {
				l = l[:i]
			}
			if l = strings.TrimRight(l, " "); l != "" && !strings.HasPrefix(l, "server_url:") {
				out = append(out, l)
			}
		}
		return strings.Join(out, "\n")
	}
	if strip(m[1]) != strip(configYAML) {
		t.Fatalf("guide:\n%s\n\ncode:\n%s", strip(m[1]), strip(configYAML))
	}
}

// A stopped Headscale is asked through its database.
func TestUndoSetupOfAStoppedHeadscale(t *testing.T) {
	for name, tc := range map[string]struct {
		rows    []string
		self    bool
		removed bool
	}{
		"never served":                  {nil, false, true},
		"this machine":                  {[]string{"100.64.0.1"}, true, true},
		"this machine, without address": {[]string{"100.64.0.1"}, false, true},
		"another one":                   {[]string{"100.64.0.1", "100.64.0.2"}, true, false},
		"another one, without address":  {[]string{"100.64.0.1", "100.64.0.2"}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := bareWorld(t)
			must(t, w.h.Install(bg, w.installInput()))
			w.find("berth-headscale").State.Running = false
			if !tc.self {
				w.h.LocalAddrs = func() ([]netip.Addr, error) { return nil, nil }
			}
			if tc.rows != nil {
				db, err := sql.Open("sqlite", filepath.Join(w.h.DataDir, "db.sqlite"))
				must(t, err)
				_, err = db.Exec("CREATE TABLE nodes (id INTEGER PRIMARY KEY, ipv4 TEXT, ipv6 TEXT)")
				must(t, err)
				for _, ip := range tc.rows {
					_, err = db.Exec("INSERT INTO nodes (ipv4) VALUES (?)", ip)
					must(t, err)
				}
				must(t, db.Close())
			}
			err := w.h.Cleanup(bg, Input{UndoSetup: true})
			_, serr := os.Stat(w.h.DataDir)
			if (err == nil) != tc.removed || os.IsNotExist(serr) != tc.removed {
				t.Fatalf("undo: %v, data: %v", err, serr)
			}
		})
	}
}

// What appears during the download, or was never recorded as made, is someone else's.
func TestInstallKeepsWhatItDidNotMake(t *testing.T) {
	theirs := func(w *world) string { return filepath.Join(w.h.DataDir, "db.sqlite") }
	put := func(w *world) {
		must(t, os.MkdirAll(w.h.DataDir, 0o700))
		must(t, os.WriteFile(theirs(w), []byte("someone's"), 0o600))
	}
	w := bareWorld(t)
	w.failOn = func(c string) error {
		if c == "pull" {
			put(w)
		}
		return nil
	}
	if err := w.h.Install(bg, w.installInput()); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("installed: %v", err)
	}
	if _, err := os.Stat(theirs(w)); err != nil {
		t.Fatal(err)
	}

	w = bareWorld(t)
	must(t, w.h.defaults())
	must(t, privateDir(w.h.Dir))
	put(w)
	must(t, os.Mkdir(w.h.ConfigDir, 0o700))
	must(t, w.h.saveSetup(setupRecord{Container: "berth-headscale", Dirs: []string{w.h.ConfigDir}, Making: w.h.DataDir}))
	must(t, w.h.removeSetup(bg))
	if _, err := os.Stat(theirs(w)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.h.ConfigDir); !os.IsNotExist(err) {
		t.Fatal("its own directory was left")
	}
}

// Power loss around a certificate: the kept private key never outlives the operation.
func TestCertificatePowerLoss(t *testing.T) {
	clean := newWorld(t)
	in := clean.installInput()
	in.Fingerprint = clean.fingerprint()
	clean.calls = nil
	must(t, clean.h.Certificate(bg, in))
	for i := range len(clean.calls) + 2 {
		w := newWorld(t)
		in := w.installInput()
		in.Fingerprint = w.fingerprint()
		w.calls = nil
		if i == 0 { // before anything was replaced
			must(t, w.h.defaults())
			must(t, privateDir(w.h.Dir))
			o := &op{Helper: w.h, j: &Journal{ID: "op_i", Kind: KindCertificate, State: StateRunning, Phase: phasePrepared, Container: "berth-headscale"}}
			must(t, o.save(o.j))
			must(t, o.keepCertificate(filepath.Join(w.h.ConfigDir, "tls.crt"), filepath.Join(w.h.ConfigDir, "tls.key")))
		} else if i > len(clean.calls) { // decided, and the kept pair not yet deleted
			must(t, w.h.Certificate(bg, in))
			o := &op{Helper: w.h, j: ReadJournal(w.h.Dir)}
			o.j.State, o.j.FinishedAt = StateRunning, nil
			must(t, o.save(o.j))
			must(t, o.keepCertificate(filepath.Join(w.h.ConfigDir, "tls.crt"), filepath.Join(w.h.ConfigDir, "tls.key")))
		} else {
			w.dieAt = i
			_ = w.h.Certificate(bg, in)
			w.reboot()
		}
		_ = w.h.Recover(bg)
		w.expect("0.29.6")
		if _, err := os.Stat(filepath.Join(w.h.Dir, "certificate")); !os.IsNotExist(err) {
			t.Fatalf("after call %d: the kept private key is still there", i)
		}
		d, err := w.h.Describe(bg)
		must(t, err)
		if d.CertDisk.SHA256 != d.CertServed.SHA256 {
			t.Fatalf("after call %d: another certificate is served", i)
		}
	}
}
