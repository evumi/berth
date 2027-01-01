# Runs inside both images, from check.sh: how Bosun and Codex are upgraded at the start of bosund.
# A stand-in for curl serves made-up releases, so nothing is downloaded.
set -eu
share="$HOME/.local/share/berth"
fakes="$HOME/fakes"
export SRC="$HOME/src" LOG="$HOME/log"
mkdir "$fakes" "$SRC"
fail() { echo "program check: $*" >&2; cat "$LOG" >&2 2> /dev/null || true; find "$share" -maxdepth 2 >&2; exit 1; }

cat > "$fakes/curl" <<'EOF'
#!/bin/sh
[ -z "${OFFLINE:-}" ] || exit 6
[ -z "${SLOW:-}" ] || sleep "$SLOW"
case "$*" in *releases/latest) echo "https://github.com/bosun-hq/bosun/releases/tag/v$(cat "$SRC/bosun")"; exit 0 ;; esac
while [ "$1" != -o ]; do shift; done
case "$3" in
  */SHA256SUMS) cp "$SRC/SHA256SUMS" "$2" ;;
  */bosun-*.tar.gz) cp "$SRC/bosun.tgz" "$2" ;;
  */codex/latest) echo "{\"name\":\"@openai/codex\",\"version\":\"$(cat "$SRC/codex")\"}" > "$2" ;;
  */codex/*-linux-x64) echo "{\"dist\":{\"integrity\":\"$(cat "$SRC/integrity")\"}}" > "$2" ;;
  */codex-*.tgz) cp "$SRC/codex.tgz" "$2" ;;
  *) exit 22 ;;
esac
EOF
chmod 0755 "$fakes/curl"
PATH="$fakes:$PATH"

# bosun_release VERSION [STATUS]: a daemon that ends with STATUS at once, and prints what it is.
bosun_release() {
  printf '#!/bin/sh\n[ "${1:-}" != daemon ] || { echo "daemon %s"; exit %s; }\necho "bosun %s"\n' "$1" "${2:-0}" "$1" > "$SRC/b"
  mkdir -p "$SRC/p"; cp "$SRC/b" "$SRC/p/bosun"; chmod 0755 "$SRC/p/bosun"
  tar -C "$SRC/p" -czf "$SRC/bosun.tgz" bosun
  echo "$(sha256sum < "$SRC/bosun.tgz" | cut -d ' ' -f 1)  bosun-$1-linux-x64.tar.gz" > "$SRC/SHA256SUMS"
  echo "$1" > "$SRC/bosun"
}
starts() { # starts WANT: what one start of the daemon runs
  bosun daemon > "$LOG" 2>&1 || true
  grep -qx "daemon $1" "$LOG" || fail "the daemon did not start $1"
}
bosun_is() { [ "$(bosun --version)" = "bosun $1" ] || fail "bosun is $(bosun --version), want $1"; }
image="$(cat /usr/local/lib/bosun/VERSION)"
bosun_is "$image"

echo 99.0.0 > "$SRC/codex" # not served yet: only Bosun is under test
bosun_release 98.0.0
starts 98.0.0
bosun_is 98.0.0
[ -z "$(find "$share/bosun" -name 'tmp.*')" ] || fail "files left behind"
bosun_release 98.1.0
echo "0000  bosun-98.1.0-linux-x64.tar.gz" > "$SRC/SHA256SUMS"
starts 98.0.0
export OFFLINE=1
starts 98.0.0
unset OFFLINE
bosun_release 98.1.0-rc.1
starts 98.0.0

# A login during the upgrade uses the same version as the daemon.
bosun_release 98.2.0
SLOW=1 bosun daemon > "$LOG" 2>&1 &
sleep 1
[ "$(bosun login)" = "bosun 98.2.0" ] || fail "login did not wait for the upgrade"
wait $!

# A release that keeps stopping is given up for the one before it, until there is a newer one.
rm "$share/bosun/starts"
bosun_release 98.3.0 1
for i in 1 2 3 4 5; do starts 98.3.0; done
starts 98.2.0
starts 98.2.0
bosun_is 98.2.0
bosun_release 98.4.0
starts 98.4.0

# Giving one up does not wait for a lookup that hangs, nor does the start.
bosun_release 98.5.0 1
for i in 1 2 3 4 5; do starts 98.5.0; done
export SLOW=60
before="$(date +%s)"
starts 98.4.0
[ "$(($(date +%s) - before))" -lt 35 ] || fail "a hanging lookup held up bosund"
unset SLOW
sleep 2 # until the background install runs under its own name
pkill -KILL -f install-program || true # a shell handles TERM only once its curl has ended
bosun_is 98.4.0

# An empty file, as after a crash of the host, is installed again.
bosun_release 98.6.0
starts 98.6.0
: > "$share/bosun/98.6.0/bosun"
starts 98.6.0

# A volume that became read-only keeps its newest copy in use.
chmod a-w "$share/bosun" "$share/bosun/lock"
starts 98.6.0
bosun_is 98.6.0
chmod u+w "$share/bosun" "$share/bosun/lock"

# An image with a newer Bosun than the volume wins; so does one on a volume that cannot be written.
rm -rf "$share/bosun"
mkdir -p "$share/bosun/0.0.1"
cp "$SRC/p/bosun" "$share/bosun/0.0.1/bosun"
OFFLINE=1 bosun --version | grep -qx "bosun $image" || fail "an old version hides the one in the image"
HOME=/proc bosun --version | grep -qx "bosun $image" || fail "bosun needs a writable home"

if [ -e /opt/codex/VERSION ]; then
  image="$(cat /opt/codex/VERSION)"
  rm -rf "$share/codex"
  [ "$(codex --version)" = "codex-cli $image" ] || fail "codex is not the one in the image"
  v="$SRC/c/package/vendor/x86_64-unknown-linux-musl"
  mkdir -p "$v/bin" "$v/codex-resources/voice" "$v/codex-path"
  printf '#!/bin/sh\necho "codex-cli 99.0.0"\n' > "$v/bin/codex"
  echo helper > "$v/codex-path/rg"
  echo big > "$v/codex-resources/voice/x"
  tar -C "$SRC/c" -czf "$SRC/codex.tgz" package
  hex="$(sha512sum < "$SRC/codex.tgz" | cut -d ' ' -f 1 | sed 's/../\\x&/g')"
  echo "sha512-$(/usr/bin/printf "$hex" | base64 -w 0)" > "$SRC/integrity"
  bosun daemon > "$LOG" 2>&1 || true
  i=0
  until [ "$(codex --version)" = "codex-cli 99.0.0" ]; do i=$((i + 1)); [ "$i" -lt 20 ] || fail "the daemon did not upgrade codex"; sleep 1; done
  [ -e "$share/codex/current/codex-path/rg" ] || fail "codex lost its helpers"
  [ ! -e "$share/codex/current/codex-resources/voice" ] || fail "codex has its voice component"
  echo "$image" > "$SRC/codex"
  install-codex > /dev/null
fi
echo "program check ok"
