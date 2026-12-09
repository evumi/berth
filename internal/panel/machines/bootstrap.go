package machines

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// StandaloneJobPayload carries one ephemeral GitHub Actions job assignment returned to an
// isolated standalone_runner VM (either at initial bootstrap or during same_org_hourly claim).
type StandaloneJobPayload struct {
	JobID             string `json:"job_id"`
	EncodedJITConfig  string `json:"encoded_jit_config"`
	CacheURL          string `json:"cache_url,omitempty"`
	CacheToken        string `json:"cache_token,omitempty"`
	TimeoutSeconds    int    `json:"timeout_seconds"`
	RepoFullName      string `json:"repo_full_name,omitempty"`
}

// BootstrapExchangeResult is returned once over HTTPS when a newly booted VM redeems its
// single-use bootstrap_token.
type BootstrapExchangeResult struct {
	Mode          core.BootstrapMode    `json:"mode"`
	MachineID     string                `json:"machine_id"`
	MachineName   string                `json:"machine_name,omitempty"`
	PanelURL      string                `json:"panel_url,omitempty"`
	GRPCAddr      string                `json:"grpc_addr,omitempty"`
	CAFingerprint string                `json:"ca_fingerprint,omitempty"`
	JoinToken     string                `json:"join_token,omitempty"`   // berth_node only
	RunnerToken   string                `json:"runner_token,omitempty"` // standalone_runner only
	ReusePolicy   core.ReusePolicy      `json:"reuse_policy,omitempty"`
	InitialJob    *StandaloneJobPayload `json:"initial_job,omitempty"`
}

// ExchangeBootstrapToken atomically consumes a VM's one-time bootstrap token and returns
// its mode-specific runtime credentials (never stored in cloud-init metadata).
func (m *Manager) ExchangeBootstrapToken(ctx context.Context, rawToken string) (*BootstrapExchangeResult, error) {
	rawToken = strings.TrimSpace(rawToken)
	if len(rawToken) < 16 {
		return nil, core.ErrNotFound
	}
	inst, err := m.st.System().ConsumeBootstrapToken(ctx, HashToken(rawToken), m.now())
	if err != nil {
		return nil, err
	}
	pool, err := m.st.System().MachinePool(ctx, inst.PoolID)
	if err != nil {
		return nil, err
	}

	var panelURL, grpcAddr, caFP string
	if m.panel != nil {
		panelURL = strings.TrimRight(m.panel.PanelURL(), "/")
		grpcAddr = m.panel.GRPCAddr()
		caFP = m.panel.CAFingerprint()
	}

	switch inst.BootstrapMode {
	case core.BootstrapBerthNode:
		if m.nodes == nil {
			return nil, errors.New("machines: node control not configured")
		}
		worker := pool.Roles.Worker
		joinTok, err := m.nodes.CreateMachineJoinToken(ctx, core.JoinToken{
			Ingress:   false, // elastic cloud nodes are never auto-ingress
			Worker:    &worker,
			Builder:   pool.Roles.Builder,
			Runner:    pool.Roles.Runner,
			Ephemeral: true,
			MachineID: inst.ID,
			Region:    pool.Region,
			CostTier:  pool.CostTier,
			ExpiresAt: m.now().Add(15 * time.Minute),
			CreatedBy: "machines:" + inst.ID,
		})
		if err != nil {
			return nil, fmt.Errorf("create machine join token: %w", err)
		}
		return &BootstrapExchangeResult{
			Mode:          core.BootstrapBerthNode,
			MachineID:     inst.ID,
			MachineName:   inst.Name,
			PanelURL:      panelURL,
			GRPCAddr:      grpcAddr,
			CAFingerprint: caFP,
			JoinToken:     joinTok,
		}, nil

	case core.BootstrapStandaloneRunner:
		runnerTok, runnerHash, err := newSecretToken()
		if err != nil {
			return nil, err
		}
		now := m.now()
		if err := m.st.System().TransitionMachineState(ctx, inst.ID, inst.State, core.MachineReady, store.MachineUpdate{
			RunnerTokenHash: runnerHash,
			ReadyAt:         &now,
			LastActiveAt:    &now,
		}); err != nil {
			return nil, err
		}
		res := &BootstrapExchangeResult{
			Mode:        core.BootstrapStandaloneRunner,
			MachineID:   inst.ID,
			MachineName: inst.Name,
			PanelURL:    panelURL,
			RunnerToken: runnerTok,
			ReusePolicy: inst.ReusePolicy,
		}
		m.mu.Lock()
		hook := m.standaloneBootstrap
		m.mu.Unlock()
		if hook != nil {
			job, err := hook(ctx, inst)
			if err != nil {
				m.log.Warn("standalone bootstrap hook failed", "machine", inst.ID, "err", err)
			} else {
				res.InitialJob = job
			}
		}
		return res, nil

	default:
		return nil, fmt.Errorf("machines: unknown bootstrap mode %q", inst.BootstrapMode)
	}
}

