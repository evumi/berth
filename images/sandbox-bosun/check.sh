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
    --tmpfs /home/user:uid=1000,gid=1000 --tmpfs /tmp "$image" "$@"
}
run bosun --version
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
  run sh -eu -c '[ "$DISABLE_AUTOUPDATER" = 1 ]'
fi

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
