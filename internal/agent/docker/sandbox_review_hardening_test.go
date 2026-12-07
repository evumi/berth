package docker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/volume"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
)

func TestExecTarGzStreamOutLimitedRedactsRegularFiles(t *testing.T) {
	const secret = "sk-live-super-secret-value-987654"

	// Build an uncompressed tar containing a secret in both a regular file and a symlink target.
	var rawTar bytes.Buffer
	tw := tar.NewWriter(&rawTar)
	body := []byte("token=" + secret + " ok\n")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "notes.txt",
		Mode:     0o644,
		Size:     int64(len(body)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	se := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: rawTar.Bytes(), code: 0},
	}}
	red := redact.New([]string{secret})

	var out bytes.Buffer
	n, err := execTarGzStreamOutLimited(context.Background(), se, "c1", SandboxUser, []string{"tar", "-cf", "-", "-C", "/home/user", "."}, &out, 1<<20, red)
	if err != nil {
		t.Fatalf("execTarGzStreamOutLimited: %v", err)
	}
	if n == 0 || out.Len() == 0 {
		t.Fatalf("expected non-empty tar.gz output, got n=%d len=%d", n, out.Len())
	}

	gz, err := gzip.NewReader(bytes.NewReader(out.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatalf("tar.Next: %v", err)
	}
	got, err := io.ReadAll(tr)
	if err != nil {
		t.Fatalf("read tar entry: %v", err)
	}
	if strings.Contains(string(got), secret) {
		t.Fatalf("tar.gz leaked unredacted secret: %q", string(got))
	}
	want := "token=*** ok\n"
	if string(got) != want {
		t.Fatalf("redacted file = %q, want %q", string(got), want)
	}
	if hdr.Size != int64(len(want)) {
		t.Fatalf("tar header Size = %d, want %d", hdr.Size, len(want))
	}
}

