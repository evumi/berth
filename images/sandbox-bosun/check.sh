#!/bin/sh
# Checks one built image: check.sh IMAGE claude|codex
set -eu
image="$1"
agent="$2"
case "$agent" in
  claude) other=codex ;;
  codex) other=claude ;;
  *) echo "unknown agent $agent" >&2; exit 2 ;;
esac

[ "$(docker image inspect -f '{{.Os}}/{{.Architecture}}' "$image")" = "linux/amd64" ]

# A tmpfs over /home/user stands in for the sandbox volume: nothing may depend on files there.
run() {
  docker run --rm --user 1000:1000 --read-only --cap-drop ALL --security-opt no-new-privileges \
    --tmpfs /home/user:uid=1000,gid=1000,exec --tmpfs /tmp "$image" "$@"
}
run bosun --version
# A machine joins an account with a ticket on standard input. The option is hidden from --help;
# an unusable ticket gets past the argument parser only where it exists. Once a published image
# (PUBLISHED) has the option, no later one may lose it.
has_ticket() {
  docker run --rm --network none "$1" bosun login --ticket --name check --relay wss://127.0.0.1:1 < /dev/null 2>&1 |
    grep -q "Invalid pairing code or invitation"
}
if ! has_ticket "$image"; then
  echo "::warning::this Bosun release cannot join an account with login --ticket" >&2
  if [ -n "${PUBLISHED:-}" ] && has_ticket "$PUBLISHED"; then
    echo "the published image can" >&2
    exit 1
  fi
fi
run "$agent" --version
run sh -eu -c '
  other="$1"
  [ "$(id -u):$(id -g)" = 1000:1000 ]
  [ "$HOME" = /home/user ]
  for tool in bash curl git ssh ps rg; do command -v "$tool" >/dev/null || { echo "missing $tool"; exit 1; }; done
  for tool in "$other" node npm python3 gcc; do
    if command -v "$tool" >/dev/null; then echo "unexpected $tool"; exit 1; fi
  done
' -- "$other"
if [ "$agent" = codex ]; then
  run sh -eu -c 'command -v bwrap >/dev/null; grep -q "check_for_update_on_startup = false" /etc/codex/config.toml'
else
  # Claude Code may not ship in the image; the daemon downloads it, and a second use must not.
  found="$(docker run --rm --user 0 "$image" find / -xdev -type f -iname '*claude*' -size +64k -print)"
  [ -z "$found" ] || { echo "Claude Code is in the image: $found" >&2; exit 1; }
  run sh -eu -c '
    [ "$DISABLE_AUTOUPDATER" = 1 ]
    (bosun daemon >/dev/null 2>&1 &)
    bin="$HOME/.local/share/berth/claude-code/current"
    i=0; until [ -x "$bin/claude" ]; do i=$((i+1)); [ "$i" -lt 180 ] || { echo "the daemon did not install Claude Code"; exit 1; }; sleep 1; done
    https_proxy=http://127.0.0.1:9 claude --version | grep -q "(Claude Code)"
    [ -s "$bin/LICENSE.md" ]
  '
  docker run --rm -i --user 1000:1000 --cap-drop ALL --security-opt no-new-privileges \
    --tmpfs /home/user:uid=1000,gid=1000,exec "$image" sh -eu < "$(dirname "$0")/check-install.sh"
  # Without a network it fails with a message and leaves nothing half installed.
  docker run --rm --network none --tmpfs /home/user:uid=1000,gid=1000,exec "$image" sh -eu -c '
    if claude --version 2>/tmp/err; then exit 1; fi
    grep -q "could not be looked up" /tmp/err
    [ -z "$(find "$HOME/.local/share/berth/claude-code" -mindepth 1 ! -name lock)" ]
  '
fi

docker run --rm -i --user 1000:1000 --cap-drop ALL --security-opt no-new-privileges \
  --tmpfs /home/user:uid=1000,gid=1000,exec "$image" sh -eu < "$(dirname "$0")/check-programs.sh"

# No identity, account or credential may ship in the image.
leftovers="$(docker run --rm --user 0 "$image" find /home /root \
  \( -name '.bosun*' -o -name '.claude*' -o -name '.codex' -o -name '*.key' -o -name '*.pem' -o -name 'credentials*' -o -name 'auth.json' -o -name 'id_*' \) -print)"
if [ -n "$leftovers" ]; then
  echo "state in the image: $leftovers" >&2
  exit 1
fi
if docker image inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$image" | grep -Eiq '(TOKEN|SECRET|PASSWORD|API_KEY)='; then
  echo "credential in the image environment" >&2
  exit 1
fi
echo "$image ok"
