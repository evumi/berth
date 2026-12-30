package machines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// panelEndpointsLister is optionally implemented by PanelEndpoints (agentsrv.Server)
// to expose configured private/VPC panel gRPC endpoints (e.g. 10.77.0.3:7001).
type panelEndpointsLister interface {
	AgentEndpoints(ctx context.Context) ([]string, error)
}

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
	GRPCAddrs     []string              `json:"grpc_addrs,omitempty"` // ordered candidates (pool override, private VPC endpoints, public)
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
	var grpcAddrs []string
	seenAddr := map[string]bool{}
	addAddr := func(addr string) {
		addr = strings.TrimSpace(addr)
		if !validGRPCAddr(addr) || seenAddr[addr] {
			return
		}
		seenAddr[addr] = true
		grpcAddrs = append(grpcAddrs, addr)
	}
	if strings.TrimSpace(pool.ProviderConfigJSON) != "" {
		var pcfg map[string]any
		if json.Unmarshal([]byte(pool.ProviderConfigJSON), &pcfg) == nil {
			if override, ok := pcfg["grpc_addr"].(string); ok {
				addAddr(override)
			}
		}
	}
	if m.panel != nil {
		panelURL = strings.TrimRight(m.panel.PanelURL(), "/")
		caFP = m.panel.CAFingerprint()
		if ep, ok := m.panel.(panelEndpointsLister); ok {
			if eps, eerr := ep.AgentEndpoints(ctx); eerr == nil {
				for _, a := range eps {
					addAddr(a)
				}
			}
		}
		addAddr(m.panel.GRPCAddr())
		grpcAddr = m.panel.GRPCAddr()
	}
	if len(grpcAddrs) > 0 {
		grpcAddr = grpcAddrs[0]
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
			GRPCAddrs:     grpcAddrs,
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
func (m *Manager) renderUserData(pool *core.MachinePool, providerKind core.CloudProviderKind, bootstrapToken string) (string, error) {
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

RUNNER_DIR="/opt/actions-runner"
RUNNER_DL_PID=""
if [ ! -x "$RUNNER_DIR/run.sh" ]; then
  mkdir -p "$RUNNER_DIR"
  (
    ARCH=$(uname -m)
    [ "$ARCH" = "aarch64" ] && RARCH="arm64" || RARCH="x64"
    RVER=$(curl -fsSL --max-time 10 https://api.github.com/repos/actions/runner/releases/latest 2>/dev/null | jq -r '.tag_name // empty' | sed 's/^v//' || true)
    [ -n "$RVER" ] || RVER="2.338.2"
    curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 "https://github.com/actions/runner/releases/download/v${RVER}/actions-runner-linux-${RARCH}-${RVER}.tar.gz" | tar -xz -C "$RUNNER_DIR"
  ) &
  RUNNER_DL_PID=$!
fi

if ! command -v docker >/dev/null 2>&1; then
  if command -v apt-get >/dev/null 2>&1; then
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=180 check >/dev/null 2>&1 || true
  fi
  # Not the distribution's docker.io package: jobs need the buildx and compose plugins.
  curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 https://get.docker.com -o "$TMPDIR_BOOT/get-docker.sh"
  sh "$TMPDIR_BOOT/get-docker.sh"
fi
if command -v systemctl >/dev/null 2>&1; then
  systemctl enable --now docker || true
fi
i=0
while [ "$i" -lt 30 ]; do
  if docker info >/dev/null 2>&1; then break; fi
  sleep 1
  i=$((i + 1))
done
if ! id runner >/dev/null 2>&1; then
  RUNNER_SHELL="/bin/sh"
  [ -x /bin/bash ] && RUNNER_SHELL="/bin/bash"
  useradd -m -s "$RUNNER_SHELL" runner 2>/dev/null || adduser -D -s "$RUNNER_SHELL" runner 2>/dev/null || true
fi
if getent group docker >/dev/null 2>&1; then
  usermod -aG docker runner 2>/dev/null || true
fi

if [ -n "$RUNNER_DL_PID" ]; then
  wait "$RUNNER_DL_PID"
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
  export BERTH_RUNNER_DIR="$RUNNER_DIR"
  export BERTH_RUNNER_TIMEOUT="$tsec"
  export BERTH_RUNNER_JIT="$jit"
  if command -v timeout >/dev/null 2>&1; then
    if ! su -s /bin/sh runner -c '[ "$HOME" = "/root" ] && export HOME=/home/runner; cd "$BERTH_RUNNER_DIR" && exec timeout "$BERTH_RUNNER_TIMEOUT" ./run.sh --jitconfig "$BERTH_RUNNER_JIT"'; then
      STATUS="failed"
    fi
  else
    if ! su -s /bin/sh runner -c '[ "$HOME" = "/root" ] && export HOME=/home/runner; cd "$BERTH_RUNNER_DIR" && exec ./run.sh --jitconfig "$BERTH_RUNNER_JIT"'; then
      STATUS="failed"
    fi
  fi
  unset BERTH_RUNNER_DIR BERTH_RUNNER_TIMEOUT BERTH_RUNNER_JIT ACTIONS_CACHE_URL ACTIONS_RUNTIME_TOKEN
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

	// Only probe Vultr's instance metadata endpoint on Vultr VMs (saves 1-2s timeout on AWS/GCP/Hetzner/etc.).
	vultrVPCBlock := ""
	if providerKind == core.CloudProviderVultr {
		vultrVPCBlock = `
# If running on Vultr with a private VPC NIC attached in metadata that cloud-init has not
# configured yet, bring it up with MTU 1450 so private panel_endpoints are reachable.
if [ -n "$GRPC_ADDRS" ] && command -v ip >/dev/null 2>&1; then
  META_JSON="$TMPDIR_BOOT/vultr-meta.json"
  if curl -fsS --connect-timeout 1 --max-time 2 http://169.254.169.254/v1.json -o "$META_JSON" 2>/dev/null; then
    jq -r '.interfaces[]? | select((.["network-type"] // .["interface-type"] // "") == "private" and (.ipv4.address // "") != "") | "\(.mac) \(.ipv4.address) \(.ipv4.netmask // "255.255.255.0")"' "$META_JSON" 2>/dev/null | \
    while read -r pmac pip pmask; do
      [ -n "$pmac" ] && [ -n "$pip" ] || continue
      if ip -4 addr show | grep -Fq "inet $pip/"; then continue; fi
      piface=$(ip -o link show | awk -v mac="$(echo "$pmac" | tr 'A-Z' 'a-z')" 'tolower($0) ~ mac { gsub(":", "", $2); sub(/@.*/, "", $2); print $2; exit }')
      [ -n "$piface" ] || continue
      prefix=$(python3 -c 'import ipaddress,sys; print(ipaddress.IPv4Network("0.0.0.0/"+sys.argv[1]).prefixlen)' "$pmask" 2>/dev/null || echo 24)
      if command -v netplan >/dev/null 2>&1 && [ -d /etc/netplan ]; then
        cat > "/etc/netplan/99-berth-vpc-${piface}.yaml" <<VPCEOF
network:
  version: 2
  ethernets:
    ${piface}:
      match:
        macaddress: "${pmac}"
      set-name: ${piface}
      addresses:
        - ${pip}/${prefix}
      mtu: 1450
VPCEOF
        chmod 600 "/etc/netplan/99-berth-vpc-${piface}.yaml"
        netplan apply 2>/dev/null || true
      fi
      if ! ip -4 addr show dev "$piface" | grep -Fq "inet $pip/"; then
        ip link set dev "$piface" mtu 1450 up 2>/dev/null || true
        ip addr replace "${pip}/${prefix}" dev "$piface" 2>/dev/null || true
      fi
      sleep 1
    done
    rm -f "$META_JSON"
  fi
fi
`
	}

	// berth_node bootstrap: exchange bootstrap_token for one-time BERTH_JOIN_TOKEN, ensure Docker
	// (and Tailscale when the panel uses a node mesh) are installed, then run /install.sh.
	return fmt.Sprintf(`#!/bin/sh
set -eu
PANEL_URL='%s'
BOOT_TOKEN='%s'
TS_VERSION='%s'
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

INSTALL_SH="$TMPDIR_BOOT/install.sh"
curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 "$PANEL_URL/install.sh" -o "$INSTALL_SH" &
INSTALL_DL_PID=$!

DOCKER_DL_PID=""
if ! command -v docker >/dev/null 2>&1; then
  curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 https://get.docker.com -o "$TMPDIR_BOOT/get-docker.sh" &
  DOCKER_DL_PID=$!
fi

EXCHANGE_FILE="$TMPDIR_BOOT/exchange.json"
curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 -X POST "$PANEL_URL/api/v1/internal/bootstrap/exchange" \
  -H 'Content-Type: application/json' \
  -d "{\"token\":\"$BOOT_TOKEN\"}" > "$EXCHANGE_FILE"

JOIN_TOKEN=$(jq -r '.join_token' "$EXCHANGE_FILE")
GRPC_ADDR=$(jq -r '.grpc_addr' "$EXCHANGE_FILE")
GRPC_ADDRS=$(jq -r '(.grpc_addrs // [.grpc_addr]) | map(select(. != null and . != "")) | join(" ")' "$EXCHANGE_FILE")
CA_FP=$(jq -r '.ca_fingerprint' "$EXCHANGE_FILE")
MACHINE_NAME=$(jq -r '.machine_name // empty' "$EXCHANGE_FILE")
rm -f "$EXCHANGE_FILE"

wait "$INSTALL_DL_PID"
NEED_MESH=0
TS_DL_PID=""
if grep -q "^MESH='1'" "$INSTALL_SH" && ! command -v tailscale >/dev/null 2>&1; then
  NEED_MESH=1
  curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 https://tailscale.com/install.sh -o "$TMPDIR_BOOT/install-tailscale.sh" &
  TS_DL_PID=$!
fi
%s
# Pick the first gRPC endpoint whose TLS listener responds (prefers private VPC endpoints).
PICKED_GRPC="$GRPC_ADDR"
for cand in $GRPC_ADDRS; do
  if command -v python3 >/dev/null 2>&1; then
    chost="${cand%%:*}"; chost="${chost#[}"; chost="${chost%%]}"
    cport="${cand##*:}"
    if python3 -c 'import socket,ssl,sys; c=ssl.create_default_context(); c.check_hostname=False; c.verify_mode=ssl.CERT_NONE; s=socket.create_connection((sys.argv[1],int(sys.argv[2])),3); w=c.wrap_socket(s,server_hostname=sys.argv[1]); w.close()' "$chost" "$cport" 2>/dev/null; then
      PICKED_GRPC="$cand"
      break
    fi
  elif command -v openssl >/dev/null 2>&1 && command -v timeout >/dev/null 2>&1; then
    if timeout 4 openssl s_client -connect "$cand" </dev/null >/dev/null 2>&1; then
      PICKED_GRPC="$cand"
      break
    fi
  fi
done

# Auto-detect private VPC --backend-ip when connecting to a private panel endpoint.
BACKEND_IP=""
GRPC_HOST="${PICKED_GRPC%%:*}"
GRPC_HOST="${GRPC_HOST#[}"; GRPC_HOST="${GRPC_HOST%%]}"
if command -v ip >/dev/null 2>&1 && [ -n "$GRPC_HOST" ]; then
  SRC_IP=$(ip -4 route get "$GRPC_HOST" 2>/dev/null | sed -n 's/.*src \([0-9.]*\).*/\1/p' | head -n 1 || true)
  case "$SRC_IP" in
    10.*|192.168.*|172.1[6-9].*|172.2[0-9].*|172.3[0-1].*|100.6[4-9].*|100.[7-9][0-9].*|100.1[0-1][0-9].*|100.12[0-7].*)
      BACKEND_IP="$SRC_IP"
      ;;
  esac
fi

# Consolidate Docker + Tailscale + base packages into one apt-get update/install pass on Debian/Ubuntu.
if command -v apt-get >/dev/null 2>&1 && [ -r /etc/os-release ]; then
  APT_PKGS=""
  OS_ID=$(. /etc/os-release && echo "${ID:-}")
  OS_CODENAME=$(. /etc/os-release && echo "${VERSION_CODENAME:-}")
  if [ "$OS_ID" = "ubuntu" ] || [ "$OS_ID" = "debian" ]; then
    if [ -n "$OS_CODENAME" ]; then
      KEY_PIDS=""
      mkdir -p /etc/apt/keyrings
      if ! command -v docker >/dev/null 2>&1; then
        (
          curl -fsSL "https://download.docker.com/linux/${OS_ID}/gpg" -o /etc/apt/keyrings/docker.asc &&
          chmod a+r /etc/apt/keyrings/docker.asc &&
          echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/${OS_ID} ${OS_CODENAME} stable" > /etc/apt/sources.list.d/docker.list
        ) &
        KEY_PIDS="$KEY_PIDS $!"
        APT_PKGS="$APT_PKGS docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin"
      fi
      if [ "$NEED_MESH" -eq 1 ]; then
        # The path the downloaded .list names in signed-by: apt rejects the repository otherwise.
        mkdir -p /usr/share/keyrings
        (
          curl -fsSL "https://pkgs.tailscale.com/stable/${OS_ID}/${OS_CODENAME}.noarmor.gpg" -o /usr/share/keyrings/tailscale-archive-keyring.gpg &&
          curl -fsSL "https://pkgs.tailscale.com/stable/${OS_ID}/${OS_CODENAME}.tailscale-keyring.list" -o /etc/apt/sources.list.d/tailscale.list
        ) &
        KEY_PIDS="$KEY_PIDS $!"
        APT_PKGS="$APT_PKGS tailscale=$TS_VERSION"
      fi
      KEYS_OK=1
      for pid in $KEY_PIDS; do
        if ! wait "$pid"; then KEYS_OK=0; fi
      done
      if [ "$KEYS_OK" -eq 1 ] && [ -n "$APT_PKGS" ]; then
        DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=180 update -qq &&
        DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=180 install -y -qq $APT_PKGS >/dev/null || true
      fi
    fi
  fi
fi

if ! command -v docker >/dev/null 2>&1; then
  if command -v apt-get >/dev/null 2>&1; then
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=180 check >/dev/null 2>&1 || true
  fi
  if [ -n "$DOCKER_DL_PID" ]; then
    wait "$DOCKER_DL_PID"
  else
    curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 https://get.docker.com -o "$TMPDIR_BOOT/get-docker.sh"
  fi
  sh "$TMPDIR_BOOT/get-docker.sh"
fi
systemctl enable --now docker
i=0
while [ "$i" -lt 30 ]; do
  if docker info >/dev/null 2>&1; then break; fi
  sleep 1
  i=$((i + 1))
done

if [ "$NEED_MESH" -eq 1 ] && ! command -v tailscale >/dev/null 2>&1; then
  if [ -n "$TS_DL_PID" ]; then
    wait "$TS_DL_PID"
  else
    curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 https://tailscale.com/install.sh -o "$TMPDIR_BOOT/install-tailscale.sh"
  fi
  TAILSCALE_VERSION="$TS_VERSION" sh "$TMPDIR_BOOT/install-tailscale.sh"
fi
# A plain apt upgrade must not move this node to a Tailscale line the others cannot talk to.
if [ "$NEED_MESH" -eq 1 ] && command -v apt-mark >/dev/null 2>&1; then
  apt-mark hold tailscale >/dev/null 2>&1 || true
fi
if [ "$NEED_MESH" -eq 1 ] && command -v systemctl >/dev/null 2>&1; then
  systemctl enable --now tailscaled || true
fi

set -- --panel "$PICKED_GRPC" --ca-sha256 "$CA_FP" --yes
if [ -n "$MACHINE_NAME" ]; then
  set -- "$@" --hostname "$MACHINE_NAME"
fi
if [ -n "$BACKEND_IP" ]; then
  set -- "$@" --backend-ip "$BACKEND_IP"
fi
export BERTH_JOIN_TOKEN="$JOIN_TOKEN"
sh "$INSTALL_SH" "$@"
`, panelURL, bootstrapToken, core.TailscaleVersion, vultrVPCBlock), nil
}

func validGRPCAddr(s string) bool {
	if s == "" || strings.HasPrefix(s, "-") || !strings.Contains(s, ":") {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == ':' || r == '-' || r == '[' || r == ']') {
			return false
		}
	}
	return true
}
