package mesh

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

type fakeExec struct {
	name    string
	args    []string
	keySeen string
	keyMode os.FileMode
	out     []byte
	err     error
}

func (f *fakeExec) Run(_ context.Context, name string, args []string, _ []string) ([]byte, error) {
	f.name, f.args = name, args
	for _, a := range args {
		if p, ok := strings.CutPrefix(a, "--auth-key=file:"); ok {
			b, _ := os.ReadFile(p)
			f.keySeen = string(b)
			if st, err := os.Stat(p); err == nil {
				f.keyMode = st.Mode().Perm()
			}
		}
	}
	return f.out, f.err
}

func TestJoin(t *testing.T) {
	fe := &fakeExec{}
	j := &Joiner{Exec: fe, TempDir: t.TempDir()}
	err := j.Join(context.Background(), &Request{
		LoginServer: "https://hs.example.com", AuthKey: "tskey-secret-123", Tags: []string{"tag:berth", "tag:worker"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fe.name != "tailscale" || fe.keySeen != "tskey-secret-123" || fe.keyMode != 0o600 {
		t.Fatalf("exec %+v", fe)
	}
	for _, a := range fe.args {
		if strings.Contains(a, "tskey-secret") {
			t.Fatalf("auth key in argv: %q", fe.args)
		}
	}
	if !strings.Contains(strings.Join(fe.args, " "), "--advertise-tags=tag:berth,tag:worker") {
		t.Fatalf("args %q", fe.args)
	}
	entries, _ := os.ReadDir(j.TempDir)
	if len(entries) != 0 {
		t.Fatal("key file not removed")
	}
}

func TestJoinRejects(t *testing.T) {
	fe := &fakeExec{}
	j := &Joiner{Exec: fe, TempDir: t.TempDir()}
	bad := []*Request{
		{LoginServer: "ftp://x", AuthKey: "k"},
		{LoginServer: "https://x", AuthKey: ""},
		{LoginServer: "https://x", AuthKey: "k", Tags: []string{"--exit-node=1.2.3.4"}},
		{LoginServer: "-https://x", AuthKey: "k"},
	}
	for _, r := range bad {
		if err := j.Join(context.Background(), r); err == nil {
			t.Fatalf("accepted %+v", r)
		}
	}
	if fe.name != "" {
		t.Fatal("executor ran for an invalid request")
	}
}

func TestJoinErrorRedactsKey(t *testing.T) {
	fe := &fakeExec{out: []byte("invalid key tskey-abc-999"), err: errors.New("exit status 1")}
	j := &Joiner{Exec: fe, TempDir: t.TempDir()}
	err := j.Join(context.Background(), &Request{LoginServer: "https://hs", AuthKey: "tskey-abc-999"})
	if err == nil || strings.Contains(err.Error(), "tskey-abc-999") {
		t.Fatalf("err %v", err)
	}
}
