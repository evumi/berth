package databases

import (
	"strings"
	"testing"
)

const restoreTarget = "2026-11-24 12:34:56.123456+00"

func restoreFiles(extra map[string]string) map[string]string {
	f := map[string]string{
		"PG_VERSION": "17\n", "pg_hba.conf": "", "base": "restored data",
		"postgresql.auto.conf": "primary_conninfo = 'host=old'\nwork_mem = '8MB'\n",
		"berth-restore/target": restoreTarget + "\n", "berth-restore/wal/000000010000000000000003": "wal",
	}
	for k, v := range extra {
		f[k] = v
	}
	return f
}

func TestPostgresMemberScriptRestore(t *testing.T) {
	primary := map[string]string{"BERTH_ROLE": "primary"}
	wantArgs := []string{
		"-c restore_command=cp ", "/berth-restore/wal/%f %p", "-c recovery_target_time=" + restoreTarget,
		"-c recovery_target_action=promote", "-c recovery_target_inclusive=true",
	}
	tests := []struct {
		name        string
		files       map[string]string
		env         map[string]string
		wantErr     bool
		wantArgs    bool
		wantSignal  bool // recovery.signal exists afterwards
		wantStarted bool // berth-restore/started exists afterwards
	}{
		{name: "first start of a restored volume", files: restoreFiles(nil), env: primary, wantArgs: true, wantSignal: true, wantStarted: true},
		// A crash during replay: PostgreSQL still has recovery.signal, the same settings apply.
		{name: "restart while replaying", files: restoreFiles(map[string]string{"berth-restore/started": "", "recovery.signal": ""}), env: primary, wantArgs: true, wantSignal: true, wantStarted: true},
		// PostgreSQL promoted itself (it removed recovery.signal) and the agent has not cleaned up
		// yet: a restart must not recover again.
		{name: "restart after promotion", files: restoreFiles(map[string]string{"berth-restore/started": ""}), env: primary, wantStarted: true},
		{name: "not a restore", files: map[string]string{"PG_VERSION": "17\n", "pg_hba.conf": "", "base": "x"}, env: primary},
		{name: "a replica never restores", files: restoreFiles(nil), env: map[string]string{"BERTH_ROLE": "replica", "BERTH_START_TOKEN": "t"}},
		{name: "target with a shell command", files: restoreFiles(map[string]string{"berth-restore/target": "2026-11-24 12:34:56+00'; touch /tmp/x; '\n"}), env: primary, wantErr: true},
		{name: "target with a postgres option", files: restoreFiles(map[string]string{"berth-restore/target": "2026-11-24 12:34:56+00 -c fsync=off\n"}), env: primary, wantErr: true},
		{name: "target in a local zone", files: restoreFiles(map[string]string{"berth-restore/target": "2026-11-24 12:34:56+09\n"}), env: primary, wantErr: true},
		{name: "empty target", files: restoreFiles(map[string]string{"berth-restore/target": "\n"}), env: primary, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := dataDir(t, tt.files)
			out, err := runPostgresMemberScript(t, d, tt.env)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err %v:\n%s", err, out)
			}
			if tt.wantErr {
				if !strings.Contains(out, "refusing to start") || exists(d, "recovery.signal") || exists(d, "berth-restore/started") {
					t.Fatalf("a bad target was not refused cleanly:\n%s", out)
				}
				return
			}
			line := out[strings.LastIndex(out, "args:"):]
			for _, w := range wantArgs {
				if strings.Contains(line, w) != tt.wantArgs {
					t.Fatalf("args %q: contains %q = %v, want %v", line, w, !tt.wantArgs, tt.wantArgs)
				}
			}
			if exists(d, "recovery.signal") != tt.wantSignal || exists(d, "berth-restore/started") != tt.wantStarted || exists(d, "standby.signal") != (tt.env["BERTH_ROLE"] == "replica") {
				t.Fatalf("recovery.signal %v started %v standby.signal %v:\n%s", exists(d, "recovery.signal"), exists(d, "berth-restore/started"), exists(d, "standby.signal"), out)
			}
			if tt.wantArgs {
				// A standby's connection to a primary that does not exist for this copy is dropped; other settings stay.
				b := readFile(t, d, "postgresql.auto.conf")
				if strings.Contains(b, "primary_conninfo") || !strings.Contains(b, "work_mem") {
					t.Fatalf("postgresql.auto.conf = %q", b)
				}
				if !exists(d, "base") {
					t.Fatal("data was touched")
				}
			}
		})
	}
}

func TestPostgresMemberScriptBoundsSlotWAL(t *testing.T) {
	// A slot the PITR archiver holds can only make the primary keep this much WAL.
	if !strings.Contains(postgresMemberScript, "-c max_slot_wal_keep_size=4096 ") {
		t.Fatal("max_slot_wal_keep_size is not set on the member")
	}
	if strings.Contains(postgresMemberScript, "archive_command") {
		t.Fatal("the database must not archive by itself: no storage credentials belong in the tenant container")
	}
}
