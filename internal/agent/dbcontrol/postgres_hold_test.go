package dbcontrol

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPostgresHoldInstallsGlobalPauseBeforeDisconnect(t *testing.T) {
	started, drained := make(chan struct{}), make(chan struct{})
	stateChecks, serverChecks := 0, 0
	var commands []string
	err := holdPostgresSessions(context.Background(), env, func(ctx context.Context, s step) ([]byte, error) {
		command := s.argv[len(s.argv)-1]
		if s.stdin != "" {
			command = "disconnect clients"
		}
		if strings.Contains(strings.Join(s.argv, " "), secret) {
			t.Error("credential in argv")
		}
		if command == "PAUSE" {
			close(started)
			select {
			case <-drained:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		<-started
		commands = append(commands, command)
		switch command {
		case "SHOW STATE":
			stateChecks++
			if stateChecks == 1 {
				return []byte("key,value\npaused,no\n"), nil
			}
			return []byte("key,value\npaused,yes\n"), nil
		case "SHOW CLIENTS":
			if stateChecks < 2 {
				t.Error("disconnect began before global pause")
			}
			return []byte("database,id\napp,12\npgbouncer,99\n"), nil
		case "disconnect clients":
			if s.stdin != "KILL_CLIENT 12;\n" {
				t.Errorf("disconnect commands = %q", s.stdin)
			}
			return nil, nil
		case "SHOW SERVERS":
			serverChecks++
			if serverChecks == 1 {
				return []byte("database,id\napp,13\n"), nil
			}
			close(drained)
			return []byte("database,id\n"), nil
		default:
			t.Errorf("unexpected command %q", command)
			return nil, errors.New("unexpected command")
		}
	})
	if err != nil || serverChecks != 2 {
		t.Fatalf("hold = %v; commands %v", err, commands)
	}
}

func TestPostgresHoldFailuresRemainClosed(t *testing.T) {
	for _, failed := range []string{"PAUSE", "SHOW STATE", "SHOW CLIENTS", "disconnect clients", "SHOW SERVERS"} {
		t.Run(failed, func(t *testing.T) {
			failure := errors.New("injected failure")
			started := make(chan struct{})
			err := holdPostgresSessions(context.Background(), env, func(ctx context.Context, s step) ([]byte, error) {
				command := s.argv[len(s.argv)-1]
				if s.stdin != "" {
					command = "disconnect clients"
				}
				if command == "PAUSE" {
					close(started)
					if command == failed {
						return nil, failure
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}
				<-started
				if command == failed {
					return nil, failure
				}
				switch command {
				case "SHOW STATE":
					return []byte("key,value\npaused,yes\n"), nil
				case "SHOW CLIENTS":
					return []byte("database,id\napp,12\n"), nil
				case "disconnect clients":
					return nil, nil
				case "SHOW SERVERS":
					return []byte("database,id\n"), nil
				default:
					t.Errorf("unsafe command on failure: %q", command)
					return nil, failure
				}
			})
			if !errors.Is(err, failure) {
				t.Fatalf("hold error = %v", err)
			}
		})
	}
}

func TestPostgresHoldCancellationJoinsPause(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	stopped := make(chan struct{})
	err := holdPostgresSessions(ctx, env, func(ctx context.Context, s step) ([]byte, error) {
		if s.argv[len(s.argv)-1] == "PAUSE" {
			<-ctx.Done()
			close(stopped)
			return nil, ctx.Err()
		}
		return []byte("key,value\npaused,no\n"), nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hold error = %v", err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("returned before pending pause ended")
	}
}

func TestPgBouncerClientListing(t *testing.T) {
	ids, err := pgBouncerClientIDs([]byte("database,id\n\"odd,db\",12\npgbouncer,99\n(nodb),13\n"))
	if err != nil || strings.Join(ids, ",") != "12,13" {
		t.Fatalf("client IDs = %v: %v", ids, err)
	}
	for _, out := range []string{"", "database\napp\n", "database,id\napp\n", "database,id\napp,0\n", "database,id\napp,-1\n", "database,id\napp,12;RESUME\n"} {
		if _, err := pgBouncerClientIDs([]byte(out)); err == nil {
			t.Errorf("accepted malformed client listing %q", out)
		}
	}
}

func TestPgBouncerSocketListingLimit(t *testing.T) {
	var listing strings.Builder
	listing.WriteString("database,id,application_name\n")
	for id := 1; id <= 4000; id++ {
		listing.WriteString("app," + strconv.Itoa(id) + "," + strings.Repeat("a", 100) + "\n")
	}
	out := []byte(listing.String())
	if len(out) <= maxOutput {
		t.Fatal("fixture must exceed the default exec limit")
	}
	for _, command := range []string{"SHOW CLIENTS", "SHOW SERVERS"} {
		s := pgbouncerCSV(env, command)
		buffer := limitedBuffer{limit: s.stdoutLimit}
		if _, err := buffer.Write(out); err != nil {
			t.Fatalf("%s rejected a full pool: %v", command, err)
		}
		if _, err := buffer.Write(make([]byte, s.stdoutLimit)); err == nil {
			t.Fatal("socket listing output must remain bounded")
		}
	}
	ordinary := limitedBuffer{limit: pgbouncerCSV(env, "SHOW STATE").stdoutLimit}
	if _, err := ordinary.Write(out); err == nil {
		t.Fatal("ordinary operations must retain the default output limit")
	}
	ids, err := pgBouncerClientIDs(out)
	if err != nil || len(ids) != 4000 {
		t.Fatalf("full pool listing: %d IDs, %v", len(ids), err)
	}
	batch := pgbouncerDisconnectClients(env, ids)
	if strings.Count(batch.stdin, "KILL_CLIENT ") != 4000 || strings.Contains(strings.Join(batch.argv, " "), "-c") {
		t.Fatal("full pool must use separate stdin commands in a single exec")
	}
}

func TestPostgresHoldDoesNotIgnoreSurvivingServers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := holdPostgresSessions(ctx, env, func(ctx context.Context, s step) ([]byte, error) {
		if s.stdin != "" {
			// psql can exit successfully even if KILL_CLIENT failed. Server
			// verification, not the batch exit code, must reject this hold.
			return nil, nil
		}
		switch s.argv[len(s.argv)-1] {
		case "PAUSE":
			return nil, nil // already paused does not imply fully drained
		case "SHOW STATE":
			return []byte("key,value\npaused,yes\n"), nil
		case "SHOW CLIENTS":
			return []byte("database,id\napp,12\n"), nil
		case "SHOW SERVERS":
			return []byte("database,id\napp,13\n"), nil
		default:
			t.Error("unexpected command")
			return nil, errors.New("unexpected command")
		}
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("surviving session must fail the hold: %v", err)
	}
}
