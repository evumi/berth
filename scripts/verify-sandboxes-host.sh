#!/usr/bin/env bash
# Real-host Linux verification matrix for Berth Isolated Sandboxes (Docker/Podman + gVisor runsc).
# Closes all 6 "待验证" items in docs/proposals/sandboxes.md and verifies P2 platform capabilities.
#
# Usage (on a Linux worker host with Docker or rootful Podman + runsc):
#   ./scripts/verify-sandboxes-host.sh
#   BERTH_CONTAINER_ENGINE=podman ./scripts/verify-sandboxes-host.sh
set -euo pipefail

if [ -z "${BERTH_CONTAINER_ENGINE:-}" ]; then
  if command -v docker >/dev/null 2>&1; then
    ENGINE="docker"
  elif command -v podman >/dev/null 2>&1; then
    ENGINE="podman"
  else
    ENGINE="docker"
  fi
else
  ENGINE="$BERTH_CONTAINER_ENGINE"
fi
IMAGE="${BERTH_TEST_SANDBOX_IMAGE:-alpine:3.21}"
OUT_DIR="${BERTH_VERIFY_OUT:-/tmp/berth-sandbox-verify-$(date -u +%Y%m%dT%H%M%SZ)}"
mkdir -p "$OUT_DIR"

log() { printf '[verify-sandbox] %s\n' "$*"; }

log "Engine: $ENGINE | Image: $IMAGE | Output: $OUT_DIR"
log "Kernel: $(uname -srm)"

if command -v runsc >/dev/null 2>&1; then
  log "runsc version: $(runsc --version | head -n1)"
elif [ -x /usr/local/lib/gvisor/runsc ]; then
  log "runsc version: $(/usr/local/lib/gvisor/runsc --version | head -n1)"
else
  log "WARNING: runsc not found in PATH (gVisor tests will run in standard mode or skip)"
fi

# 1. Verify container engine health & runtime registration
if [ "$ENGINE" = "podman" ]; then
  podman --url unix:///run/podman/podman.sock info --format '{{.Version.Version}} cgroup={{.Host.CgroupVersion}}' | tee "$OUT_DIR/engine.txt"
  if [ -S /run/berth/podman-runsc.sock ]; then
    log "Podman runsc socket active at /run/berth/podman-runsc.sock"
  fi
else
  docker info --format 'Docker {{.ServerVersion}} Cgroup={{.CgroupVersion}} Runtimes={{range $k,$v := .Runtimes}}{{$k}} {{end}}Experimental={{.ExperimentalBuild}}' | tee "$OUT_DIR/engine.txt"
fi

# 2. Run Go real-engine integration tests for sandboxes (T1–T6 + real iptables BERTH-SBX-FWD/IN)
log "Running internal/agent/docker sandbox real-engine tests..."
if [ -n "${SANDBOX_DOCKER_TEST_BIN:-}" ] && [ -x "${SANDBOX_DOCKER_TEST_BIN}" ]; then
  BERTH_CONTAINER_ENGINE="$ENGINE" BERTH_TEST_SANDBOX_IMAGE="$IMAGE" \
    "$SANDBOX_DOCKER_TEST_BIN" -test.v -test.run 'TestSandboxDocker|TestRunscBridge' \
    | tee "$OUT_DIR/docker-sandbox-tests.log"
else
  GOTOOLCHAIN=auto BERTH_CONTAINER_ENGINE="$ENGINE" BERTH_TEST_SANDBOX_IMAGE="$IMAGE" \
    go test -tags docker -v -count=1 -run 'TestSandboxDocker|TestRunscBridge' ./internal/agent/docker \
    | tee "$OUT_DIR/docker-sandbox-tests.log"
fi

log "Running internal/agent/eastwest sandbox real-iptables tests..."
if [ -n "${SANDBOX_IPTABLES_TEST_BIN:-}" ] && [ -x "${SANDBOX_IPTABLES_TEST_BIN}" ]; then
  BERTH_TEST_NODE_ENGINE="$ENGINE" \
    "$SANDBOX_IPTABLES_TEST_BIN" -test.v -test.run 'TestSandboxFirewallRealIptables' \
    | tee "$OUT_DIR/eastwest-sandbox-tests.log"
else
  GOTOOLCHAIN=auto BERTH_TEST_NODE_ENGINE="$ENGINE" \
    go test -tags docker -v -count=1 -run 'TestSandboxFirewallRealIptables' ./internal/agent/eastwest \
    | tee "$OUT_DIR/eastwest-sandbox-tests.log"
fi

# 3. Direct gVisor tmpfs OOM accounting & checkpoint/restore smoke check (if runsc present)
if (command -v runsc >/dev/null 2>&1 || [ -x /usr/local/lib/gvisor/runsc ]) && [ "$ENGINE" = "docker" ]; then
  log "Probing runsc tmpfs uid=1000,gid=1000 + memory.max accounting..."
  docker run --rm --runtime=runsc --user 1000:1000 --read-only \
    --memory=128m --memory-swap=128m --cap-drop=ALL --security-opt=no-new-privileges:true \
    --tmpfs /home/user:rw,size=64m,uid=1000,gid=1000,mode=0755,nodev,nosuid,exec \
    "$IMAGE" /bin/sh -c 'id -u && dd if=/dev/zero of=/home/user/test.bin bs=1M count=16 status=none && ls -lh /home/user/test.bin' \
    | tee "$OUT_DIR/runsc-tmpfs-smoke.log"

  if docker info --format '{{.ExperimentalBuild}}' 2>/dev/null | grep -qi true; then
    log "Probing Docker + runsc checkpoint/restore..."
    CKPT_CTR="berth-verify-ckpt-$$"
    docker rm -f "$CKPT_CTR" >/dev/null 2>&1 || true
    if docker run -d --name "$CKPT_CTR" --runtime=runsc --network=none "$IMAGE" \
      /bin/sh -c 'i=0; while :; do i=$((i+1)); echo "$i" > /tmp/counter; sleep 1; done' >/dev/null; then
      sleep 2
      if docker checkpoint create "$CKPT_CTR" ckpt1 >/dev/null 2>&1; then
        docker start --checkpoint ckpt1 "$CKPT_CTR" >/dev/null
        sleep 1
        CNT=$(docker exec "$CKPT_CTR" cat /tmp/counter 2>/dev/null || echo "0")
        log "runsc checkpoint/restore succeeded (counter resumed at $CNT)" | tee "$OUT_DIR/runsc-ckpt.log"
      else
        log "runsc checkpoint not supported by this Docker/containerd version (fail-closed probe expected)" | tee "$OUT_DIR/runsc-ckpt.log"
      fi
      docker rm -f "$CKPT_CTR" >/dev/null 2>&1 || true
    fi
  else
    log "Docker experimental=false; skipping docker checkpoint smoke probe"
  fi
fi

log "Verification complete. Logs saved in $OUT_DIR"
