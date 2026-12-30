#!/usr/bin/env bash
# Prepare a Golden Image (GCP Image / Vultr Snapshot / AWS AMI / Hetzner Snapshot / OCI Custom Image)
# for Berth elastic nodes (bootstrap_mode: "berth_node").
#
# Pre-installs Docker CE, Buildx, gVisor (runsc), Tailscale, and baseline CLI tools so
# cloud-init only needs to exchange the 3-minute bootstrap_token and enroll berth-agent (~20-30s).
#
# Supported OS: Ubuntu 24.04 LTS / Debian 12 (amd64 or arm64). Run as root before snapshotting.

set -euo pipefail

if [[ "${EUID}" -ne 0 ]]; then
  echo "error: run as root" >&2
  exit 1
fi

export DEBIAN_FRONTEND=noninteractive
ARCH="$(dpkg --print-architecture)"
echo "==> Preparing Berth elastic node golden image (arch=${ARCH})"

apt-get update -y
apt-get install -y --no-install-recommends \
  ca-certificates \
  curl \
  gnupg \
  iptables \
  jq \
  lsb-release \
  tar \
  uidmap \
  xz-utils

# 1. Install Docker CE + Buildx + Compose plugin
install -m 0755 -d /etc/apt/keyrings
. /etc/os-release
DOCKER_DISTRO="${ID}"
curl -fsSL "https://download.docker.com/linux/${DOCKER_DISTRO}/gpg" | gpg --batch --yes --dearmor -o /etc/apt/keyrings/docker.gpg
chmod a+r /etc/apt/keyrings/docker.gpg
echo "deb [arch=${ARCH} signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/${DOCKER_DISTRO} ${VERSION_CODENAME} stable" \
  > /etc/apt/sources.list.d/docker.list
apt-get update -y
apt-get install -y --no-install-recommends \
  docker-ce \
  docker-ce-cli \
  containerd.io \
  docker-buildx-plugin \
  docker-compose-plugin

# 2. Install gVisor (runsc) for Hard Rule 6 user-container & sandbox runner isolation
curl -fsSL https://gvisor.dev/archive.key | gpg --batch --yes --dearmor -o /etc/apt/keyrings/gvisor.gpg
chmod a+r /etc/apt/keyrings/gvisor.gpg
echo "deb [arch=${ARCH} signed-by=/etc/apt/keyrings/gvisor.gpg] https://storage.googleapis.com/gvisor/releases release main" \
  > /etc/apt/sources.list.d/gvisor.list
apt-get update -y
apt-get install -y --no-install-recommends runsc

mkdir -p /etc/docker
cat >/etc/docker/daemon.json <<'EOF'
{
  "runtimes": {
    "runsc": {
      "path": "/usr/bin/runsc"
    }
  },
  "log-driver": "json-file",
  "log-opts": {
    "max-size": "20m",
    "max-file": "3"
  }
}
EOF
systemctl enable docker
systemctl restart docker
runsc --version

# 3. Install Tailscale (used by berth-agent to join the Headscale node mesh). Pinned and held:
# with a Headscale before 0.29.8, a node on 1.106 or later cannot reach nodes on older versions.
# Keep the default equal to core.TailscaleVersion (internal/core/tailscale.go; a test checks it).
TAILSCALE_VERSION="${TAILSCALE_VERSION:-1.104.7}"
curl -fsSL "https://pkgs.tailscale.com/stable/${ID}/${VERSION_CODENAME}.noarmor.gpg" -o /usr/share/keyrings/tailscale-archive-keyring.gpg 2>/dev/null \
  || curl -fsSL https://pkgs.tailscale.com/stable/ubuntu/noble.noarmor.gpg -o /usr/share/keyrings/tailscale-archive-keyring.gpg
curl -fsSL "https://pkgs.tailscale.com/stable/${ID}/${VERSION_CODENAME}.tailscale-keyring.list" -o /etc/apt/sources.list.d/tailscale.list 2>/dev/null \
  || echo "deb [signed-by=/usr/share/keyrings/tailscale-archive-keyring.gpg] https://pkgs.tailscale.com/stable/ubuntu noble main" > /etc/apt/sources.list.d/tailscale.list
apt-get update -y
# The builder may already hold another version, newer or older.
apt-get install -y --no-install-recommends --allow-downgrades --allow-change-held-packages "tailscale=${TAILSCALE_VERSION}"
apt-mark hold tailscale
systemctl enable tailscaled

# 4. Pre-pull the default ephemeral runner base image (optional; set SKIP_PREPULL=1 to skip)
if [[ "${SKIP_PREPULL:-0}" != "1" ]]; then
  docker pull "${BERTH_RUNNER_IMAGE:-ghcr.io/actions/actions-runner:latest}" || true
fi

# 5. Generalize image for clean multi-cloud snapshotting
echo "==> Cleaning transient state for snapshot"
apt-get clean
rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*
rm -rf /var/lib/tailscale/* /etc/ssh/ssh_host_*
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id
if command -v cloud-init >/dev/null 2>&1; then
  cloud-init clean --logs --seed
fi

echo "==> Done! Shut down this VM and capture it as a Golden Image / Snapshot / AMI."
