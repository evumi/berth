package build

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/gitsrc"
)

func TestGitProgressStreamsCRAndKeepsFinalUpdate(t *testing.T) {
	var logs strings.Builder
	out := newLineWriter(NewRedactor(nil), func(b []byte) { logs.Write(b) })
	p := newGitProgress(out)
	now := time.Unix(1000, 0)
	p.now = func() time.Time { return now }
	for i := 1; i <= 99; i++ {
		fmt.Fprintf(p, "remote: Counting objects: %d%% (%d/100)\r", i, i)
	}
	if got := logs.String(); !strings.Contains(got, "1% (1/100)") || strings.Count(got, "Counting objects") != 1 {
		t.Fatalf("progress was buffered or flooded the log: %q", got)
	}
	fmt.Fprint(p, "remote: Counting objects: 100% (100/100), done.\r\nremote: Total 100\n")
	p.Flush()
	got := logs.String()
	if strings.Contains(got, "\r") || strings.Count(got, "Counting objects") != 2 || !strings.Contains(got, "100% (100/100), done.\n") || !strings.Contains(got, "Total 100") {
		t.Fatalf("unreadable or missing final progress: %q", got)
	}
}

func TestHeartbeatDoesNotSplitBufferedSecrets(t *testing.T) {
	secret := "build-token/with+special?bytes"
	basic := gitsrc.BasicAuthUser + ":" + secret
	var logs strings.Builder
	out := newLineWriter(NewRedactor([]string{secret, basic}), func(b []byte) { logs.Write(b) })
	p := newGitProgress(out)
	for _, token := range []string{secret, base64.StdEncoding.EncodeToString([]byte(basic))} {
		half := len(token) / 2
		fmt.Fprint(p, "remote: "+token[:half])
		out.idleLine(time.Now().Add(time.Minute), time.Second, "still running")
		fmt.Fprint(p, token[half:]+"\r")
	}
	// BuildKit also writes partial lines; a stage message must not flush their secret prefix.
	fmt.Fprint(out, "build step: "+secret[:10])
	out.Line("stage update")
	fmt.Fprint(out, secret[10:]+"\n")
	p.Flush()
	out.Flush()
	got := logs.String()
	if strings.Contains(got, "build-token") || strings.Contains(got, base64.StdEncoding.EncodeToString([]byte(basic))) || strings.Contains(got, "special?bytes") {
		t.Fatalf("secret split by heartbeat: %q", got)
	}
	if strings.Count(got, "***") != 3 || !strings.Contains(got, "still running") {
		t.Fatalf("missing safe progress: %q", got)
	}
}

func TestStageHeartbeatCancellationAndCompletion(t *testing.T) {
	logs := make(chan string, 20)
	out := newLineWriter(NewRedactor(nil), func(b []byte) { logs <- string(b) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runStageEvery(ctx, out, "resolving tools", 5*time.Millisecond, func() error {
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	deadline := time.After(time.Second)
	for {
		select {
		case line := <-logs:
			if strings.Contains(line, "still running") {
				cancel()
				err := <-done
				if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "resolving tools failed after") {
					t.Fatalf("missing stage or cancellation: %v", err)
				}
				// A subsequent stage cannot receive a heartbeat from the cancelled one.
				for len(logs) > 0 {
					<-logs
				}
				if err := runStage(ctx, out, "next", func() error { return nil }); err != nil {
					t.Fatal(err)
				}
				for len(logs) > 0 {
					if line := <-logs; strings.Contains(line, "resolving tools") {
						t.Fatal(line)
					}
				}
				return
			}
		case <-deadline:
			t.Fatal("silent stage produced no heartbeat")
		}
	}
}

func TestStageHeartbeatSkipsActiveOutput(t *testing.T) {
	var logs strings.Builder
	out := newLineWriter(NewRedactor(nil), func(b []byte) { logs.Write(b) })
	out.Line("real progress")
	out.idleLine(time.Now(), time.Second, "unexpected heartbeat")
	if strings.Contains(logs.String(), "heartbeat") {
		t.Fatal(logs.String())
	}
}

func TestMiseInstallWaitIsCancelable(t *testing.T) {
	miseGate <- struct{}{}
	defer func() { <-miseGate }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ensureMise(ctx, newLineWriter(NewRedactor(nil), nil))
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "waiting for mise installation") {
		t.Fatalf("installation lock ignored cancellation: %v", err)
	}
}

func TestBuildDoesNotLogRejectedCloneCredentials(t *testing.T) {
	for _, repo := range []string{"https://user:unlisted-password@example.com/repo", "https://example.com/repo?token=unlisted-password"} {
		var logs strings.Builder
		b := &Builder{cfg: Config{NewRedactor: NewRedactor}}
		_, err := b.Build(context.Background(), &agentpb.Build{
			OrgId: "org1", ProjectId: "project1", Image: "berth/app:build", RepoUrl: repo,
		}, func(chunk []byte) { logs.Write(chunk) })
		if err == nil || strings.Contains(logs.String()+err.Error(), "unlisted-password") {
			t.Fatalf("invalid clone URL leaked credentials: logs=%q err=%v", logs.String(), err)
		}
	}
}