func TestCodeInterpreterImageAndContextRedaction(t *testing.T) {
	const secret = "sk-code-secret-value-4242"
	red := redact.New([]string{secret})

	// 1. Valid clean PNG passes.
	cleanPNG := append([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, []byte("clean-image-bytes")...)
	cleanB64 := base64.StdEncoding.EncodeToString(cleanPNG)
	if got := sanitizeCodeImageBase64(cleanB64, "png", red); got != cleanB64 {
		t.Fatalf("clean PNG unexpectedly dropped: got %q", got)
	}

	// 2. Non-PNG bytes (forged exfiltration payload) are dropped.
	forgedB64 := base64.StdEncoding.EncodeToString([]byte("not a png at all"))
	if got := sanitizeCodeImageBase64(forgedB64, "png", red); got != "" {
		t.Fatalf("forged PNG should be dropped, got %q", got)
	}

	// 3. PNG embedding the raw secret in a trailing chunk is dropped.
	taintedPNG := append([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, []byte("tEXt"+secret)...)
	taintedB64 := base64.StdEncoding.EncodeToString(taintedPNG)
	if got := sanitizeCodeImageBase64(taintedB64, "png", red); got != "" {
		t.Fatalf("secret-carrying PNG should be dropped, got %q", got)
	}

	// 4. Context fields are redacted in redactAndConvertCodeResult.
	res := redactAndConvertCodeResult(&kernelDaemonResp{
		Stdout: "hi " + secret,
		Context: &kernelContextJSON{
			ID:       "ctx_" + secret,
			Language: "python",
			Cwd:      "/home/user/" + secret,
			Status:   "ready",
		},
		Contexts: []kernelContextJSON{{
			ID:  "ctx2_" + secret,
			Cwd: "/tmp/" + secret,
		}},
		Results: []kernelOutputJSON{{
			Text:      "val=" + secret,
			PNGBase64: taintedB64,
		}},
	}, red)
	if strings.Contains(res.GetStdout(), secret) ||
		strings.Contains(res.GetContext().GetId(), secret) ||
		strings.Contains(res.GetContext().GetCwd(), secret) ||
		strings.Contains(res.GetContexts()[0].GetCwd(), secret) ||
		strings.Contains(res.GetResults()[0].GetText(), secret) ||
		res.GetResults()[0].GetPngBase64() != "" {
		t.Fatalf("secret leaked in code interpreter result: %+v", res)
	}
}

func TestDownloadCheckpointArchiveRejectsTruncatedAEADAndCleansStage(t *testing.T) {
	// Build a valid encrypted gzipped tar checkpoint, then truncate its trailing AEAD auth bytes.
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	tw := tar.NewWriter(gz)
	data := []byte("checkpoint-state-payload")
	if err := tw.WriteHeader(&tar.Header{Name: "pages.img", Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()

	key := bytes.Repeat([]byte{0x42}, 32)
	scope := backupcrypto.Scope{OrgID: "org_a", ServiceID: "sbx_1", ObjectKey: "berth/ckpt.tar.gz"}
	var encBuf bytes.Buffer
	ew, err := backupcrypto.NewEncryptWriter(&encBuf, key, backupcrypto.HeaderMeta{
		KeyVersion: 1,
		OrgSalt:    bytes.Repeat([]byte{0x11}, backupcrypto.SaltSize),
		KDF:        backupcrypto.DefaultKDFParams(),
	}, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ew.Write(gzBuf.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := ew.Close(); err != nil {
		t.Fatal(err)
	}
	// Truncate final 8 bytes so AEAD authentication fails on drain.
	truncated := encBuf.Bytes()[:encBuf.Len()-8]

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(truncated)
	}))
	defer srv.Close()

	baseDir := t.TempDir()
	ckptDir := filepath.Join(baseDir, "ckpt_1")
	r := &Runtime{
		log:          slog.New(slog.DiscardHandler),
		snapshotDial: netguard.Policy{AllowLocal: true, AllowPrivate: true},
	}
	err = r.downloadCheckpointArchive(
		context.Background(),
		ckptDir,
		&agentpb.S3Target{Endpoint: srv.URL, Bucket: "bkt", AccessKey: "ak", SecretKey: "sk"},
		"berth/ckpt.tar.gz",
		[]*agentpb.BackupEncryption{{Key: key, KeyVersion: 1, OrgId: "org_a", ServiceId: "sbx_1"}},
	)
	if err == nil {
		t.Fatal("expected truncated encrypted checkpoint to fail authentication")
	}
	if _, statErr := os.Stat(ckptDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed checkpoint download must not publish ckptDir: statErr=%v", statErr)
	}
	entries, _ := os.ReadDir(baseDir)
	if len(entries) != 0 {
		t.Fatalf("expected staging dir to be cleaned up, found %v", entries)
	}
}

func TestEnsureSandboxVolumeValidatesNameAndOwnership(t *testing.T) {
	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/volumes/berth-sbx-foreign") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(volume.Volume{
				Name: "berth-sbx-foreign",
				Labels: map[string]string{
					LabelOrg:     "org_other",
					LabelSandbox: "sbx_other",
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	r := &Runtime{
		cli:    cli,
		engine: engine.Config{Kind: engine.Docker},
		log:    slog.New(slog.DiscardHandler),
	}

	if err := r.ensureSandboxVolume(context.Background(), "bad/name", "org_a", "sbx_1", 256); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid volume name err = %v, want ErrInvalid", err)
	}
	if err := r.ensureSandboxVolume(context.Background(), "berth-sbx-foreign", "org_a", "sbx_1", 256); !errors.Is(err, ErrInvalid) {
		t.Fatalf("foreign-owned volume err = %v, want ErrInvalid", err)
	}
}

func TestPauseSandboxRejectsAllowlistAndRollsBackOnS3Failure(t *testing.T) {
	// 1. Allowlist sandbox is refused memory pause at agent layer (Codex #3).
	allowCli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]container.Summary{{
				ID: "ctr_al1",
				Labels: map[string]string{
					LabelSandbox:        "sbx_al1",
					LabelOrg:            "org_a",
					LabelSandboxNetwork: string(core.SandboxNetworkAllowlist),
				},
			}})
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_al1/json"):
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:    "ctr_al1",
				State: &container.State{Running: true},
				Config: &container.Config{Labels: map[string]string{
					LabelSandbox:        "sbx_al1",
					LabelOrg:            "org_a",
					LabelSandboxNetwork: string(core.SandboxNetworkAllowlist),
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	rAllow := &Runtime{
		cli:              allowCli,
		engine:           engine.Config{Kind: engine.Docker},
		log:              slog.New(slog.DiscardHandler),
		sbxCheckpointDir: t.TempDir(),
	}
	if _, err := rAllow.PauseSandbox(context.Background(), &agentpb.PauseSandbox{
		SandboxId: "sbx_al1", OrgId: "org_a", CheckpointId: "ckpt_1",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("allowlist PauseSandbox err = %v, want ErrInvalid", err)
	}
	// Memory ResumeSandbox must also refuse allowlist sandboxes BEFORE ContainerStart.
	ckptAllowDir := filepath.Join(rAllow.sbxCheckpointDir, "sbx_al1", "ckpt_1")
	_ = os.MkdirAll(ckptAllowDir, 0o700)
	if _, err := rAllow.ResumeSandbox(context.Background(), &agentpb.ResumeSandbox{
		SandboxId: "sbx_al1", OrgId: "org_a", CheckpointId: "ckpt_1",
	}, nil, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("allowlist ResumeSandbox err = %v, want ErrInvalid", err)
	}

	// 2. When S3 upload fails after CheckpointCreate, PauseSandbox restores container via ContainerStart(CheckpointID)
	// and deletes local checkpoint so container stays running (Codex #5).
	ckptBase := t.TempDir()
	var rollbackStartCalled bool
	var rollbackCkptID string
	s3FailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer s3FailSrv.Close()

	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]container.Summary{{
				ID: "ctr_s3fail",
				Labels: map[string]string{
					LabelSandbox: "sbx_s3fail",
					LabelOrg:     "org_a",
				},
			}})
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_s3fail/json"):
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:    "ctr_s3fail",
				State: &container.State{Running: true},
				Config: &container.Config{Labels: map[string]string{
					LabelSandbox: "sbx_s3fail",
					LabelOrg:     "org_a",
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_s3fail/checkpoints") && r.Method == http.MethodPost:
			// Simulate daemon writing checkpoint dir.
			ckptDir := filepath.Join(ckptBase, "sbx_s3fail", "ckpt_s3fail")
			_ = os.MkdirAll(ckptDir, 0o700)
			_ = os.WriteFile(filepath.Join(ckptDir, "pages.img"), []byte("mem"), 0o600)
			w.WriteHeader(http.StatusCreated)
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_s3fail/start") && r.Method == http.MethodPost:
			rollbackStartCalled = true
			rollbackCkptID = r.URL.Query().Get("checkpoint")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	r := &Runtime{
		cli:              cli,
		engine:           engine.Config{Kind: engine.Docker},
		log:              slog.New(slog.DiscardHandler),
		sbxCheckpointDir: ckptBase,
		snapshotDial:     netguard.Policy{AllowLocal: true, AllowPrivate: true},
	}
	_, err := r.PauseSandbox(context.Background(), &agentpb.PauseSandbox{
		SandboxId:    "sbx_s3fail",
		OrgId:        "org_a",
		CheckpointId: "ckpt_s3fail",
		ArchiveS3:    &agentpb.S3Target{Endpoint: s3FailSrv.URL, Bucket: "bkt", AccessKey: "ak", SecretKey: "sk"},
		ArchiveKey:   "berth/ckpt_s3fail.tar.gz",
	})
	if err == nil || !strings.Contains(err.Error(), "archive checkpoint to S3") {
		t.Fatalf("PauseSandbox S3 fail err = %v, want S3 archive error", err)
	}
	if !rollbackStartCalled || rollbackCkptID != "ckpt_s3fail" {
		t.Fatalf("expected rollback ContainerStart with checkpoint=ckpt_s3fail, got called=%v ckpt=%q", rollbackStartCalled, rollbackCkptID)
	}
	if _, statErr := os.Stat(filepath.Join(ckptBase, "sbx_s3fail", "ckpt_s3fail")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected local checkpoint to be cleaned after successful rollback, statErr=%v", statErr)
	}
	if r.isSandboxPaused("sbx_s3fail") {
		t.Fatal("expected paused marker to be cleared after successful rollback")
	}
}

func TestHostMountArgsAndMountInfoParsing(t *testing.T) {
	// Shared namespace invokes mount/umount directly without nsenter.
	bin, argv := buildHostMountArgs(false, "/usr/bin/nsenter", "/usr/bin/mount", "-t", "ext4", "-o", "loop,nodev,nosuid", "--", "/var/lib/berth-agent/a.img", "/var/lib/docker/volumes/v/_data")
	if bin != "/usr/bin/mount" || !reflect.DeepEqual(argv, []string{"-t", "ext4", "-o", "loop,nodev,nosuid", "--", "/var/lib/berth-agent/a.img", "/var/lib/docker/volumes/v/_data"}) {
		t.Fatalf("shared ns args = (%q, %v)", bin, argv)
	}
	// Private mount namespace (e.g. systemd PrivateTmp=yes) wraps tool with nsenter into PID 1's mount namespace.
	bin, argv = buildHostMountArgs(true, "/usr/bin/nsenter", "/usr/bin/mount", "-t", "ext4", "-o", "loop,nodev,nosuid", "--", "/var/lib/berth-agent/a.img", "/var/lib/docker/volumes/v/_data")
	wantArgv := []string{"--mount=/proc/1/ns/mnt", "--", "/usr/bin/mount", "-t", "ext4", "-o", "loop,nodev,nosuid", "--", "/var/lib/berth-agent/a.img", "/var/lib/docker/volumes/v/_data"}
	if bin != "/usr/bin/nsenter" || !reflect.DeepEqual(argv, wantArgv) {
		t.Fatalf("private ns args = (%q, %v), want (%q, %v)", bin, argv, "/usr/bin/nsenter", wantArgv)
	}

	// Verify mountinfo parser matches exact mountpoint paths (including escaped spaces).
	miFile := filepath.Join(t.TempDir(), "mountinfo")
	miContent := "22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n" +
		"99 22 7:0 / /var/lib/docker/volumes/berth-sbx-org-1/_data rw,nosuid,nodev shared:2 - ext4 /dev/loop0 rw\n"
	if err := os.WriteFile(miFile, []byte(miContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if !isMountPointIn(miFile, "/var/lib/docker/volumes/berth-sbx-org-1/_data") {
		t.Fatal("expected mountpoint to be detected in mountinfo")
	}
	if isMountPointIn(miFile, "/var/lib/docker/volumes/berth-sbx-org-2/_data") {
		t.Fatal("unexpected match for unmounted volume path")
	}
}

func TestPausedSandboxWatchdogExemptionAndDeadlineOverrideAcrossRestarts(t *testing.T) {
	ckptBase := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	pastDL := now.Add(-2 * time.Hour).Unix()
	futureDL := now.Add(12 * time.Hour).Unix()

	containerRunning := false
	removed := false
	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		stateStr := container.StateExited
		if containerRunning {
			stateStr = container.StateRunning
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			if strings.Contains(r.URL.RawQuery, LabelSandboxWarm) {
				_ = json.NewEncoder(w).Encode([]container.Summary{})
				return
			}
			_ = json.NewEncoder(w).Encode([]container.Summary{{
				ID:    "ctr_p1",
				State: stateStr,
				Labels: map[string]string{
					LabelManaged:         "1",
					LabelSandbox:         "sbx_p1",
					LabelOrg:             "org_a",
					LabelSandboxDeadline: strconv.FormatInt(pastDL, 10),
				},
			}})
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_p1/json"):
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:    "ctr_p1",
				State: &container.State{Running: containerRunning},
				Config: &container.Config{Labels: map[string]string{
					LabelManaged:         "1",
					LabelSandbox:         "sbx_p1",
					LabelOrg:             "org_a",
					LabelSandboxDeadline: strconv.FormatInt(pastDL, 10),
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_p1/start") && r.Method == http.MethodPost:
			containerRunning = true
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_p1") && r.Method == http.MethodDelete:
			removed = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))

	// Fresh Runtime simulates an agent restart reading only disk state + engine labels.
	rt := &Runtime{
		cli:              cli,
		engine:           engine.Config{Kind: engine.Docker},
		log:              slog.New(slog.DiscardHandler),
		sbxCheckpointDir: ckptBase,
		sbxNow:           func() time.Time { return now },
	}
	ckptDir := filepath.Join(ckptBase, "sbx_p1", "ckpt_1")
	if err := os.MkdirAll(ckptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := rt.markSandboxPaused("sbx_p1", "ckpt_1"); err != nil {
		t.Fatal(err)
	}

	// 1. After restart/reconnect, ListSandboxes reports paused state with zero deadline.
	list, err := rt.ListSandboxes(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("ListSandboxes = (%+v, %v)", list, err)
	}
	if list[0].GetState() != "paused" || list[0].GetDeadlineUnix() != 0 {
		t.Fatalf("paused container reported as state=%q deadline=%d, want paused/0", list[0].GetState(), list[0].GetDeadlineUnix())
	}

	// 2. DestroyExpiredSandbox must NEVER remove a paused container even past its original label deadline.
	if err := rt.DestroyExpiredSandbox(context.Background(), "sbx_p1", "ctr_p1"); err != nil {
		t.Fatalf("DestroyExpiredSandbox on paused: %v", err)
	}
	if removed {
		t.Fatal("DestroyExpiredSandbox removed a paused container")
	}

	// 3. Resume clears paused marker and persists the extended hard deadline so a subsequent
	// reconnect does not reap the resumed container using its stale immutable creation label.
	res, err := rt.ResumeSandbox(context.Background(), &agentpb.ResumeSandbox{
		SandboxId:    "sbx_p1",
		OrgId:        "org_a",
		CheckpointId: "ckpt_1",
		FallbackSpec: &agentpb.CreateSandbox{
			SandboxId:        "sbx_p1",
			OrgId:            "org_a",
			HardDeadlineUnix: futureDL,
		},
	}, nil, nil)
	if err != nil || res.GetRestoredMode() != "memory" {
		t.Fatalf("ResumeSandbox = (%+v, %v)", res, err)
	}
	if rt.isSandboxPaused("sbx_p1") {
		t.Fatal("expected paused marker to be cleared after ResumeSandbox")
	}
	list, err = rt.ListSandboxes(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("ListSandboxes after resume = (%+v, %v)", list, err)
	}
	if list[0].GetState() != "running" || list[0].GetDeadlineUnix() != futureDL {
		t.Fatalf("resumed container reported as state=%q deadline=%d, want running/%d", list[0].GetState(), list[0].GetDeadlineUnix(), futureDL)
	}
	if err := rt.DestroyExpiredSandbox(context.Background(), "sbx_p1", "ctr_p1"); err != nil {
		t.Fatalf("DestroyExpiredSandbox after resume: %v", err)
	}
	if removed {
		t.Fatal("DestroyExpiredSandbox reaped resumed container before its extended deadline")
	}
}

func TestForkSandboxReadOnlyRejectsTmpfs(t *testing.T) {
	rt := &Runtime{
		engine: engine.Config{Kind: engine.Docker},
		log:    slog.New(slog.DiscardHandler),
	}
	_, err := rt.ForkSandbox(context.Background(), &agentpb.ForkSandbox{
		SourceSandboxId: "sbx_src",
		SourceOrgId:     "org_a",
		Target: &agentpb.CreateSandbox{
			SandboxId:     "sbx_dst",
			OrgId:         "org_a",
			Image:         "alpine:3.21",
			StorageMode:   string(core.SandboxStorageTmpfs),
			WorkspaceMode: string(core.SandboxWorkspaceReadOnly),
		},
	}, nil, nil)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("ForkSandbox read-only+tmpfs err = %v, want ErrInvalid", err)
	}
}

func TestCodeContextSecretsRetainedAcrossExecutionsAndAgentRestart(t *testing.T) {
	ckptBase := t.TempDir()
	const (
		containerSecret = "sk-container-secret-aaa111"
		contextSecret   = "sk-context-secret-bbb222"
		runSecret       = "sk-run-secret-ccc333"
	)
	ins := container.InspectResponse{
		ID:    "ctr_code1",
		State: &container.State{Running: true},
		Config: &container.Config{
			Env: []string{
				"CONTAINER_KEY=" + containerSecret,
				"LOG_LEVEL=debug",
			},
			Labels: map[string]string{
				LabelSandbox:   "sbx_code1",
				LabelOrg:       "org_a",
				LabelRedactEnv: "CONTAINER_KEY",
			},
		},
	}

	// Simulate create_context introducing contextSecret and a run_code introducing runSecret.
	rt1 := &Runtime{
		engine:           engine.Config{Kind: engine.Docker},
		log:              slog.New(slog.DiscardHandler),
		sbxCheckpointDir: ckptBase,
	}
	if err := rt1.rememberSandboxSecrets("sbx_code1", sandboxSecretsFromEnvMap(map[string]string{
		"PRIVATE_API_KEY": contextSecret,
		"LOG_LEVEL":       "info", // public log variable must not be redacted
	})); err != nil {
		t.Fatalf("rememberSandboxSecrets(context): %v", err)
	}
	if err := rt1.rememberSandboxSecrets("sbx_code1", sandboxSecretsFromEnvMap(map[string]string{
		"STEP_TOKEN": runSecret,
	})); err != nil {
		t.Fatalf("rememberSandboxSecrets(run): %v", err)
	}

	// Subsequent execution without resending env must still redact all three secrets.
	red1 := rt1.sandboxRedactor("sbx_code1", ins, nil)
	sample := "c=" + containerSecret + " ctx=" + contextSecret + " run=" + runSecret + " b64=" + base64.StdEncoding.EncodeToString([]byte(contextSecret)) + " lvl=info"
	got1 := red1.String(sample)
	for _, secret := range []string{containerSecret, contextSecret, runSecret, base64.StdEncoding.EncodeToString([]byte(contextSecret))} {
		if strings.Contains(got1, secret) {
			t.Fatalf("same-process redactor leaked %q in %q", secret, got1)
		}
	}
	if !strings.Contains(got1, "lvl=info") {
		t.Fatalf("public LOG_LEVEL value was over-redacted: %q", got1)
	}

	// Simulate an agent restart (brand-new Runtime with empty in-memory maps, same disk state).
	rt2 := &Runtime{
		engine:           engine.Config{Kind: engine.Docker},
		log:              slog.New(slog.DiscardHandler),
		sbxCheckpointDir: ckptBase,
	}
	red2 := rt2.sandboxRedactor("sbx_code1", ins, nil)
	got2 := red2.String(sample)
	for _, secret := range []string{containerSecret, contextSecret, runSecret} {
		if strings.Contains(got2, secret) {
			t.Fatalf("post-restart redactor leaked %q in %q", secret, got2)
		}
	}

	// Exceeding maxPersistedSandboxSecrets fails closed without evicting earlier active secrets.
	bulk := make([]string, 0, maxPersistedSandboxSecrets-2)
	for i := range maxPersistedSandboxSecrets - 2 {
		bulk = append(bulk, "sk-bulk-secret-"+strconv.Itoa(i))
	}
	if err := rt2.rememberSandboxSecrets("sbx_code1", bulk); err != nil {
		t.Fatalf("filling up to cap failed: %v", err)
	}
	if err := rt2.rememberSandboxSecrets("sbx_code1", []string{"sk-overflow-secret-513"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("overflow rememberSandboxSecrets err = %v, want ErrInvalid", err)
	}
	rt3 := &Runtime{
		engine:           engine.Config{Kind: engine.Docker},
		log:              slog.New(slog.DiscardHandler),
		sbxCheckpointDir: ckptBase,
	}
	if got := rt3.sandboxRedactor("sbx_code1", ins, nil).String(contextSecret); strings.Contains(got, contextSecret) {
		t.Fatalf("earlier context secret was evicted after cap overflow: %q", got)
	}

	// Clearing persisted secrets (e.g. on StopSandbox) removes the .redact file.
	rt2.clearPersistedSandboxSecrets("sbx_code1")
	if _, err := os.Stat(filepath.Join(ckptBase, "sbx_code1", sandboxRedactSecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .redact to be removed on clear, err=%v", err)
	}
}

func TestCheckpointReclamationAcrossPauseResumeCycles(t *testing.T) {
	ckptBase := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	running := true

	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]container.Summary{{
				ID: "ctr_cyc1",
				Labels: map[string]string{
					LabelManaged: "1",
					LabelSandbox: "sbx_cyc1",
					LabelOrg:     "org_a",
				},
			}})
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_cyc1/json"):
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:    "ctr_cyc1",
				State: &container.State{Running: running},
				Config: &container.Config{Labels: map[string]string{
					LabelManaged: "1",
					LabelSandbox: "sbx_cyc1",
					LabelOrg:     "org_a",
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_cyc1/checkpoints") && r.Method == http.MethodPost:
			var body struct {
				CheckpointID string `json:"CheckpointID"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			ckptDir := filepath.Join(ckptBase, "sbx_cyc1", body.CheckpointID)
			_ = os.MkdirAll(ckptDir, 0o700)
			_ = os.WriteFile(filepath.Join(ckptDir, "pages.img"), []byte("memory-pages"), 0o600)
			running = false
			w.WriteHeader(http.StatusCreated)
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_cyc1/start") && r.Method == http.MethodPost:
			running = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))

	rt := &Runtime{
		cli:              cli,
		engine:           engine.Config{Kind: engine.Docker},
		log:              slog.New(slog.DiscardHandler),
		sbxCheckpointDir: ckptBase,
		sbxNow:           func() time.Time { return now },
	}
	// Seed a runtime code-context secret and a stale superseded checkpoint directory.
	if err := rt.rememberSandboxSecrets("sbx_cyc1", []string{"sk-survives-pause-resume"}); err != nil {
		t.Fatalf("rememberSandboxSecrets: %v", err)
	}
	staleDir := filepath.Join(ckptBase, "sbx_cyc1", "ckpt_stale_0")
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "pages.img"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Cycle 1 Pause: creates ckpt_1, prunes ckpt_stale_0, keeps .paused and .redact.
	if _, err := rt.PauseSandbox(context.Background(), &agentpb.PauseSandbox{
		SandboxId: "sbx_cyc1", OrgId: "org_a", CheckpointId: "ckpt_1",
	}); err != nil {
		t.Fatalf("PauseSandbox(ckpt_1): %v", err)
	}
	if _, err := os.Stat(staleDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale checkpoint was not reclaimed during PauseSandbox, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(ckptBase, "sbx_cyc1", "ckpt_1")); err != nil {
		t.Fatalf("active checkpoint ckpt_1 missing after PauseSandbox: %v", err)
	}

	// Cycle 1 Resume: restores memory, reclaims consumed ckpt_1, keeps .deadline and .redact.
	if _, err := rt.ResumeSandbox(context.Background(), &agentpb.ResumeSandbox{
		SandboxId: "sbx_cyc1", OrgId: "org_a", CheckpointId: "ckpt_1",
		FallbackSpec: &agentpb.CreateSandbox{
			SandboxId: "sbx_cyc1", OrgId: "org_a", HardDeadlineUnix: now.Add(time.Hour).Unix(),
		},
	}, nil, nil); err != nil {
		t.Fatalf("ResumeSandbox(ckpt_1): %v", err)
	}
	if _, err := os.Stat(filepath.Join(ckptBase, "sbx_cyc1", "ckpt_1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("consumed checkpoint ckpt_1 was not reclaimed after ResumeSandbox, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(ckptBase, "sbx_cyc1", sandboxDeadlineOverrideFile)); err != nil {
		t.Fatalf("expected .deadline marker to survive checkpoint pruning: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ckptBase, "sbx_cyc1", sandboxRedactSecretsFile)); err != nil {
		t.Fatalf("expected .redact secrets to survive checkpoint pruning: %v", err)
	}

	// Cycle 2 Pause + Resume: no leftover checkpoint directories remain on disk.
	if _, err := rt.PauseSandbox(context.Background(), &agentpb.PauseSandbox{
		SandboxId: "sbx_cyc1", OrgId: "org_a", CheckpointId: "ckpt_2",
	}); err != nil {
		t.Fatalf("PauseSandbox(ckpt_2): %v", err)
	}
	if _, err := rt.ResumeSandbox(context.Background(), &agentpb.ResumeSandbox{
		SandboxId: "sbx_cyc1", OrgId: "org_a", CheckpointId: "ckpt_2",
	}, nil, nil); err != nil {
		t.Fatalf("ResumeSandbox(ckpt_2): %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(ckptBase, "sbx_cyc1"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("unexpected leftover checkpoint entry %q after cycle 2 resume", e.Name())
		}
	}
}

func TestSandboxWatchDiffHandlesEmptySnapshots(t *testing.T) {
	awkBin, err := exec.LookPath("awk")
	if err != nil {
		t.Skip("awk not found")
	}
	if strings.Contains(sandboxWatchScript, "NR==FNR") {
		t.Fatal("sandboxWatchScript must not use NR==FNR (breaks when prev snapshot is empty)")
	}
	start := strings.Index(sandboxWatchScript, "awk -F '\\t' '")
	if start < 0 {
		t.Fatal("awk invocation not found in sandboxWatchScript")
	}
	rest := sandboxWatchScript[start+len("awk -F '\\t' '"):]
	end := strings.Index(rest, "' \"$prev\" \"$curr\"")
	if end < 0 {
		t.Fatal("awk script terminator not found in sandboxWatchScript")
	}
	prog := rest[:end]

	dir := t.TempDir()
	prev := filepath.Join(dir, "prev")
	curr := filepath.Join(dir, "curr")

	// Empty prev -> newly created file must emit CREATE (never DELETE).
	if err := os.WriteFile(prev, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(curr, []byte("/home/user/new.txt\tf\t100:5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(awkBin, "-F", "\t", prog, prev, curr).CombinedOutput()
	if err != nil {
		t.Fatalf("awk empty->created failed: %v (%s)", err, out)
	}
	if strings.TrimSpace(string(out)) != "CREATE\t/home/user/new.txt" {
		t.Fatalf("empty->created output = %q, want CREATE\\t/home/user/new.txt", string(out))
	}

	// Existing file -> empty curr must emit DELETE.
	if err := os.WriteFile(prev, []byte("/home/user/new.txt\tf\t100:5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(curr, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = exec.Command(awkBin, "-F", "\t", prog, prev, curr).CombinedOutput()
	if err != nil {
		t.Fatalf("awk created->empty failed: %v (%s)", err, out)
	}
	if strings.TrimSpace(string(out)) != "DELETE\t/home/user/new.txt" {
		t.Fatalf("created->empty output = %q, want DELETE\\t/home/user/new.txt", string(out))
	}
}

func TestRevertSandboxPreservesWorkspaceOnSnapshotError(t *testing.T) {
	// S3 returns 404 or corrupted data; RevertSandbox must fail BEFORE invoking ExecCreate to clear /home/user.
	var execCreated bool
	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]container.Summary{{
				ID:    "ctr_rev1",
				State: container.StateRunning,
				Labels: map[string]string{
					LabelManaged: "1",
					LabelSandbox: "sbx_rev1",
					LabelOrg:     "org_a",
				},
			}})
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_rev1/json"):
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:    "ctr_rev1",
				State: &container.State{Running: true},
				Config: &container.Config{Labels: map[string]string{
					LabelManaged:          "1",
					LabelSandbox:          "sbx_rev1",
					LabelOrg:              "org_a",
					LabelSandboxWorkspace: string(core.SandboxWorkspaceWrite),
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/exec") && r.Method == http.MethodPost:
			execCreated = true
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))

	s3Corrupt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "12")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not-a-gzip!!"))
	}))
	defer s3Corrupt.Close()

	rt := &Runtime{
		cli:          cli,
		engine:       engine.Config{Kind: engine.Docker},
		log:          slog.New(slog.DiscardHandler),
		snapshotDial: netguard.Policy{AllowLocal: true, AllowPrivate: true},
	}
	err := rt.RevertSandbox(context.Background(), &agentpb.RevertSandbox{
		SandboxId:   "sbx_rev1",
		OrgId:       "org_a",
		SnapshotKey: "org_a/snaps/bad.tar.gz",
		SnapshotS3: &agentpb.S3Target{
			Endpoint:  s3Corrupt.URL,
			Bucket:    "bkt",
			AccessKey: "ak",
			SecretKey: "sk-super-secret",
		},
	})
	if err == nil {
		t.Fatal("expected RevertSandbox to fail on corrupted snapshot")
	}
	if strings.Contains(err.Error(), "sk-super-secret") {
		t.Fatalf("RevertSandbox error leaked S3 secret: %v", err)
	}
	if execCreated {
		t.Fatal("RevertSandbox cleared /home/user before validating replacement snapshot")
	}
}

func TestPauseSandboxReplayRecoversPersistedArchiveOutcomeAfterRestart(t *testing.T) {
	ckptBase := t.TempDir()
	ctrRunning := true
	uploadCount := 0
	s3OK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><Bucket>bkt</Bucket><Key>k</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut:
			_, _ = io.Copy(io.Discard, r.Body)
			uploadCount++
			w.Header().Set("ETag", `"etag-1"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") != "":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><Bucket>bkt</Bucket><Key>k</Key><ETag>"etag-1"</ETag></CompleteMultipartUploadResult>`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer s3OK.Close()

	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]container.Summary{{
				ID: "ctr_arc1",
				Labels: map[string]string{
					LabelSandbox:        "sbx_arc1",
					LabelOrg:            "org_a",
					LabelSandboxNetwork: string(core.SandboxNetworkIsolated),
				},
			}})
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_arc1/json"):
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:    "ctr_arc1",
				State: &container.State{Running: ctrRunning},
				Config: &container.Config{Labels: map[string]string{
					LabelSandbox:        "sbx_arc1",
					LabelOrg:            "org_a",
					LabelSandboxNetwork: string(core.SandboxNetworkIsolated),
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_arc1/checkpoints") && r.Method == http.MethodPost:
			// Simulate CheckpointCreate writing checkpoint dir and stopping container.
			dir := filepath.Join(ckptBase, "sbx_arc1", "ckpt_arc1")
			_ = os.MkdirAll(dir, 0o700)
			_ = os.WriteFile(filepath.Join(dir, "state.img"), []byte("checkpoint-bytes"), 0o600)
			ctrRunning = false
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))

	rt := &Runtime{
		cli:              cli,
		engine:           engine.Config{Kind: engine.Docker},
		log:              slog.New(slog.DiscardHandler),
		sbxCheckpointDir: ckptBase,
		snapshotDial:     netguard.Policy{AllowLocal: true, AllowPrivate: true},
	}
	req := &agentpb.PauseSandbox{
		SandboxId:    "sbx_arc1",
		OrgId:        "org_a",
		CheckpointId: "ckpt_arc1",
		ArchiveKey:   "berth/sandbox-checkpoints/org_a/sbx_arc1/ckpt_arc1.tar.gz",
		ArchiveS3: &agentpb.S3Target{
			Endpoint:  s3OK.URL,
			Bucket:    "bkt",
			Region:    "us-east-1",
			AccessKey: "ak",
			SecretKey: "sk",
		},
	}

	// First Pause checkpoints, uploads to S3, and writes .paused + .archived markers.
	res1, err := rt.PauseSandbox(context.Background(), req)
	if err != nil {
		t.Fatalf("first PauseSandbox: %v", err)
	}
	if !res1.GetArchived() || uploadCount != 1 {
		t.Fatalf("first PauseSandbox archived=%v uploads=%d, want true/1", res1.GetArchived(), uploadCount)
	}

	// Simulate agent process restart (fresh Runtime, empty result cache) and panel replay of PauseSandbox.
	rtRestarted := &Runtime{
		cli:              cli,
		engine:           engine.Config{Kind: engine.Docker},
		log:              slog.New(slog.DiscardHandler),
		sbxCheckpointDir: ckptBase,
		snapshotDial:     netguard.Policy{AllowLocal: true, AllowPrivate: true},
	}
	res2, err := rtRestarted.PauseSandbox(context.Background(), &agentpb.PauseSandbox{
		SandboxId:    "sbx_arc1",
		OrgId:        "org_a",
		CheckpointId: "ckpt_arc1",
		ArchiveKey:   req.ArchiveKey,
		ArchiveS3:    req.ArchiveS3,
	})
	if err != nil {
		t.Fatalf("replayed PauseSandbox after restart: %v", err)
	}
	if !res2.GetArchived() || res2.GetSizeBytes() != res1.GetSizeBytes() {
		t.Fatalf("replayed PauseSandbox archived=%v size=%d, want true/%d", res2.GetArchived(), res2.GetSizeBytes(), res1.GetSizeBytes())
	}
	if uploadCount != 1 {
		t.Fatalf("replayed PauseSandbox re-uploaded to S3 (%d times), want 1 (recovered from .archived marker)", uploadCount)
	}
}
