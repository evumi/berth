package dbcontrol

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

const serversHeader = "type,user,database,state,addr,port,connect_time,request_time,remote_pid\n"

// activity runs proxyActivity against canned listings. sessions is the answer of each server.
func activity(t *testing.T, state, servers string, sessions map[string]string) (core.ProxyActivity, []string, error) {
	t.Helper()
	var asked []string
	res, err := proxyActivity(t.Context(), env, func(_ context.Context, s step) ([]byte, error) {
		argv := strings.Join(s.argv, " ")
		if strings.Contains(argv, secret) || strings.Contains(s.stdin, secret) {
			t.Error("credential outside the environment")
		}
		switch s.argv[len(s.argv)-1] {
		case "SHOW STATE":
			return []byte("key,value\nactive,yes\npaused," + state + "\nsuspended,no\n"), nil
		case "SHOW SERVERS":
			return []byte(servers), nil
		case "-": // psql -f -
			host := s.argv[slices.Index(s.argv, "-h")+1] + ":" + s.argv[slices.Index(s.argv, "-p")+1]
			asked = append(asked, host+" "+s.argv[slices.Index(s.argv, "-v")+1])
			out, ok := sessions[host]
			if !ok {
				return nil, errors.New("client exited with status 2")
			}
			return []byte(out), nil
		}
		t.Errorf("a read-only check ran %q", argv)
		return nil, errors.New("unexpected")
	})
	var act core.ProxyActivity
	if err == nil {
		if e := json.Unmarshal([]byte(res.GetPosition()), &act); e != nil {
			t.Fatal(e)
		}
	}
	return act, asked, err
}

func TestProxyActivity(t *testing.T) {
	const row = "S,app,"
	for _, tc := range []struct {
		name     string
		state    string
		servers  string
		sessions map[string]string
		want     core.ProxyActivity
		asked    []string
	}{
		{name: "nothing connected", state: "no", servers: serversHeader},
		{name: "idle connections only: no server is asked", state: "no",
			servers: serversHeader + row + "app,idle,10.0.0.2,5432,x,x,11\n" + row + "jobs,used,10.0.0.2,5432,x,x,12\nS,app,pgbouncer,active,127.0.0.1,5432,x,x,0\n"},
		{name: "a transaction kept open and short ones, per database", state: "no",
			servers:  serversHeader + row + "app,active,10.0.0.2,5432,x,x,11\n" + row + "app,active,10.0.0.2,5432,x,x,12\n" + row + "jobs,active,10.0.0.2,5432,x,x,13\n",
			sessions: map[string]string{"10.0.0.2:5432": "11,app,active,0\n12,app,active,3\n13,jobs,idle in transaction,86400\n"},
			want: core.ProxyActivity{Transactions: []core.ProxyTransactions{
				{Database: "jobs", Phase: "idle in transaction", Count: 1, OldestSeconds: 86400},
				{Database: "app", Phase: "active", Count: 2, OldestSeconds: 3}}},
			asked: []string{"10.0.0.2:5432 pids=11,12,13"}},
		{name: "ended meanwhile: gone, or idle again", state: "no",
			servers:  serversHeader + row + "app,active,10.0.0.2,5432,x,x,11\n" + row + "app,active,10.0.0.2,5432,x,x,12\n",
			sessions: map[string]string{"10.0.0.2:5432": "12,app,idle,-1\n"},
			asked:    []string{"10.0.0.2:5432 pids=11,12"}},
		{name: "a read entry's transaction is asked for on its replica", state: "no",
			servers:  serversHeader + row + "app,active,10.0.0.2,5432,x,x,11\n" + row + "app_ro,active,10.0.0.3,5432,x,x,11\n",
			sessions: map[string]string{"10.0.0.2:5432": "11,app,idle,-1\n", "10.0.0.3:5432": "11,app,active,50\n"},
			want:     core.ProxyActivity{Transactions: []core.ProxyTransactions{{Database: "app", Phase: "active", Count: 1, OldestSeconds: 50}}},
			asked:    []string{"10.0.0.2:5432 pids=11", "10.0.0.3:5432 pids=11"}},
		{name: "a session the role may not see is counted, not passed", state: "no",
			servers:  serversHeader + row + "app,active,10.0.0.2,5432,x,x,11\n" + row + "app,active,10.0.0.2,5432,x,x,12\n",
			sessions: map[string]string{"10.0.0.2:5432": "11,app,,-1\n12,app,disabled,-1\n"},
			want:     core.ProxyActivity{Hidden: 2},
			asked:    []string{"10.0.0.2:5432 pids=11,12"}},
		{name: "left paused", state: "yes", servers: serversHeader, want: core.ProxyActivity{Paused: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, asked, err := activity(t, tc.state, tc.servers, tc.sessions)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) || !slices.Equal(asked, tc.asked) {
				t.Fatalf("got %+v, asked %q\nwant %+v, asked %q", got, asked, tc.want, tc.asked)
			}
		})
	}
}

