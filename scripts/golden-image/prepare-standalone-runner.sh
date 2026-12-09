#!/usr/bin/env bash
# Prepare a Golden Image (GCP Image / Vultr Snapshot / AWS AMI / Hetzner Snapshot / OCI Custom Image)
# for isolated GitHub Actions Runner VMs (bootstrap_mode: "standalone_runner").
#
# Standalone runner VMs NEVER install berth-agent and NEVER join the production Headscale mesh.
# Pre-installing Docker CE, Compose, Buildx, and the GitHub Actions Runner binary under
# /opt/actions-runner cuts VM cold-start time to ~20-30s.
#
# Supported OS: Ubuntu 24.04 LTS / Debian 12 (amd64 or arm64). Run as root before snapshotting.

set -euo pipefail

if [[ "${EUID}" -ne 0 ]]; then
  echo "error: run as root" >&2
  exit 1
fi

export DEBIAN_FRONTEND=noninteractive
RUNNER_VERSION="${RUNNER_VERSION:-2.323.0}"
DEB_ARCH="$(dpkg --print-architecture)"
case "${DEB_ARCH}" in
  amd64) RUNNER_ARCH="x64" ;;
  arm64) RUNNER_ARCH="arm64" ;;
  *) echo "unsupported arch: ${DEB_ARCH}" >&2; exit 1 ;;
esac

echo "==> Preparing Berth standalone GitHub Runner golden image (arch=${DEB_ARCH}, runner=${RUNNER_VERSION})"

apt-get update -y
apt-get install -y --no-install-recommends \
  build-essential \
  ca-certificates \
  curl \
  git \
  git-lfs \
  gnupg \
  jq \
  libicu-dev \
  lsb-release \
  tar \
  unzip \
  xz-utils \
  zip \
  zstd

# 1. Install Docker CE + Compose + Buildx (native Docker for Testcontainers/Compose CI)
install -m 0755 -d /etc/apt/keyrings
. /etc/os-release
curl -fsSL "https://download.docker.com/linux/${ID}/gpg" | gpg --batch --yes --dearmor -o /etc/apt/keyrings/docker.gpg
chmod a+r /etc/apt/keyrings/docker.gpg
echo "deb [arch=${DEB_ARCH} signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/${ID} ${VERSION_CODENAME} stable" \
  > /etc/apt/sources.list.d/docker.list
apt-get update -y
apt-get install -y --no-install-recommends \
  docker-ce \
  docker-ce-cli \
  containerd.io \
  docker-buildx-plugin \
  docker-compose-plugin

mkdir -p /etc/docker
cat >/etc/docker/daemon.json <<'EOF'
{
  "log-driver": "json-file",
  "log-opts": {
    "max-size": "20m",
    "max-file": "3"
  }
}
EOF
systemctl enable docker
systemctl restart docker

# 2. Create dedicated unprivileged runner user with Docker access (VM is isolated per-job or same_org_hourly)
if ! id -u runner >/dev/null 2>&1; then
  useradd -m -s /bin/bash -G docker runner
else
  usermod -aG docker runner
fi

# 3. Pre-install GitHub Actions Runner under /opt/actions-runner
mkdir -p /opt/actions-runner
TARBALL="actions-runner-linux-${RUNNER_ARCH}-${RUNNER_VERSION}.tar.gz"
URL="https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/${TARBALL}"
echo "==> Downloading ${URL}"
curl -fsSL -o "/tmp/${TARBALL}" "${URL}"
tar -xzf "/tmp/${TARBALL}" -C /opt/actions-runner
rm -f "/tmp/${TARBALL}"
/opt/actions-runner/bin/installdependencies.sh || true
chown -R runner:runner /opt/actions-runner

# 4. Generalize image for clean multi-cloud snapshotting
echo "==> Cleaning transient state for snapshot"
apt-get clean
rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*
rm -rf /etc/ssh/ssh_host_*
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id
if command -v cloud-init >/dev/null 2>&1; then
  cloud-init clean --logs --seed
fi

echo "==> Done! Shut down this VM and capture it as a Golden Image / Snapshot / AMI."
