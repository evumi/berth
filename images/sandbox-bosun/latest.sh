#!/bin/sh
# latest.sh claude|codex
#
# Prints the build arguments for the newest releases of the programs in one image, as NAME=VALUE
# lines: the version and the checksum its publisher lists for it. Pre-releases are never used.
set -eu
agent="$1"
get() { curl -fsSL --retry 5 --retry-connrefused --connect-timeout 15 "$@"; }
release() {
  printf '%s\n' "$2" | grep -Eqx '[0-9]+\.[0-9]+\.[0-9]+' || { echo "$1: \"$2\" is not a release version" >&2; exit 1; }
}

# GitHub's "latest" leaves out drafts and pre-releases.
url="$(get -I -o /dev/null -w '%{url_effective}' https://github.com/bosun-hq/bosun/releases/latest)"
bosun="${url##*/v}"
release Bosun "$bosun"
sha="$(get "https://github.com/bosun-hq/bosun/releases/download/v$bosun/SHA256SUMS" |
  awk -v f="bosun-$bosun-linux-x64.tar.gz" '$2 == f || $2 == "*" f { print $1 }')"
printf '%s\n' "$sha" | grep -Eqx '[0-9a-f]{64}' || { echo "Bosun $bosun: no checksum for linux-x64" >&2; exit 1; }
echo "BOSUN_VERSION=$bosun"
echo "BOSUN_SHA256=$sha"

if [ "$agent" = codex ]; then
  npm=https://registry.npmjs.org/@openai/codex
  codex="$(get "$npm/latest" | jq -r .version)"
  release Codex "$codex"
  integrity="$(get "$npm/$codex-linux-x64" | jq -r .dist.integrity)"
  printf '%s\n' "$integrity" | grep -Eqx 'sha512-[A-Za-z0-9+/]+=*' || { echo "Codex $codex: no checksum for linux-x64" >&2; exit 1; }
  echo "CODEX_VERSION=$codex"
  echo "CODEX_INTEGRITY=$integrity"
fi
