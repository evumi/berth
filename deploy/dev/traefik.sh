#!/usr/bin/env bash
# Starts the development Traefik (host network, high ports) watching the local agent's dynamic dir.
# The dir is mounted at the same absolute path so cert paths written by the agent resolve.
set -euo pipefail
dir="$(cd "$(dirname "$0")/../.." && pwd)/.berth/agent/traefik/dynamic"
mkdir -p "$dir"
docker rm -f berth-dev-traefik >/dev/null 2>&1 || true
exec docker run -d --name berth-dev-traefik --label berth.dev=1 --network host \
  -v "$dir:$dir:ro" traefik:v3.5 \
  --entrypoints.web.address=:18080 --entrypoints.websecure.address=:18443 \
  --api.insecure=true --entrypoints.traefik.address=127.0.0.1:18082 \
  --providers.file.directory="$dir" --providers.file.watch=true --providers.providersThrottleDuration=200ms \
  --log.level=INFO \
  --metrics.prometheus=true --metrics.prometheus.addrouterslabels=true \
  --entrypoints.metrics.address=127.0.0.1:18083 --metrics.prometheus.entrypoint=metrics