// AuthenticateRunnerMachine validates a standalone runner VM's bearer token.
func (m *Manager) AuthenticateRunnerMachine(ctx context.Context, rawRunnerToken string) (*core.MachineInstance, error) {
	rawRunnerToken = strings.TrimSpace(rawRunnerToken)
	if len(rawRunnerToken) < 16 {
		return nil, core.ErrNotFound
	}
	return m.st.System().MachineByRunnerToken(ctx, HashToken(rawRunnerToken))
}

// renderUserData generates a minimal, secret-free cloud-init script.
// Only the panel HTTPS URL and a short-lived single-use bootstrap_token appear here;
// real join tokens and GitHub JIT configs are fetched once over HTTPS on boot.
// Both modes work on stock Linux cloud images (auto-installing Docker, Tailscale when
// the panel uses a node mesh, and runner prerequisites) as well as pre-baked Golden Images.
func (m *Manager) renderUserData(pool *core.MachinePool, bootstrapToken string) (string, error) {
	panelURL := ""
	if m.panel != nil {
		panelURL = strings.TrimRight(m.panel.PanelURL(), "/")
	}
	if strings.ContainsAny(panelURL, "'\r\n`$\"\\") {
		return "", fmt.Errorf("machines: invalid panel URL characters: %w", core.ErrInvalid)
	}
	if pool.BootstrapMode == core.BootstrapStandaloneRunner {
		return fmt.Sprintf(`#!/bin/sh
set -eu
PANEL_URL='%s'
BOOT_TOKEN='%s'
TMPDIR_BOOT=$(mktemp -d)
chmod 700 "$TMPDIR_BOOT"
cleanup() { rm -rf "$TMPDIR_BOOT"; }
trap cleanup EXIT

if ! command -v jq >/dev/null 2>&1 || ! command -v curl >/dev/null 2>&1 || ! command -v git >/dev/null 2>&1; then
  if command -v apt-get >/dev/null 2>&1; then
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=180 update -qq
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=180 install -y -qq jq curl git ca-certificates >/dev/null
  fi
fi

EXCHANGE_FILE="$TMPDIR_BOOT/exchange.json"
curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 -X POST "$PANEL_URL/api/v1/internal/bootstrap/exchange" \
  -H 'Content-Type: application/json' \
  -d "{\"token\":\"$BOOT_TOKEN\"}" > "$EXCHANGE_FILE"

RUNNER_TOKEN=$(jq -r '.runner_token // empty' "$EXCHANGE_FILE")
REUSE_POLICY=$(jq -r '.reuse_policy // "ephemeral_vm"' "$EXCHANGE_FILE")
JOB_ID=$(jq -r '.initial_job.job_id // empty' "$EXCHANGE_FILE")
JIT_CFG=$(jq -r '.initial_job.encoded_jit_config // empty' "$EXCHANGE_FILE")
CACHE_URL=$(jq -r '.initial_job.cache_url // empty' "$EXCHANGE_FILE")
CACHE_TOK=$(jq -r '.initial_job.cache_token // empty' "$EXCHANGE_FILE")
TIMEOUT_SEC=$(jq -r '.initial_job.timeout_seconds // 3600' "$EXCHANGE_FILE")
rm -f "$EXCHANGE_FILE"

if ! command -v docker >/dev/null 2>&1; then
  if command -v apt-get >/dev/null 2>&1; then
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=180 check >/dev/null 2>&1 || true
  fi
  curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 https://get.docker.com -o "$TMPDIR_BOOT/get-docker.sh"
  sh "$TMPDIR_BOOT/get-docker.sh"
fi
if command -v systemctl >/dev/null 2>&1; then
  systemctl enable --now docker || true
fi
if ! id runner >/dev/null 2>&1; then
  useradd -m -s /bin/sh runner 2>/dev/null || adduser -D -s /bin/sh runner 2>/dev/null || true
fi
if getent group docker >/dev/null 2>&1; then
  usermod -aG docker runner 2>/dev/null || true
fi

RUNNER_DIR="/opt/actions-runner"
if [ ! -x "$RUNNER_DIR/run.sh" ]; then
  mkdir -p "$RUNNER_DIR"
  ARCH=$(uname -m)
  [ "$ARCH" = "aarch64" ] && RARCH="arm64" || RARCH="x64"
  curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 "https://github.com/actions/runner/releases/download/v2.323.0/actions-runner-linux-${RARCH}-2.323.0.tar.gz" | tar -xz -C "$RUNNER_DIR"
  if [ -x "$RUNNER_DIR/bin/installdependencies.sh" ]; then
    "$RUNNER_DIR/bin/installdependencies.sh" >/dev/null 2>&1 || true
  fi
fi

run_one_job() {
  jid="$1"; jit="$2"; curl_url="$3"; ctok="$4"; tsec="${5:-3600}"
  rm -rf "$RUNNER_DIR/_work" && mkdir -p "$RUNNER_DIR/_work"
  chown -R runner:runner "$RUNNER_DIR" 2>/dev/null || true
  STATUS="completed"
  unset ACTIONS_CACHE_URL ACTIONS_RUNTIME_TOKEN
  if [ -n "$curl_url" ]; then
    export ACTIONS_CACHE_URL="$curl_url"
    export ACTIONS_RUNTIME_TOKEN="$ctok"
  fi
  if command -v timeout >/dev/null 2>&1; then
    if ! su -s /bin/sh runner -c 'cd "$1" && exec timeout "$2" ./run.sh --jitconfig "$3"' -- "$RUNNER_DIR" "$tsec" "$jit"; then
      STATUS="failed"
    fi
  else
    if ! su -s /bin/sh runner -c 'cd "$1" && exec ./run.sh --jitconfig "$2"' -- "$RUNNER_DIR" "$jit"; then
      STATUS="failed"
    fi
  fi
  unset ACTIONS_CACHE_URL ACTIONS_RUNTIME_TOKEN
  # Clean all workspace files, containers, and volumes between jobs (same_org_hourly hygiene).
  rm -rf "$RUNNER_DIR/_work"
  if command -v docker >/dev/null 2>&1; then
    docker ps -aq | xargs -r docker rm -f >/dev/null 2>&1 || true
    docker volume prune -f >/dev/null 2>&1 || true
  fi
  curl -fsSL --retry 3 --retry-delay 2 -X POST "$PANEL_URL/api/v1/internal/runner/complete" \
    -H "Authorization: Bearer $RUNNER_TOKEN" \
    -H 'Content-Type: application/json' \
    -d "{\"job_id\":\"$jid\",\"status\":\"$STATUS\"}" >/dev/null || true
}

if [ -n "$JOB_ID" ] && [ -n "$JIT_CFG" ]; then
  run_one_job "$JOB_ID" "$JIT_CFG" "$CACHE_URL" "$CACHE_TOK" "$TIMEOUT_SEC"
fi

if [ "$REUSE_POLICY" = "same_org_hourly" ]; then
  while true; do
    CLAIM_FILE="$TMPDIR_BOOT/claim.json"
    if ! curl -fsSL -X POST "$PANEL_URL/api/v1/internal/runner/claim" \
      -H "Authorization: Bearer $RUNNER_TOKEN" > "$CLAIM_FILE"; then
      rm -f "$CLAIM_FILE"
      sleep 5
      continue
    fi
    ACTION=$(jq -r '.action // "wait"' "$CLAIM_FILE")
    if [ "$ACTION" = "shutdown" ]; then
      rm -f "$CLAIM_FILE"
      break
    fi
    if [ "$ACTION" = "run" ]; then
      JID=$(jq -r '.job.job_id' "$CLAIM_FILE")
      JIT=$(jq -r '.job.encoded_jit_config' "$CLAIM_FILE")
      CURL_U=$(jq -r '.job.cache_url // empty' "$CLAIM_FILE")
      CTOK=$(jq -r '.job.cache_token // empty' "$CLAIM_FILE")
      TSEC=$(jq -r '.job.timeout_seconds // 3600' "$CLAIM_FILE")
      rm -f "$CLAIM_FILE"
      run_one_job "$JID" "$JIT" "$CURL_U" "$CTOK" "$TSEC"
      continue
    fi
    rm -f "$CLAIM_FILE"
    sleep 5
  done
fi
poweroff || true
`, panelURL, bootstrapToken), nil
	}

	// berth_node bootstrap: exchange bootstrap_token for one-time BERTH_JOIN_TOKEN, ensure Docker
	// (and Tailscale when the panel uses a node mesh) are installed, then run /install.sh.
	return fmt.Sprintf(`#!/bin/sh
set -eu
PANEL_URL='%s'
BOOT_TOKEN='%s'
TMPDIR_BOOT=$(mktemp -d)
chmod 700 "$TMPDIR_BOOT"
cleanup() { rm -rf "$TMPDIR_BOOT"; }
trap cleanup EXIT

if ! command -v jq >/dev/null 2>&1 || ! command -v curl >/dev/null 2>&1; then
  if command -v apt-get >/dev/null 2>&1; then
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=180 update -qq
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=180 install -y -qq jq curl ca-certificates >/dev/null
  fi
fi

EXCHANGE_FILE="$TMPDIR_BOOT/exchange.json"
curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 -X POST "$PANEL_URL/api/v1/internal/bootstrap/exchange" \
  -H 'Content-Type: application/json' \
  -d "{\"token\":\"$BOOT_TOKEN\"}" > "$EXCHANGE_FILE"

JOIN_TOKEN=$(jq -r '.join_token' "$EXCHANGE_FILE")
GRPC_ADDR=$(jq -r '.grpc_addr' "$EXCHANGE_FILE")
CA_FP=$(jq -r '.ca_fingerprint' "$EXCHANGE_FILE")
MACHINE_NAME=$(jq -r '.machine_name // empty' "$EXCHANGE_FILE")
rm -f "$EXCHANGE_FILE"

INSTALL_SH="$TMPDIR_BOOT/install.sh"
curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 "$PANEL_URL/install.sh" -o "$INSTALL_SH"

if ! command -v docker >/dev/null 2>&1; then
  if command -v apt-get >/dev/null 2>&1; then
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=180 check >/dev/null 2>&1 || true
  fi
  curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 https://get.docker.com -o "$TMPDIR_BOOT/get-docker.sh"
  sh "$TMPDIR_BOOT/get-docker.sh"
fi
systemctl enable --now docker
i=0
while [ "$i" -lt 30 ]; do
  if docker info >/dev/null 2>&1; then break; fi
  sleep 1
  i=$((i + 1))
done

if grep -q "^MESH='1'" "$INSTALL_SH" && ! command -v tailscale >/dev/null 2>&1; then
  curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 https://tailscale.com/install.sh -o "$TMPDIR_BOOT/install-tailscale.sh"
  sh "$TMPDIR_BOOT/install-tailscale.sh"
  systemctl enable --now tailscaled || true
fi

export BERTH_JOIN_TOKEN="$JOIN_TOKEN"
if [ -n "$MACHINE_NAME" ]; then
  sh "$INSTALL_SH" --panel "$GRPC_ADDR" --ca-sha256 "$CA_FP" --hostname "$MACHINE_NAME" --yes
else
  sh "$INSTALL_SH" --panel "$GRPC_ADDR" --ca-sha256 "$CA_FP" --yes
fi
`, panelURL, bootstrapToken), nil
}