// What cannot be read is an error, never "nothing is open".
func TestProxyActivityFailsClosed(t *testing.T) {
	bound := serversHeader + "S,app,app,active,10.0.0.2,5432,x,x,11\n"
	for name, tc := range map[string]struct {
		servers  string
		sessions map[string]string
	}{
		"no listing":         {servers: ""},
		"missing columns":    {servers: "database,state\napp,active\n"},
		"no backend":         {servers: serversHeader + "S,app,app,active,10.0.0.2,5432,x,x,0\n"},
		"no address":         {servers: serversHeader + "S,app,app,active,-h evil,5432,x,x,11\n"},
		"server unreachable": {servers: bound},
		"odd answer":         {servers: bound, sessions: map[string]string{"10.0.0.2:5432": "11,app,active\n"}},
		"no age":             {servers: bound, sessions: map[string]string{"10.0.0.2:5432": "11,app,active,soon\n"}},
	} {
		if _, _, err := activity(t, "no", tc.servers, tc.sessions); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// "already paused" says that new queries wait, not that the last transactions ended: only an
// empty server list does.
func TestPostgresHoldAlreadyPausedStillDrains(t *testing.T) {
	hold := func(ctx context.Context, servers ...string) (error, int) {
		listed := 0
		return holdPostgresTransactions(ctx, "", env, func(_ context.Context, s step) ([]byte, error) {
			switch s.argv[len(s.argv)-1] {
			case "PAUSE":
				if s.timeout != pgPauseTimeout || s.tolerate == nil || !s.tolerate("ERROR:  already paused") {
					t.Errorf("PAUSE step %+v", s)
				}
				return nil, nil
			case "SHOW SERVERS":
				out := servers[min(listed, len(servers)-1)]
				listed++
				return []byte("database,id\n" + out), nil
			}
			t.Errorf("unexpected command %q", s.argv)
			return nil, errors.New("unexpected")
		}), listed
	}
	if err, n := hold(t.Context(), "app,13\n", ""); err != nil || n != 2 {
		t.Fatalf("drained: %v after %d listings", err, n)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	if err, _ := hold(ctx, "app,13\n"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a proxy that still runs a transaction was reported as held: %v", err)
	}
	// A PAUSE that returns by itself has drained: nothing more is asked.
	err := holdPostgresTransactions(t.Context(), "", env, func(_ context.Context, s step) ([]byte, error) {
		if s.argv[len(s.argv)-1] != "PAUSE" {
			t.Errorf("ran %q", s.argv)
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("timed out")
	if err := holdPostgresTransactions(t.Context(), "", env, func(context.Context, step) ([]byte, error) { return nil, failure }); !errors.Is(err, failure) {
		t.Fatalf("a PAUSE that timed out: %v", err)
	}
}

// The panel may shorten a PAUSE, never lengthen it; anything else keeps the full time.
func TestPostgresHoldLimit(t *testing.T) {
	for position, want := range map[string]time.Duration{"": pgPauseTimeout, "12": 12 * time.Second, "900": pgPauseTimeout, "0": pgPauseTimeout, "a-1:2": pgPauseTimeout} {
		err := holdPostgresTransactions(t.Context(), position, env, func(ctx context.Context, s step) ([]byte, error) {
			if end, ok := ctx.Deadline(); s.timeout != want || !ok || time.Until(end) > want {
				t.Errorf("position %q: limit %s, want %s", position, s.timeout, want)
			}
			return nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
