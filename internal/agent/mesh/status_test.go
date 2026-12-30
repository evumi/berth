package mesh

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// scriptExec answers tailscale subcommands from a table.
type scriptExec struct {
	status string
	pings  map[string]string // peer ip -> ping output
	calls  [][]string
}

func (s *scriptExec) Run(_ context.Context, name string, args []string, _ []string) ([]byte, error) {
	s.calls = append(s.calls, append([]string{name}, args...))
	switch args[0] {
	case "status":
		return []byte(s.status), nil
	case "ping":
		ip := args[len(args)-1]
		if args[len(args)-2] != "--" {
			return nil, errors.New("ping without --")
		}
		return []byte(s.pings[ip]), errors.New("exit status 1")
	}
	return nil, errors.New("unexpected")
}

const statusJSON = `{
  "BackendState": "Running",
  "Self": {"HostName": "w1", "TailscaleIPs": ["100.64.0.5", "fd7a:115c:a1e0::5"], "Tags": ["tag:berth-worker"]},
  "Peer": {
    "k1": {"HostName": "ing-direct", "TailscaleIPs": ["100.64.0.1"], "Tags": ["tag:berth-ingress","tag:berth-worker"], "CurAddr": "1.2.3.4:41641", "Online": true},
    "k2": {"HostName": "ing-idle", "TailscaleIPs": ["100.64.0.2"], "Tags": ["tag:berth-ingress","tag:berth-worker"], "CurAddr": "", "Relay": "berth", "Online": true},
    "k3": {"HostName": "w2", "TailscaleIPs": ["100.64.0.3"], "Tags": ["tag:berth-worker"], "Online": true},
    "k4": {"HostName": "ing-off", "TailscaleIPs": ["100.64.0.4"], "Tags": ["tag:berth-ingress"], "Online": false}
  }
}`

func TestStatusAndRelayed(t *testing.T) {
	cases := []struct {
		name    string
		ping    string
		relayed bool
		checked int
	}{
		{"direct after ping", "pong from ing-idle (100.64.0.2) via 10.0.0.2:41641 in 1ms\n", false, 2},
		{"derp only", "pong from ing-idle (100.64.0.2) via DERP(berth) in 3ms\npong from ing-idle (100.64.0.2) via DERP(berth) in 2ms\ndirect connection not established\n", true, 2},
		{"no answer", "ping \"100.64.0.2\" timed out\n", false, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ex := &scriptExec{status: statusJSON, pings: map[string]string{
				"100.64.0.1": "pong from ing-direct (100.64.0.1) via 1.2.3.4:41641 in 1ms\n",
				"100.64.0.2": c.ping,
			}}
			j := &Joiner{Exec: ex}
			ip, err := j.MeshIP(context.Background())
			if err != nil || ip != "100.64.0.5" {
				t.Fatalf("mesh ip %q %v", ip, err)
			}
			relayed, checked, err := j.Relayed(context.Background())
			if err != nil || relayed != c.relayed || checked != c.checked {
				t.Fatalf("relayed=%v checked=%d err=%v", relayed, checked, err)
			}
			for _, call := range ex.calls {
				if ip := call[len(call)-1]; call[1] == "ping" && ip != "100.64.0.1" && ip != "100.64.0.2" {
					t.Fatalf("pinged %v (only online ingress peers matter to a worker)", call)
				}
			}
		})
	}
	// Not logged in: no mesh IP.
	j := &Joiner{Exec: &scriptExec{status: `{"BackendState":"NeedsLogin","Self":{}}`}}
	if _, err := j.MeshIP(context.Background()); err == nil {
		t.Fatal("mesh ip while logged out")
	}
}

func TestJoinHostname(t *testing.T) {
	fe := &fakeExec{}
	j := &Joiner{Exec: fe, TempDir: t.TempDir()}
	if err := j.Join(context.Background(), &Request{LoginServer: "https://hs", AuthKey: "k", Hostname: "berth-node-abc"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(fe.args, " "), "--hostname=berth-node-abc") || strings.Contains(strings.Join(fe.args, " "), "advertise-tags") {
		t.Fatalf("args %q", fe.args)
	}
	if err := j.Join(context.Background(), &Request{LoginServer: "https://hs", AuthKey: "k", Hostname: "--evil"}); err == nil {
		t.Fatal("bad hostname accepted")
	}
}

func TestStatusDecodesPeerTraffic(t *testing.T) {
	const js = `{
  "BackendState": "Running",
  "Self": {"HostName": "berth-node-a", "TailscaleIPs": ["100.64.0.5"]},
  "Peer": {
    "nodekey:aaa": {"HostName": "berth-node-b", "TailscaleIPs": ["100.64.0.1"], "CurAddr": "198.51.100.4:41641",
      "Online": true, "Active": true, "RxBytes": 123456, "TxBytes": 7890,
      "LastHandshake": "2026-12-20T10:15:30.123456789Z"},
    "nodekey:bbb": {"HostName": "berth-node-c", "TailscaleIPs": ["100.64.0.2"], "Relay": "berth",
      "Online": true, "Active": false, "RxBytes": 0, "TxBytes": 0,
      "LastHandshake": "0001-01-01T00:00:00Z"}
  }
}`
	j := &Joiner{Exec: &scriptExec{status: js}}
	st, err := j.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, c := st.Peer["nodekey:aaa"], st.Peer["nodekey:bbb"]
	if b.RxBytes != 123456 || b.TxBytes != 7890 || !b.Active || b.LastHandshake.IsZero() ||
		b.LastHandshake.UTC().Format(time.RFC3339) != "2026-12-20T10:15:30Z" {
		t.Fatalf("peer b: %+v", b)
	}
	if c.RxBytes != 0 || c.TxBytes != 0 || c.Active || !c.LastHandshake.IsZero() {
		t.Fatalf("peer c: %+v", c)
	}
}

func TestVersion(t *testing.T) {
	for _, c := range []struct{ raw, want string }{
		{"1.104.7-t0a1b2c3d4-g5e6f7a8b9", "1.104.7"},
		{"1.104.7", "1.104.7"},
		{"1.107.32-dev20260101-t0a1b2c3d4", "1.107.32-dev20260101"},
		{"", ""},
	} {
		j := &Joiner{Exec: &scriptExec{status: `{"Version":"` + c.raw + `","BackendState":"Stopped"}`}}
		if v := j.Version(); v != "" {
			t.Fatalf("before a status read: %q", v)
		}
		if _, err := j.Status(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := j.Version(); got != c.want {
			t.Errorf("%q: got %q want %q", c.raw, got, c.want)
		}
	}
}

// A tailscaled that only restarts keeps the last version; an uninstalled client has none.
func TestVersionAfterFailures(t *testing.T) {
	ex := &failExec{out: `{"Version":"1.104.7"}`}
	j := &Joiner{Exec: ex}
	read := func() string { _, _ = j.Status(context.Background()); return j.Version() }
	if got := read(); got != "1.104.7" {
		t.Fatalf("got %q", got)
	}
	ex.err = errors.New("exit status 1")
	if got := read(); got != "1.104.7" {
		t.Fatalf("tailscaled down: got %q", got)
	}
	ex.err = &exec.Error{Name: "tailscale", Err: exec.ErrNotFound}
	if got := read(); got != "" {
		t.Fatalf("uninstalled: got %q", got)
	}
}

type failExec struct {
	out string
	err error
}

func (f *failExec) Run(context.Context, string, []string, []string) ([]byte, error) {
	return []byte(f.out), f.err
}
