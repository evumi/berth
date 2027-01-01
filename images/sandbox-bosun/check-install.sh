# Runs inside the claude-code image, from check.sh: first install, upgrade, interruption at every
# step and failures. A stand-in for curl serves one real package under any version number, and
# stand-ins for curl, tar and mv kill the installer at a chosen point.
set -eu
root="$HOME/.local/share/berth/claude-code"
fakes="$HOME/fakes"
npm=https://registry.npmjs.org/@anthropic-ai/claude-code-linux-x64
export SRC="$HOME/src"
mkdir "$fakes" "$SRC"
curl -fsSL --retry 5 -o "$SRC/latest.json" "$npm/latest"
V="$(grep -o '"version":"[^"]*"' "$SRC/latest.json" | head -n 1 | cut -d '"' -f 4)"
curl -fsSL --retry 5 -o "$SRC/claude.tgz" "$npm/-/claude-code-linux-x64-$V.tgz"

cat > "$fakes/curl" <<'EOF'
#!/bin/sh
while [ "$1" != -o ]; do shift; done
case "$3" in
  */latest) [ -z "${OFFLINE:-}" ] || exit 6; cp "$SRC/${MANIFEST:-latest.json}" "$2"; exit 0 ;;
esac
if [ "${KILL_AT:-}" = download ]; then
  head -c 1000000 "$SRC/claude.tgz" > "$2"
  kill -9 "$PPID"
  exit 1
fi
[ -z "${SLOW:-}" ] || sleep "$SLOW"
cp "$SRC/claude.tgz" "$2"
EOF
cat > "$fakes/tar" <<'EOF'
#!/bin/sh
/usr/bin/tar "$@"
[ "${KILL_AT:-}" != unpack ] || kill -9 "$PPID"
EOF
cat > "$fakes/mv" <<'EOF'
#!/bin/sh
/usr/bin/mv "$@"
at=rename; [ "$1" != -T ] || at=switch
[ "${KILL_AT:-}" != "$at" ] || kill -9 "$PPID"
EOF
chmod 0755 "$fakes"/*
PATH="$fakes:$PATH"

fail() { echo "install check: $*" >&2; ls -lA "$root" >&2; exit 1; }
files() { ls -A "$root" | sort | tr '\n' ' '; }
# installed WHAT VERSION [PREVIOUS]: claude runs, and nothing else is left.
installed() {
  out="$(claude --version)" || fail "$1: claude failed"
  case "$out" in *"(Claude Code)") ;; *) fail "$1: unexpected $out" ;; esac
  [ "$(readlink "$root/current")" = "$2" ] || fail "$1: current is not $2"
  want="$(printf '%s\n' "$2" ${3:-} current lock | sort | tr '\n' ' ')"
  [ "$(files)" = "$want" ] || fail "$1: found $(files), want $want"
}
# have VERSION: as if an earlier start had installed that version.
have() {
  rm -rf "$root"
  install-claude-code > /dev/null 2>&1 || fail "could not install"
  [ "$1" = "$V" ] || /usr/bin/mv "$root/$V" "$root/$1"
  ln -sfn "$1" "$root/current"
}

for at in download unpack rename switch; do
  rm -rf "$root"
  if KILL_AT=$at install-claude-code > /dev/null 2>&1; then fail "$at: the installer was not killed"; fi
  ls "$root" | grep -q '^tmp\.' || fail "$at: the kill left nothing to clean up"
  installed "first install killed at $at" "$V"

  have 0.0.1
  if KILL_AT=$at install-claude-code > /dev/null 2>&1; then fail "$at: the upgrade was not killed"; fi
  claude --version > /dev/null || fail "$at: claude does not run after a killed upgrade"
  install-claude-code > /dev/null 2>&1 || fail "$at: the next start did not upgrade"
  case "$at" in
    switch) installed "upgrade killed at $at" "$V" "$(ls "$root" | grep -x 0.0.1 || true)" ;;
    *) installed "upgrade killed at $at" "$V" 0.0.1 ;;
  esac
done

# The reader of the path gives up during the download.
rm -rf "$root"
{ SLOW=2 install-claude-code 2> /dev/null & } | true
i=0
until [ -e "$root/current" ]; do i=$((i + 1)); [ "$i" -lt 60 ] || fail "closed pipe: not installed"; sleep 1; done
flock "$root/lock" true
[ "$(files)" = "$(printf '%s\n' "$V" current lock | sort | tr '\n' ' ')" ] || fail "closed pipe: files left behind"

# While an upgrade downloads, claude runs the old version at once and leaves its files alone.
have 0.0.1
SLOW=8 install-claude-code > /dev/null 2>&1 &
sleep 2
timeout 6 claude --version > /dev/null || fail "claude waited for the upgrade"
ls "$root" | grep -q '^tmp\.' || fail "claude removed the files of a running upgrade"
wait $!
installed "upgrade in the background" "$V" 0.0.1

# The version before the previous one goes.
have 0.0.2
mkdir "$root/0.0.1"
install-claude-code > /dev/null 2>&1 || fail "upgrade failed"
installed "second upgrade" "$V" 0.0.2

# Machines of v0.5.26-rc.1 have a version but no link to it.
have "$V"
rm "$root/current"
OFFLINE=1 claude --version > /dev/null || fail "an existing version was not taken over"
installed "takeover" "$V"

# Their first upgrade keeps the version that a session may have just started.
have 0.0.1
rm "$root/current"
install-claude-code > /dev/null 2>&1 || fail "upgrade without a link failed"
installed "upgrade without a link" "$V" 0.0.1

# A version that cannot be had or trusted leaves the installed one in use.
sed 's/"integrity":"sha512-...../"integrity":"sha512-AAAAA/' "$SRC/latest.json" > "$SRC/tampered.json"
sed "s/\"version\":\"$V\"/\"version\":\"9.9.9\"/" "$SRC/latest.json" > "$SRC/mislabelled.json"
echo '{"version":"../../x","dist":{"integrity":"sha512-AAAA"}}' > "$SRC/traversal.json"
echo '<html>' > "$SRC/garbage.json"
have 0.0.1
OFFLINE=1 install-claude-code > /dev/null 2>&1 || fail "offline: failed although a version is installed"
installed offline 0.0.1
for m in tampered mislabelled traversal garbage; do
  MANIFEST=$m.json install-claude-code > /dev/null 2>&1 || fail "$m: failed although a version is installed"
  installed "$m" 0.0.1
done
rm -rf "$root"
if MANIFEST=tampered.json claude --version > /dev/null 2>&1; then fail "a tampered package was installed"; fi
[ "$(files)" = "lock " ] || fail "tampered: files left behind"
echo "install check ok ($V)"
