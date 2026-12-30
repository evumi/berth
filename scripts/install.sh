#!/bin/sh
# Berth control-node installer: turns a fresh Linux server into a Berth control node (panel,
# a local agent as the first ingress + worker node, and Traefik for HTTPS).
#
#   curl -fSLo install.sh https://releases.evumi.dev/berth/vX.Y.Z/install.sh
#   sudo sh install.sh --version vX.Y.Z
#   sudo sh install.sh --from-dir ./release            (a downloaded release, no network)
#   sudo sh install.sh --uninstall [--purge --yes]
#
# Run it again at any time to repair or upgrade: data is kept, settings given before are
# remembered (/etc/berth/install.env), and only what changed is restarted.
#
# Strict POSIX sh. Every value from flags, files or the network is validated against a strict
# character set and always used quoted; nothing is ever eval'ed.
# A downloaded binary runs only after its SHA-256 matched SHA256SUMS.
#
# Everything that acts lives in main, called on the last line, so a truncated download does
# nothing.
set -eu

REPO='evumi/berth'
RELEASE_URL='https://releases.evumi.dev/berth'
# minisign public key that signs SHA256SUMS (internal/panel/updates.ReleasePublicKey).
RELEASE_PUBKEY='RWSOvdkU1aPNoMMiHBmB3ukc7m7vwfpU3V0iROFdY+jbfq7Gzku/kbkK'
# Pinned Traefik for ingress nodes (internal/panel/install.DefaultTraefikImage).
TRAEFIK_IMAGE='traefik:v3.8.3@sha256:1b619d8d1a5b81c0669c88bb131d09e8fbf578f5105e6d4bc516121ef7db0a09'

# Layout. The panel binary lives in a directory owned by the panel's user: its self-update
# writes the new binary next to the running one (symlinks resolved), renames it into place and
# keeps the old one as berth-panel.prev. The agent runs as root and swaps itself the same way
# in /usr/local/bin, which is also where the node installer puts it.
PANEL_DIR='/opt/berth'
PANEL_BIN="$PANEL_DIR/berth-panel"
PANEL_LINK='/usr/local/bin/berth-panel'
AGENT_BIN='/usr/local/bin/berth-agent'
BUILDER_BIN='/usr/local/bin/berth-builder'
CONF_DIR='/etc/berth'
INSTALL_ENV="$CONF_DIR/install.env"
PANEL_ENV="$CONF_DIR/panel.env"
AGENT_ENV="$CONF_DIR/agent.env"
UNIT_DIR='/etc/systemd/system'
PANEL_UNIT="$UNIT_DIR/berth-panel.service"
AGENT_UNIT="$UNIT_DIR/berth-agent.service"
DATAPLANE_UNIT="$UNIT_DIR/berth-dataplane.service"
SERVICE_USER='berth'
GRPC_PORT=7001
TRAEFIK_API='http://127.0.0.1:8082'
TRAEFIK_METRICS='http://127.0.0.1:8083/metrics'
EDGE_ADDR='127.0.0.1:8090'
TRAEFIK_NAME='berth-traefik'

# ---------- output ----------

step() { printf '\n==> %s\n' "$*"; }
info() { printf '    %s\n' "$*"; }
warn() { printf 'berth install: warning: %s\n' "$*" >&2; }
die() {
	printf 'berth install: error: %s\n' "$*" >&2
	exit 1
}

usage() {
	cat <<'USAGE'
usage: install.sh [options]          install, upgrade or repair a Berth control node
       install.sh --uninstall [--purge] [--yes]

Release:
  --version vX.Y.Z         release to install (default: the latest release)
  --from-dir DIR           install from DIR holding berth_<ver>_linux_<arch>.tar.gz and
                           SHA256SUMS (and SHA256SUMS.minisig), without network access
  --require-signature      fail unless SHA256SUMS.minisig verifies (needs minisign)
  --allow-downgrade        install a version older than the one installed

Panel (remembered for later runs; pass an empty value, e.g. --domain '', to clear one):
  --domain NAME            panel domain (e.g. berth.example.com); HTTPS is requested at once.
                           Without it, finish setup on http://<ip>:7000 and bind a domain later
  --acme-email EMAIL       Let's Encrypt account email
  --base-domain NAME       base domain for app hostnames (default: <ip>.sslip.io names)
  --public-ip IP           this server's public IP (default: detected)
  --http ADDR              panel HTTP listen address (default 0.0.0.0:7000)
  --data-dir DIR           data directory (default /var/lib/berth: DIR/panel, DIR/agent)
  --no-traefik             do not run the Traefik container (you bring your own)
  --traefik                run it again after --no-traefik

Host:
  --install-docker         install Docker Engine with get.docker.com when it is missing
  --no-gvisor              do not install gVisor (runsc); user containers then use runc
  --gvisor                 install gVisor after an earlier --no-gvisor (remembered)
  --yes                    restart Docker for gVisor without asking even when containers run

Uninstall:
  --uninstall              stop and remove the services, Traefik and the binaries; keep data
  --purge                  also delete data, config, every Berth app container, network
                           and volume, and the gVisor runtime this installer added (asks
                           first unless --yes)
USAGE
}

# ---------- validation ----------

valid_hostname() {
	case "$1" in
	'' | -* | .* | *. | *..* | *[!a-z0-9.-]*) return 1 ;;
	*.*) ;;
	*) return 1 ;;
	esac
	[ "${#1}" -le 253 ]
}

valid_ip() {
	case "$1" in
	'' | *[!0-9A-Fa-f.:]*) return 1 ;;
	*:*) return 0 ;;
	esac
	valid_ipv4 "$1"
}

valid_ipv4() {
	case "$1" in
	'' | *[!0-9.]* | .* | *. | *..*) return 1 ;;
	esac
	printf '%s\n' "$1" | awk -F. 'NF != 4 { exit 1 } { for (i = 1; i <= 4; i++) if ($i == "" || length($i) > 3 || $i + 0 > 255) exit 1 }'
}

# public_ipv4 accepts globally routable IPv4 only (no private, loopback, link-local, CGNAT,
# documentation or multicast ranges), like the agent's detection.
public_ipv4() {
	valid_ipv4 "$1" || return 1
	printf '%s\n' "$1" | awk -F. '{
		a = $1 + 0; b = $2 + 0
		if (a == 0 || a == 10 || a == 127 || a >= 224) exit 1
		if (a == 100 && b >= 64 && b <= 127) exit 1
		if (a == 169 && b == 254) exit 1
		if (a == 172 && b >= 16 && b <= 31) exit 1
		if (a == 192 && b == 168) exit 1
		if (a == 192 && b == 0 && $3 + 0 == 2) exit 1
		if (a == 198 && (b == 18 || b == 19)) exit 1
		if (a == 198 && b == 51 && $3 + 0 == 100) exit 1
		if (a == 203 && b == 0 && $3 + 0 == 113) exit 1
	}'
}

valid_email() {
	case "$1" in
	*[!A-Za-z0-9._%+@-]* | @* | *@ | *@*@*) return 1 ;;
	*@*.*) return 0 ;;
	esac
	return 1
}

valid_listen() {
	case "$1" in
	'' | -* | *[!]A-Za-z0-9.:[-]*) return 1 ;;
	*:*) ;;
	*) return 1 ;;
	esac
	case "${1##*:}" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "${1##*:}" -ge 1 ] && [ "${1##*:}" -le 65535 ]
}

valid_version() {
	case "$1" in
	v[0-9]*.[0-9]*.[0-9]*) ;;
	*) return 1 ;;
	esac
	case "$1" in
	*[!A-Za-z0-9.-]* | *..*) return 1 ;;
	esac
	[ "${#1}" -le 64 ]
}

valid_data_dir() {
	case "$1" in
	/*) ;;
	*) return 1 ;;
	esac
	case "$1" in
	*[!A-Za-z0-9._/-]* | *..* | */ | *//* | */./* | */.) return 1 ;;
	esac
	case "$1" in
	/bin | /boot | /dev | /etc | /home | /lib | /lib32 | /lib64 | /opt | /proc | /root | /run | /sbin | /srv | /sys | /tmp | /usr | /usr/* | /var | /var/lib | /var/log | /var/run | /etc/* | /bin/* | /sbin/* | /boot/* | /dev/* | /proc/* | /sys/* | /run/* | /tmp/*)
		return 1 ;;
	esac
	return 0
}

# semver_cmp A B prints -1, 0 or 1 (prereleases sort before their release).
semver_cmp() {
	awk -v a="$1" -v b="$2" '
	function pre(v) { i = index(v, "-"); return i ? substr(v, i + 1) : "" }
	function core(v) { sub(/^v/, "", v); i = index(v, "-"); return i ? substr(v, 1, i - 1) : v }
	function idcmp(x, y,   nx, ny) {
		nx = (x ~ /^[0-9]+$/); ny = (y ~ /^[0-9]+$/)
		if (nx && ny) return (x + 0 < y + 0) ? -1 : (x + 0 > y + 0)
		if (nx) return -1
		if (ny) return 1
		return (x < y) ? -1 : (x > y)
	}
	BEGIN {
		split(core(a), x, "."); split(core(b), y, ".")
		for (i = 1; i <= 3; i++) if (x[i] + 0 != y[i] + 0) { print (x[i] + 0 < y[i] + 0) ? -1 : 1; exit }
		pa = pre(a); pb = pre(b)
		if (pa == pb) { print 0; exit }
		if (pa == "") { print 1; exit }
		if (pb == "") { print -1; exit }
		na = split(pa, p, "."); nb = split(pb, q, ".")
		for (i = 1; i <= na && i <= nb; i++) { c = idcmp(p[i], q[i]); if (c != 0) { print c; exit } }
		print (na < nb) ? -1 : (na > nb)
	}'
}

# ---------- settings ----------

OPT_VERSION=''
FROM_DIR=''
REQUIRE_SIG=0
ALLOW_DOWNGRADE=0
INSTALL_DOCKER=0
UNINSTALL=0
PURGE=0
YES=0
# Remembered settings: SET_* marks a value given on this run.
DOMAIN=''
SET_DOMAIN=0
ACME_EMAIL=''
SET_ACME_EMAIL=0
BASE_DOMAIN=''
SET_BASE_DOMAIN=0
PUBLIC_IP=''
SET_PUBLIC_IP=0
HTTP_ADDR=''
SET_HTTP_ADDR=0
DATA_DIR=''
SET_DATA_DIR=0
NO_TRAEFIK=''
SET_NO_TRAEFIK=0
NO_GVISOR=''
SET_NO_GVISOR=0
GVISOR_SOURCE=''

need_value() {
	[ "$2" -ge 2 ] || die "$1 needs a value"
}

parse_args() {
	while [ $# -gt 0 ]; do
		case "$1" in
		--version) need_value "$1" $#; OPT_VERSION=$2; shift 2 ;;
		--version=*) OPT_VERSION=${1#*=}; shift ;;
		--from-dir) need_value "$1" $#; FROM_DIR=$2; shift 2 ;;
		--from-dir=*) FROM_DIR=${1#*=}; shift ;;
		--require-signature) REQUIRE_SIG=1; shift ;;
		--allow-downgrade) ALLOW_DOWNGRADE=1; shift ;;
		--domain) need_value "$1" $#; DOMAIN=$2; SET_DOMAIN=1; shift 2 ;;
		--domain=*) DOMAIN=${1#*=}; SET_DOMAIN=1; shift ;;
		--acme-email) need_value "$1" $#; ACME_EMAIL=$2; SET_ACME_EMAIL=1; shift 2 ;;
		--acme-email=*) ACME_EMAIL=${1#*=}; SET_ACME_EMAIL=1; shift ;;
		--base-domain) need_value "$1" $#; BASE_DOMAIN=$2; SET_BASE_DOMAIN=1; shift 2 ;;
		--base-domain=*) BASE_DOMAIN=${1#*=}; SET_BASE_DOMAIN=1; shift ;;
		--public-ip) need_value "$1" $#; PUBLIC_IP=$2; SET_PUBLIC_IP=1; shift 2 ;;
		--public-ip=*) PUBLIC_IP=${1#*=}; SET_PUBLIC_IP=1; shift ;;
		--http) need_value "$1" $#; HTTP_ADDR=$2; SET_HTTP_ADDR=1; shift 2 ;;
		--http=*) HTTP_ADDR=${1#*=}; SET_HTTP_ADDR=1; shift ;;
		--data-dir) need_value "$1" $#; DATA_DIR=$2; SET_DATA_DIR=1; shift 2 ;;
		--data-dir=*) DATA_DIR=${1#*=}; SET_DATA_DIR=1; shift ;;
		--no-traefik) NO_TRAEFIK=1; SET_NO_TRAEFIK=1; shift ;;
		--traefik) NO_TRAEFIK=0; SET_NO_TRAEFIK=1; shift ;;
		--no-gvisor) NO_GVISOR=1; SET_NO_GVISOR=1; shift ;;
		--gvisor) NO_GVISOR=0; SET_NO_GVISOR=1; shift ;;
		--install-docker) INSTALL_DOCKER=1; shift ;;
		--uninstall) UNINSTALL=1; shift ;;
		--purge) PURGE=1; shift ;;
		--yes | -y) YES=1; shift ;;
		-h | --help) usage; exit 0 ;;
		*) die "unknown argument: $1 (see --help)" ;;
		esac
	done
	if [ "$PURGE" = 1 ] && [ "$UNINSTALL" = 0 ]; then
		die "--purge goes with --uninstall"
	fi
}

# load_saved reads /etc/berth/install.env (KEY=value lines this script wrote). It is parsed,
# never sourced; values are validated like flags afterwards.
load_saved() {
	[ -f "$INSTALL_ENV" ] || return 0
	while IFS= read -r line || [ -n "$line" ]; do
		key=${line%%=*}
		val=${line#*=}
		case "$line" in
		'#'* | '') continue ;;
		*=*) ;;
		*) continue ;;
		esac
		case "$key" in
		DOMAIN) [ "$SET_DOMAIN" = 1 ] || DOMAIN=$val ;;
		ACME_EMAIL) [ "$SET_ACME_EMAIL" = 1 ] || ACME_EMAIL=$val ;;
		BASE_DOMAIN) [ "$SET_BASE_DOMAIN" = 1 ] || BASE_DOMAIN=$val ;;
		PUBLIC_IP) [ "$SET_PUBLIC_IP" = 1 ] || PUBLIC_IP=$val ;;
		HTTP_ADDR) [ "$SET_HTTP_ADDR" = 1 ] || HTTP_ADDR=$val ;;
		DATA_DIR) [ "$SET_DATA_DIR" = 1 ] || DATA_DIR=$val ;;
		NO_TRAEFIK) [ "$SET_NO_TRAEFIK" = 1 ] || NO_TRAEFIK=$val ;;
		NO_GVISOR) [ "$SET_NO_GVISOR" = 1 ] || NO_GVISOR=$val ;;
		GVISOR_SOURCE) GVISOR_SOURCE=$val ;;
		esac
	done <"$INSTALL_ENV"
}

validate_settings() {
	[ -n "$HTTP_ADDR" ] || HTTP_ADDR='0.0.0.0:7000'
	[ -n "$DATA_DIR" ] || DATA_DIR='/var/lib/berth'
	[ -n "$NO_TRAEFIK" ] || NO_TRAEFIK=0
	[ -n "$NO_GVISOR" ] || NO_GVISOR=0
	DOMAIN=$(printf '%s' "$DOMAIN" | tr '[:upper:]' '[:lower:]')
	BASE_DOMAIN=$(printf '%s' "$BASE_DOMAIN" | tr '[:upper:]' '[:lower:]')
	if [ -n "$DOMAIN" ] && ! valid_hostname "$DOMAIN"; then
		die "--domain must be a hostname such as berth.example.com: $DOMAIN"
	fi
	if [ -n "$BASE_DOMAIN" ] && ! valid_hostname "$BASE_DOMAIN"; then
		die "--base-domain must be a hostname such as apps.example.com: $BASE_DOMAIN"
	fi
	if [ -n "$ACME_EMAIL" ] && ! valid_email "$ACME_EMAIL"; then
		die "--acme-email is not a valid email address: $ACME_EMAIL"
	fi
	if [ -n "$PUBLIC_IP" ] && ! valid_ip "$PUBLIC_IP"; then
		die "--public-ip is not an IP address: $PUBLIC_IP"
	fi
	valid_listen "$HTTP_ADDR" || die "--http must be host:port, e.g. 0.0.0.0:7000: $HTTP_ADDR"
	[ "${HTTP_ADDR##*:}" != "$GRPC_PORT" ] || die "--http must not use the agent port $GRPC_PORT"
	valid_data_dir "$DATA_DIR" || die "--data-dir must be a normalized absolute path that is not a system directory: $DATA_DIR"
	case "$NO_TRAEFIK" in 0 | 1) ;; *) die "malformed NO_TRAEFIK in $INSTALL_ENV" ;; esac
	case "$NO_GVISOR" in 0 | 1) ;; *) die "malformed NO_GVISOR in $INSTALL_ENV" ;; esac
	case "$GVISOR_SOURCE" in '' | apt | binary) ;; *) die "malformed GVISOR_SOURCE in $INSTALL_ENV" ;; esac
	if [ -n "$OPT_VERSION" ] && ! valid_version "$OPT_VERSION"; then
		die "--version must look like v1.2.3: $OPT_VERSION"
	fi
	PANEL_DATA="$DATA_DIR/panel"
	AGENT_DATA="$DATA_DIR/agent"
	DYN_DIR="$AGENT_DATA/traefik/dynamic"
	HTTP_PORT=${HTTP_ADDR##*:}
	HTTP_HOST=${HTTP_ADDR%:*}
	case "$HTTP_HOST" in
	'' | 0.0.0.0 | '[::]' | '::') LOCAL_PANEL="http://127.0.0.1:$HTTP_PORT" ;;
	*) LOCAL_PANEL="http://$HTTP_HOST:$HTTP_PORT" ;;
	esac
}

# ---------- small helpers ----------

TMP=''
cleanup() {
	if [ -n "$TMP" ]; then
		rm -rf "$TMP"
	fi
}

sha_of() { sha256sum "$1" | cut -d ' ' -f 1; }

# install_file SRC DST MODE: atomic replace (mktemp next to DST + rename); prints nothing.
# Returns 0 when DST changed, 1 when it already had this content.
install_file() {
	[ ! -L "$2" ] || die "refusing to overwrite symlink $2"
	if [ -f "$2" ] && [ "$(sha_of "$1")" = "$(sha_of "$2")" ]; then
		chmod "$3" "$2"
		return 1
	fi
	tmp_dst=$(mktemp "$(dirname "$2")/.berth-new.XXXXXX")
	cp "$1" "$tmp_dst"
	chmod "$3" "$tmp_dst"
	mv -f "$tmp_dst" "$2"
	return 0
}

# install_binary SRC DST: like install_file (0755) and keeps the replaced binary as DST.prev,
# as the self-update does.
install_binary() {
	[ ! -L "$2" ] || die "refusing to overwrite symlink $2"
	if [ -f "$2" ] && [ "$(sha_of "$1")" = "$(sha_of "$2")" ]; then
		return 1
	fi
	tmp_dst=$(mktemp "$(dirname "$2")/.berth-new.XXXXXX")
	cp "$1" "$tmp_dst"
	chmod 0755 "$tmp_dst"
	if [ -f "$2" ] && [ ! -L "$2" ]; then
		[ ! -L "$2.prev" ] || die "refusing to overwrite symlink $2.prev"
		tmp_prev=$(mktemp "$(dirname "$2")/.berth-prev.XXXXXX")
		cp -p "$2" "$tmp_prev"
		mv -f "$tmp_prev" "$2.prev"
	fi
	mv -f "$tmp_dst" "$2"
	return 0
}

# write_if_changed DST MODE: stdin becomes DST when it differs; returns 0 when it changed.
write_if_changed() {
	cat >"$TMP/write-new"
	install_file "$TMP/write-new" "$1" "$2"
}

port_in_use() {
	command -v ss >/dev/null 2>&1 || return 1
	[ -n "$(ss -Hltn "sport = :$1" 2>/dev/null)" ]
}

ask() {
	[ "$YES" = 1 ] && return 0
	[ -r /dev/tty ] && [ -w /dev/tty ] || die "$1: rerun with --yes to confirm (no terminal to ask on)"
	printf '%s [y/N] ' "$1" >/dev/tty
	read -r answer </dev/tty || answer=''
	case "$answer" in
	y | Y | yes | YES) return 0 ;;
	esac
	return 1
}

# ---- BEGIN gvisor (internal/panel/install/gvisor.sh; scripts/install.sh carries a copy) ----
# gVisor (runsc) for user containers, shared by the node installer (/install.sh) and the
# control-node installer. Functions only. gvisor_setup never fails the install: when gVisor
# cannot be installed or does not run here, containers keep Docker's default runtime (runc)
# and the node page says so.
#
# The caller sets ARCH (amd64|arm64), TMP (a private temp dir), YES (1: do not ask) and
# GV_AGENT (a verified berth-agent: its `setup-runtime` merges the runtime into
# /etc/docker/daemon.json with a backup), and defines step, info and warn. gvisor_setup sets
# GV_SOURCE (apt, binary or empty when runsc was there already), GV_READY (1 when Docker
# runs containers with runsc) and GV_NEW (1 when this run made it so: restart the agent).
#
# GV_ENGINE=podman (node installer only; unset means docker) targets rootful Podman instead:
# the caller also exports BERTH_CONTAINER_ENGINE=podman, so `setup-runtime` writes a
# containers.conf.d drop-in and checks the Podman service.

GV_RELEASES='https://storage.googleapis.com/gvisor/releases'

GV_PODMAN_SOCK='unix:///run/podman/podman.sock'

gv_podman() { [ "${GV_ENGINE:-docker}" = podman ]; }

gv_name() {
	if gv_podman; then echo Podman; else echo Docker; fi
}

# gv_runc names what runs containers without gVisor.
gv_runc() {
	if gv_podman; then echo 'crun or runc'; else echo runc; fi
}

# gv_engine_up: the engine answers where the agent talks to it (Podman: the system socket; the
# CLI alone would work without it).
gv_engine_up() {
	if gv_podman; then
		podman --url "$GV_PODMAN_SOCK" info >/dev/null 2>&1
	else
		docker info >/dev/null 2>&1
	fi
}

# gv_confirm QUESTION: yes with YES=1, else asks on the terminal; no terminal means no.
gv_confirm() {
	[ "$YES" = 1 ] && return 0
	{ [ -r /dev/tty ] && [ -w /dev/tty ]; } || return 1
	printf '%s [y/N] ' "$1" >/dev/tty
	read -r gv_answer </dev/tty || gv_answer=''
	case "$gv_answer" in
	y | Y | yes | YES) return 0 ;;
	esac
	return 1
}

gv_version() {
	"$1" --version 2>/dev/null | awk 'NR == 1 { print $NF; exit }'
}

# gv_install_apt: gVisor's signed apt repository (Debian, Ubuntu).
gv_install_apt() {
	command -v apt-get >/dev/null 2>&1 && command -v gpg >/dev/null 2>&1 && command -v dpkg >/dev/null 2>&1 || return 1
	gv_deb_arch=$(dpkg --print-architecture 2>/dev/null) || return 1
	case "$gv_deb_arch" in amd64 | arm64) ;; *) return 1 ;; esac
	curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 https://gvisor.dev/archive.key -o "$TMP/gvisor.key" || return 1
	gpg --batch --yes --dearmor -o /usr/share/keyrings/gvisor-archive-keyring.gpg "$TMP/gvisor.key" || return 1
	printf 'deb [arch=%s signed-by=/usr/share/keyrings/gvisor-archive-keyring.gpg] %s release main\n' \
		"$gv_deb_arch" "$GV_RELEASES" >/etc/apt/sources.list.d/gvisor.list
	# Refresh only this repository, then install.
	apt-get update -qq -o Dir::Etc::sourcelist=sources.list.d/gvisor.list -o Dir::Etc::sourceparts=- \
		-o APT::Get::List-Cleanup=0 >/dev/null || return 1
	DEBIAN_FRONTEND=noninteractive apt-get install -y -qq runsc >/dev/null || return 1
	command -v runsc >/dev/null 2>&1
}

# gv_install_binary: the release tarball (runsc, its shim and the gvisor-bin/ helpers runsc
# looks for next to itself), checked against its .sha512, unpacked to GV_DIR.
GV_DIR='/usr/local/lib/gvisor'
gv_install_binary() {
	command -v sha512sum >/dev/null 2>&1 && command -v bzip2 >/dev/null 2>&1 || return 1
	case "$ARCH" in
	amd64) gv_arch=x86_64 ;;
	arm64) gv_arch=aarch64 ;;
	*) return 1 ;;
	esac
	gv_url="$GV_RELEASES/release/latest/$gv_arch/gvisor.tar.bz2"
	curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 -o "$TMP/gvisor.tar.bz2" "$gv_url" || return 1
	curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 -o "$TMP/gvisor.tar.bz2.sha512" "$gv_url.sha512" || return 1
	gv_want=$(awk 'NR == 1 { print $1 }' "$TMP/gvisor.tar.bz2.sha512")
	gv_got=$(sha512sum "$TMP/gvisor.tar.bz2" | cut -d ' ' -f 1)
	case "$gv_want" in '' | *[!a-f0-9]*) return 1 ;; esac
	[ "$gv_want" = "$gv_got" ] || {
		warn "gVisor: checksum mismatch for gvisor.tar.bz2"
		return 1
	}
	rm -rf "$GV_DIR.berth-new" "$GV_DIR.berth-old"
	mkdir -p "$GV_DIR.berth-new"
	tar -xjf "$TMP/gvisor.tar.bz2" -C "$GV_DIR.berth-new" --no-same-owner || return 1
	[ -f "$GV_DIR.berth-new/runsc" ] && [ ! -L "$GV_DIR.berth-new/runsc" ] || return 1
	if [ -d "$GV_DIR" ]; then mv "$GV_DIR" "$GV_DIR.berth-old"; fi
	mv "$GV_DIR.berth-new" "$GV_DIR"
	rm -rf "$GV_DIR.berth-old"
	ln -sfn "$GV_DIR/runsc" /usr/local/bin/runsc
	ln -sfn "$GV_DIR/containerd-shim-runsc-v1" /usr/local/bin/containerd-shim-runsc-v1
}

# gv_systemctl_restart_docker: restart Docker, first clearing systemd's start-rate limit. The
# installer may restart Docker two or three times within a minute (apt postinst, loading the
# runtime, taking it out again), and docker.service's StartLimitBurst would otherwise leave it
# stopped with "start request repeated too quickly".
gv_systemctl_restart_docker() {
	systemctl reset-failed docker.service >/dev/null 2>&1 || true
	systemctl restart docker.service
}

# gv_ensure_docker: Docker must be up before the installer goes on (it pulls Traefik next).
gv_ensure_docker() {
	gv_engine_up && return 0
	if gv_podman; then
		systemctl start podman.socket >/dev/null 2>&1 || true
	else
		systemctl reset-failed docker.service >/dev/null 2>&1 || true
		systemctl start docker.service >/dev/null 2>&1 || true
	fi
	gv_wait_docker
}

gv_wait_docker() {
	gv_i=0
	while [ "$gv_i" -lt 60 ]; do
		gv_engine_up && return 0
		gv_i=$((gv_i + 1))
		sleep 1
	done
	return 1
}

# Load runtime changes by reload first, keeping running containers alive. Older Docker
# versions or service units may need a restart; ask before restarting apps without live-restore.
gv_runtime_loaded() {
	if [ "${1:-present}" = absent ]; then
		gv_loaded=$(docker info --format '{{if index .Runtimes "runsc"}}present{{else}}absent{{end}}' 2>/dev/null) || return 1
		[ "$gv_loaded" = absent ]
	else
		"$GV_AGENT" setup-runtime --check --name runsc >/dev/null 2>&1
	fi
}

gv_restart_docker() {
	if gv_podman; then
		# podman.service only serves the API; conmon keeps the containers, so nothing to ask.
		info "restarting podman.service to load the runtime configuration; running containers keep running"
		systemctl restart podman.service || return 1
		gv_wait_docker
		return
	fi
	if systemctl reload docker.service >/dev/null 2>&1; then
		gv_reload_attempt=0
		while [ "$gv_reload_attempt" -lt 5 ]; do
			if gv_runtime_loaded "${1:-present}"; then
				info "Docker loaded the runtime configuration by reload; running containers were not restarted"
				return 0
			fi
			gv_reload_attempt=$((gv_reload_attempt + 1))
			sleep 1
		done
	fi
	gv_running=$(docker ps -q 2>/dev/null | wc -l | tr -d ' ')
	gv_live=$(docker info --format '{{.LiveRestoreEnabled}}' 2>/dev/null || echo false)
	if [ "$gv_running" != 0 ]; then
		if [ "$gv_live" = true ]; then
			info "Docker has live-restore on: its $gv_running running container(s) keep running through the restart"
		elif ! gv_confirm "Docker must restart to load gVisor, which restarts the $gv_running running container(s) (apps are down for a few seconds; live-restore is off). Restart Docker now?"; then
			return 1
		fi
	fi
	info "restarting Docker to load the runtime"
	gv_systemctl_restart_docker || return 1
	gv_wait_docker
}

# A private bridge exercises Docker's real embedded DNS and service-to-service HTTP. The
# subshell owns its cleanup trap so it cannot replace the enclosing installer's trap.
gv_smoke() (
	gv_cli=docker
	gv_image=busybox:1.37
	gv_dns=127.0.0.11
	if gv_podman; then
		# The Podman CLI wants a full image name, and aardvark-dns answers on the bridge gateway
		# (the container's resolv.conf): there is no 127.0.0.11.
		gv_cli=podman
		gv_image=docker.io/library/busybox:1.37
		gv_dns=''
	fi
	# A registry outage is not evidence that a registered runtime is broken.
	"$gv_cli" image inspect "$gv_image" >/dev/null 2>&1 || "$gv_cli" pull "$gv_image" >/dev/null 2>&1 || exit 2
	gv_probe_dir=$(mktemp -d "$TMP/gvisor-probe.XXXXXXXX") || exit 2
	gv_probe_name="berth-gvisor-$(basename "$gv_probe_dir")"
	gv_network=''; gv_server=''; gv_client=''
	trap '[ -z "$gv_client" ] || "$gv_cli" rm -f "$gv_client" >/dev/null 2>&1; [ -z "$gv_server" ] || "$gv_cli" rm -f "$gv_server" >/dev/null 2>&1; [ -z "$gv_network" ] || "$gv_cli" network rm "$gv_network" >/dev/null 2>&1; rmdir "$gv_probe_dir"' 0
	trap 'exit 1' HUP INT TERM
	gv_network=$("$gv_cli" network create "$gv_probe_name") || exit 2
	# runsc refuses an OCI spec with an SELinux process label, so Podman containers need label=disable.
	gv_label=''
	if gv_podman; then gv_label='--security-opt label=disable'; fi
	# shellcheck disable=SC2086 # gv_label is a fixed two-word option, empty on Docker
	gv_server=$("$gv_cli" create --runtime=runsc --network "$gv_network" --network-alias berth-dns-target --cap-drop ALL --security-opt no-new-privileges $gv_label "$gv_image" httpd -f -p 8080 -h /etc) || exit 1
	# shellcheck disable=SC2086
	gv_client=$("$gv_cli" create --runtime=runsc --network "$gv_network" --cap-drop ALL --security-opt no-new-privileges $gv_label "$gv_image" sleep 60) || exit 1
	"$gv_cli" start "$gv_server" "$gv_client" >/dev/null || exit 1
	"$gv_cli" exec "$gv_client" nslookup -timeout=2 berth-dns-target ${gv_dns:+"$gv_dns"} >/dev/null 2>&1 || exit 1
	"$gv_cli" exec "$gv_client" wget -q -T 5 -O /dev/null http://berth-dns-target:8080/hostname >/dev/null 2>&1
)

# Podman 6.2's Docker-compatible create API ignores HostConfig.Runtime, so the agent cannot ask
# the main service for runsc. A second rootful API service with runsc as its default runtime, on
# its own socket, creates the gVisor containers; they share Podman's storage and networks and are
# managed through the main socket.
GV_RUNSC_UNIT=berth-podman-runsc.service

gv_runsc_unit_install() {
	gv_podman || return 0
	gv_ru_bin=$1
	gv_ru_podman=$(command -v podman 2>/dev/null || true)
	case "$gv_ru_bin" in /*) ;; *) warn "no absolute runsc path; not installing $GV_RUNSC_UNIT"; return 0 ;; esac
	[ -n "$gv_ru_podman" ] || return 0
	gv_ru_dir="${ROOT:-}/etc/systemd/system"
	mkdir -p "$gv_ru_dir"
	{
		echo "[Unit]"
		echo "Description=Podman API with gVisor (runsc) as default runtime, for Berth sandboxed containers"
		echo "Requires=podman.socket"
		echo "After=podman.socket"
		echo ""
		echo "[Service]"
		echo "ExecStartPre=/usr/bin/mkdir -p /run/berth"
		echo "ExecStart=$gv_ru_podman --runtime $gv_ru_bin system service --time=0 unix:///run/berth/podman-runsc.sock"
		echo "Restart=always"
		echo "RestartSec=2"
		echo ""
		echo "[Install]"
		echo "WantedBy=multi-user.target"
	} >"$gv_ru_dir/$GV_RUNSC_UNIT.new"
	# An unchanged unit is not a reason to restart the agent on every rerun.
	gv_ru_changed=1
	if cmp -s "$gv_ru_dir/$GV_RUNSC_UNIT.new" "$gv_ru_dir/$GV_RUNSC_UNIT"; then gv_ru_changed=0; fi
	mv -f "$gv_ru_dir/$GV_RUNSC_UNIT.new" "$gv_ru_dir/$GV_RUNSC_UNIT"
	systemctl daemon-reload
	if ! systemctl enable --now "$GV_RUNSC_UNIT" >/dev/null 2>&1; then
		warn "could not start $GV_RUNSC_UNIT (journalctl -u $GV_RUNSC_UNIT); gVisor containers are unavailable until it runs"
		return 0
	fi
	if [ "$gv_ru_changed" = 1 ]; then GV_NEW=1; fi
}

gv_runsc_unit_remove() {
	gv_podman || return 0
	gv_ru_dir="${ROOT:-}/etc/systemd/system"
	[ -e "$gv_ru_dir/$GV_RUNSC_UNIT" ] || return 0
	systemctl disable --now "$GV_RUNSC_UNIT" >/dev/null 2>&1 || true
	rm -f "$gv_ru_dir/$GV_RUNSC_UNIT"
	systemctl daemon-reload
}

gv_verify() {
	gv_result=0
	gv_smoke || gv_result=$?
	case "$gv_result" in
	0)
		GV_READY=1
		info "$(gv_name) runs containers with runsc; bridge DNS and service HTTP passed"
		gv_runsc_unit_install "$gv_bin"
		;;
	2)
		warn "could not prepare the gVisor network probe (image download or temporary directory); runtime left unchanged, rerun the installer to verify"
		;;
	*)
		warn "gVisor bridge DNS/HTTP failed; disabling runsc for new containers"
		gv_runsc_unit_remove
		if "$GV_AGENT" setup-runtime --remove --name runsc >/dev/null 2>&1 && gv_restart_docker absent; then
			# Podman: with the drop-in gone the agent stops asking for runsc, also when Podman
			# itself still finds the binary on its stock search path (engine.PodmanRuntimeFound).
			GV_NEW=1
		else
			warn "could not disable runsc in the running daemon; check $(gv_name) before deploying new containers"
		fi
		;;
	esac
}

gvisor_setup() {
	GV_SOURCE=''
	GV_READY=0
	GV_NEW=0
	step "gVisor sandbox for user containers (runsc)"
	if "$GV_AGENT" setup-runtime --check --name runsc >/dev/null 2>&1; then
		gv_bin=$(command -v runsc 2>/dev/null || true)
		info "$(gv_name) already has the runsc runtime${gv_bin:+ ($(gv_version "$gv_bin"))}"
		gv_verify
		return 0
	fi
	gv_bin=$(command -v runsc 2>/dev/null || true)
	if [ -z "$gv_bin" ]; then
		if gv_install_apt; then
			GV_SOURCE=apt
		elif gv_install_binary; then
			GV_SOURCE=binary
		else
			warn "could not install gVisor; user containers use $(gv_name)'s default runtime ($(gv_runc)). Rerun the installer to retry."
			return 0
		fi
		gv_bin=$(command -v runsc 2>/dev/null || true)
		# The engine gets the real path: runsc finds gvisor-bin/ next to it.
		if [ "$GV_SOURCE" = binary ]; then gv_bin="$GV_DIR/runsc"; fi
		[ -n "$gv_bin" ] || {
			warn "runsc is not on PATH after installing it; containers use $(gv_runc)"
			return 0
		}
		info "installed gVisor $(gv_version "$gv_bin") ($GV_SOURCE: $gv_bin)"
	else
		info "found gVisor $(gv_version "$gv_bin") at $gv_bin"
	fi
	# Does this kernel run gVisor at all (nested virtualization, seccomp, ...)? Ask runsc itself
	# before the engine is touched.
	if ! "$gv_bin" --network=none 'do' /bin/true </dev/null >/dev/null 2>&1; then
		warn "gVisor does not run on this machine (runsc do failed: kernel or virtualization limits); containers use $(gv_runc). $(gv_name) was not changed."
		return 0
	fi
	gv_conf=/etc/docker/daemon.json
	# Podman: Berth's own drop-in, so the service uses exactly the runsc tested above.
	if gv_podman; then gv_conf=/etc/containers/containers.conf.d; fi
	if ! gv_out=$("$GV_AGENT" setup-runtime --name runsc --path "$gv_bin" 2>&1); then
		warn "could not add runsc to $gv_conf: $gv_out. Containers use $(gv_runc); fix the file and rerun the installer."
		return 0
	fi
	info "$gv_conf: $gv_out"
	if ! gv_restart_docker; then
		if gv_podman; then
			warn "gVisor is installed and registered, but Podman has not loaded it yet. To finish: systemctl restart podman.service (running containers keep running), then systemctl restart berth-agent."
		else
			warn "gVisor is installed and registered, but Docker has not loaded it yet. To finish: systemctl restart docker (restarts running containers), then systemctl restart berth-agent."
		fi
		return 0
	fi
	if ! "$GV_AGENT" setup-runtime --check --name runsc >/dev/null 2>&1; then
		if gv_podman; then
			warn "Podman restarted but its service does not find the runsc runtime; containers use $(gv_runc)"
		else
			warn "Docker restarted but does not list the runsc runtime (docker info); containers use runc"
		fi
		return 0
	fi
	GV_NEW=1
	gv_verify
	return 0
}
# ---- END gvisor ----

# ---------- host checks ----------

check_host() {
	step "Checking this server"
	[ "$(id -u)" = 0 ] || die "run as root (... | sudo sh -s -- [options])"
	[ "$(uname -s)" = Linux ] || die "Berth runs on Linux only"
	case "$(uname -m)" in
	x86_64 | amd64) ARCH=amd64 ;;
	aarch64 | arm64) ARCH=arm64 ;;
	*) die "unsupported architecture: $(uname -m) (amd64 and arm64 are supported)" ;;
	esac
	for c in curl sha256sum tar gzip awk sed cut tr df mktemp; do
		command -v "$c" >/dev/null 2>&1 || die "$c is required"
	done
	command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ] ||
		die "systemd is required (the services restart through it after self-updates)"
	info "Linux $ARCH with systemd"

	if ! command -v docker >/dev/null 2>&1; then
		if [ "$INSTALL_DOCKER" = 1 ]; then
			install_docker
		else
			die "Docker Engine is required on the control node (the panel registry and Headscale run on it; Podman is an option for worker nodes only). Install it (https://docs.docker.com/engine/install/) or rerun with --install-docker"
		fi
	fi
	if ! docker info >/dev/null 2>&1; then
		if [ "$INSTALL_DOCKER" = 1 ]; then
			systemctl enable --now docker.service >/dev/null 2>&1 || true
		fi
		docker info >/dev/null 2>&1 || die "Docker is installed but not running (systemctl enable --now docker)"
	fi
	info "Docker $(docker version --format '{{.Server.Version}}' 2>/dev/null || echo '?') is running"

	if [ -c /dev/net/tun ]; then
		info "/dev/net/tun is present (needed later for a multi-server mesh)"
	else
		warn "/dev/net/tun is missing: fine for one server, but this node cannot join a multi-server mesh (on a VPS, enable TUN/TAP)"
	fi

	# Disk: the binaries need ~200 MB; images and builds need much more.
	d=$DATA_DIR
	while [ ! -d "$d" ]; do d=$(dirname "$d"); done
	free_kb=$(df -Pk "$d" | awk 'NR == 2 { print $4 }')
	case "$free_kb" in '' | *[!0-9]*) free_kb=0 ;; esac
	if [ "$free_kb" -lt 1048576 ]; then
		die "less than 1 GiB free on $d; Berth needs room for binaries, images and builds"
	fi
	if [ "$free_kb" -lt 10485760 ]; then
		warn "only $((free_kb / 1024)) MiB free on $d; images and builds want 10 GiB or more"
	else
		info "$((free_kb / 1048576)) GiB free on $d"
	fi

	# Ports. A rerun owns them already.
	panel_active=0
	systemctl is-active --quiet berth-panel.service 2>/dev/null && panel_active=1
	traefik_running=0
	[ "$(docker container inspect -f '{{.State.Running}}' "$TRAEFIK_NAME" 2>/dev/null || true)" = true ] && traefik_running=1
	busy=''
	if [ "$panel_active" = 0 ]; then
		for p in "$HTTP_PORT" "$GRPC_PORT"; do
			if port_in_use "$p"; then busy="$busy $p"; fi
		done
	fi
	if [ "$NO_TRAEFIK" = 0 ] && [ "$traefik_running" = 0 ]; then
		for p in 80 443 8082 8083; do
			if port_in_use "$p"; then busy="$busy $p"; fi
		done
	fi
	if [ -n "$busy" ]; then
		die "port(s)$busy already in use (ss -ltnp shows by what). Berth needs 80/443 for Traefik (or --no-traefik), $HTTP_PORT for the panel (--http) and $GRPC_PORT for agents. Stop the other web server (nginx, apache, another PaaS) first."
	fi
	if command -v ss >/dev/null 2>&1; then
		info "ports free or already Berth's"
	else
		info "ss not found; skipped the port check"
	fi
}

install_docker() {
	step "Installing Docker Engine (get.docker.com)"
	TMP_DOCKER="$TMP/get-docker.sh"
	curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 https://get.docker.com -o "$TMP_DOCKER" || die "could not download get.docker.com"
	sh "$TMP_DOCKER" || die "the Docker install script failed"
	systemctl enable --now docker.service >/dev/null 2>&1 || true
}

# ---------- public IP ----------

detect_public_ip() {
	if [ -n "$PUBLIC_IP" ]; then
		info "public IP $PUBLIC_IP (--public-ip)"
		return
	fi
	src=''
	if command -v ip >/dev/null 2>&1; then
		src=$(ip -4 route get 192.0.2.1 2>/dev/null | awk '{ for (i = 1; i < NF; i++) if ($i == "src") { print $(i + 1); exit } }')
	fi
	if [ -n "$src" ] && public_ipv4 "$src"; then
		PUBLIC_IP=$src
		info "public IP $PUBLIC_IP (default route)"
		return
	fi
	# Cloud metadata (link-local, never a third-party service), as the agent does.
	md=''
	mdget() { curl -fsS --noproxy '*' --connect-timeout 1 -m 3 "$@" 2>/dev/null | head -c 64 || true; }
	md=$(mdget -H 'Metadata-Flavor: Google' http://169.254.169.254/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip)
	if ! public_ipv4 "$md"; then
		tok=$(curl -fsS --noproxy '*' --connect-timeout 1 -m 3 -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' http://169.254.169.254/latest/api/token 2>/dev/null | head -c 128 || true)
		case "$tok" in *[!A-Za-z0-9_=+/-]*) tok='' ;; esac
		if [ -n "$tok" ]; then
			md=$(mdget -H "X-aws-ec2-metadata-token: $tok" http://169.254.169.254/latest/meta-data/public-ipv4)
		fi
	fi
	public_ipv4 "$md" || md=$(mdget -H 'Metadata: true' 'http://169.254.169.254/metadata/instance/network/interface/0/ipv4/ipAddress/0/publicIpAddress?api-version=2021-02-01&format=text')
	public_ipv4 "$md" || md=$(mdget http://169.254.169.254/metadata/v1/interfaces/public/0/ipv4/address)
	public_ipv4 "$md" || md=$(mdget http://169.254.169.254/hetzner/v1/metadata/public-ipv4)
	if public_ipv4 "$md"; then
		PUBLIC_IP=$md
		info "public IP $PUBLIC_IP (cloud metadata)"
		return
	fi
	if [ -n "$src" ] && valid_ipv4 "$src"; then
		PUBLIC_IP=$src
		warn "no public IP found; using $src. Pass --public-ip if users reach this server on another address."
		return
	fi
	PUBLIC_IP='127.0.0.1'
	warn "could not detect an IP address; using 127.0.0.1. Pass --public-ip."
}

# ---------- release download ----------

# release_assets JSON prints "tag <tag_name>" and one "asset <id> <name>" per release asset. A
# minimal JSON scanner: object key order is not relied on, only nesting.
release_assets() {
	awk 'BEGIN { RS = "\001" } {
		s = $0; n = length(s); d = 0; instr = 0; buf = ""; prim = ""
		for (i = 1; i <= n; i++) {
			c = substr(s, i, 1)
			if (instr) {
				if (c == "\\") { i++; buf = buf substr(s, i, 1); continue }
				if (c == "\"") {
					instr = 0
					if (ct[d] == "{" && ek[d]) { key[d] = buf; ek[d] = 0 } else val(buf)
					continue
				}
				buf = buf c; continue
			}
			if (c == "\"") { instr = 1; buf = ""; continue }
			if (c == "{" || c == "[") {
				flush(); d++; ct[d] = c; ek[d] = (c == "{"); pk[d] = (d > 1 && ct[d - 1] == "{") ? key[d - 1] : ""
				if (d == 3 && c == "{" && ct[2] == "[" && pk[2] == "assets") { aid = ""; aname = "" }
				continue
			}
			if (c == "}" || c == "]") {
				flush()
				if (d == 3 && c == "}" && ct[2] == "[" && pk[2] == "assets" && aid != "" && aname != "") print "asset", aid, aname
				d--; continue
			}
			if (c == ",") { flush(); if (ct[d] == "{") ek[d] = 1; continue }
			if (c == ":" || c == " " || c == "\n" || c == "\r" || c == "\t") { flush(); continue }
			prim = prim c
		}
	}
	function flush() { if (prim != "") { val(prim); prim = "" } }
	function val(v) {
		if (d == 1 && key[1] == "tag_name") print "tag", v
		if (d == 3 && ct[2] == "[" && pk[2] == "assets") {
			if (key[3] == "id") aid = v
			if (key[3] == "name") aname = v
		}
	}' "$1"
}

download_release() {
	step "Downloading the public Berth release"
	if [ -n "$OPT_VERSION" ]; then
		manifest="$RELEASE_URL/$OPT_VERSION/release.json"
	else
		manifest="$RELEASE_URL/latest.json"
	fi
	curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 --retry 3 \
		-o "$TMP/release.json" "$manifest" || die "public release manifest is unavailable"
	# Reuse the bounded-purpose scanner: public assets have no IDs, and this path
	# only consumes its top-level tag. All asset paths below are derived locally.
	release_assets "$TMP/release.json" >"$TMP/assets"
	VERSION=$(awk '$1 == "tag" { print $2; exit }' "$TMP/assets")
	valid_version "$VERSION" || die "unexpected public release tag"
	[ -z "$OPT_VERSION" ] || [ "$VERSION" = "$OPT_VERSION" ] || die "public manifest version mismatch"
	TARBALL="berth_${VERSION}_linux_$ARCH.tar.gz"
	mkdir -p "$TMP/dl"
	for name in SHA256SUMS "$TARBALL" SHA256SUMS.minisig; do
		info "$name"
		code=$(curl -sSL --proto '=https' --proto-redir '=https' --tlsv1.2 --retry 3 \
			-o "$TMP/dl/$name" -w '%{http_code}' "$RELEASE_URL/$VERSION/$name") || die "download of $name failed"
		if [ "$name" = SHA256SUMS.minisig ] && [ "$code" = 404 ]; then
			rm -f "$TMP/dl/$name"
			continue
		fi
		[ "$code" = 200 ] || die "download of $name failed (HTTP $code)"
	done
	SRC_DIR="$TMP/dl"
}

pick_from_dir() {
	step "Using the release in $FROM_DIR"
	[ -d "$FROM_DIR" ] || die "--from-dir $FROM_DIR is not a directory"
	if [ -n "$OPT_VERSION" ]; then
		VERSION=$OPT_VERSION
	else
		found=''
		for f in "$FROM_DIR"/berth_v*_linux_"$ARCH".tar.gz; do
			[ -f "$f" ] || continue
			[ -z "$found" ] || die "$FROM_DIR holds more than one release; pick one with --version"
			found=$f
		done
		[ -n "$found" ] || die "no berth_<version>_linux_$ARCH.tar.gz in $FROM_DIR"
		VERSION=${found##*/berth_}
		VERSION=${VERSION%_linux_"$ARCH".tar.gz}
		valid_version "$VERSION" || die "cannot tell the version from $found"
	fi
	TARBALL="berth_${VERSION}_linux_$ARCH.tar.gz"
	[ -f "$FROM_DIR/$TARBALL" ] || die "$FROM_DIR/$TARBALL is missing"
	[ -f "$FROM_DIR/SHA256SUMS" ] || die "$FROM_DIR/SHA256SUMS is missing"
	mkdir -p "$TMP/dl"
	cp "$FROM_DIR/SHA256SUMS" "$FROM_DIR/$TARBALL" "$TMP/dl/"
	if [ -f "$FROM_DIR/SHA256SUMS.minisig" ]; then
		cp "$FROM_DIR/SHA256SUMS.minisig" "$TMP/dl/"
	fi
	SRC_DIR="$TMP/dl"
}

# want_sum NAME prints NAME's digest from SHA256SUMS (sha256sum format).
want_sum() {
	awk -v n="$1" '{ f = $2; sub(/^\*/, "", f); if (NF == 2 && f == n) { print $1; exit } }' "$SRC_DIR/SHA256SUMS"
}

check_sum() {
	want=$(want_sum "$1")
	case "$want" in
	'') die "SHA256SUMS does not list $1" ;;
	*[!a-f0-9]*) die "malformed checksum for $1 in SHA256SUMS" ;;
	esac
	[ "${#want}" = 64 ] || die "malformed checksum for $1 in SHA256SUMS"
	[ "$(sha_of "$2")" = "$want" ] || die "checksum mismatch for $1: the download is corrupt or was tampered with"
}

verify_release() {
	step "Verifying $VERSION"
	SIGNED=0
	if [ -f "$SRC_DIR/SHA256SUMS.minisig" ]; then
		if command -v minisign >/dev/null 2>&1; then
			minisign -V -q -P "$RELEASE_PUBKEY" -m "$SRC_DIR/SHA256SUMS" -x "$SRC_DIR/SHA256SUMS.minisig" >/dev/null 2>&1 ||
				die "the signature of SHA256SUMS does not verify against the Berth release key: do not install this"
			trusted_comment=$(awk 'NR == 3 { sub(/\r$/, ""); print; exit }' "$SRC_DIR/SHA256SUMS.minisig")
			[ "$trusted_comment" = "trusted comment: berth $VERSION SHA256SUMS" ] ||
				die "the signature trusted comment does not match release $VERSION: do not install this"
			SIGNED=1
			info "SHA256SUMS signature verified (minisign)"
		elif [ "$REQUIRE_SIG" = 1 ]; then
			die "--require-signature: install minisign (https://jedisct1.github.io/minisign/) first"
		else
			info "note: minisign is not installed, so the signature was not checked (sha256 still is);"
			info "      from now on the panel verifies signatures itself before every self-update"
		fi
	elif [ "$REQUIRE_SIG" = 1 ]; then
		die "--require-signature: release $VERSION has no SHA256SUMS.minisig"
	else
		info "note: release $VERSION is not signed (no SHA256SUMS.minisig); checksums only"
	fi
	check_sum "$TARBALL" "$SRC_DIR/$TARBALL"
	info "$TARBALL sha256 ok"

	root="berth_${VERSION}_linux_$ARCH"
	X="$TMP/x"
	mkdir -p "$X"
	tar -xzf "$SRC_DIR/$TARBALL" -C "$X" "$root/berth-panel" "$root/berth-agent" \
		"$root/agent-binaries/berth-agent-linux-amd64" "$root/agent-binaries/berth-agent-linux-arm64" ||
		die "the archive lacks the expected files"
	X="$X/$root"
	for f in berth-panel berth-agent agent-binaries/berth-agent-linux-amd64 agent-binaries/berth-agent-linux-arm64; do
		[ -f "$X/$f" ] && [ ! -L "$X/$f" ] || die "archive entry $f is not a regular file"
	done
	# The archive holds the same bytes as the single binaries SHA256SUMS lists.
	check_sum "berth-panel-linux-$ARCH" "$X/berth-panel"
	check_sum "berth-agent-linux-$ARCH" "$X/berth-agent"
	check_sum berth-agent-linux-amd64 "$X/agent-binaries/berth-agent-linux-amd64"
	check_sum berth-agent-linux-arm64 "$X/agent-binaries/berth-agent-linux-arm64"
	# The on-demand build helper rides in the archive so the control node and new nodes get it
	# without an extra download. Optional: older archives lack it. Present ones must match
	# SHA256SUMS like every other file.
	HAVE_BUILDER=0
	tar -xzf "$SRC_DIR/$TARBALL" -C "$TMP/x" "$root/berth-builder" 2>/dev/null || true
	if [ -e "$X/berth-builder" ]; then
		[ -f "$X/berth-builder" ] && [ ! -L "$X/berth-builder" ] ||
			die "archive entry berth-builder is not a regular file"
		check_sum "berth-builder-linux-$ARCH" "$X/berth-builder"
		chmod 0755 "$X/berth-builder"
		HAVE_BUILDER=1
	fi
	for a in amd64 arm64; do
		tar -xzf "$SRC_DIR/$TARBALL" -C "$TMP/x" "$root/agent-binaries/berth-builder-linux-$a" 2>/dev/null || true
		[ -e "$X/agent-binaries/berth-builder-linux-$a" ] || continue
		[ -f "$X/agent-binaries/berth-builder-linux-$a" ] && [ ! -L "$X/agent-binaries/berth-builder-linux-$a" ] ||
			die "archive entry agent-binaries/berth-builder-linux-$a is not a regular file"
		check_sum "berth-builder-linux-$a" "$X/agent-binaries/berth-builder-linux-$a"
	done
	# The WAF plugins ride in the archive so the panel needs no release download to enable the CRS
	# engine (a candidate build or an air-gapped host has none). Optional: older archives lack
	# them. Present ones must match SHA256SUMS like every other file; the panel runs them only
	# inside the isolated WAF sandbox on ingress nodes, never here.
	HAVE_PLUGINS=0
	for a in amd64 arm64; do
		tar -xzf "$SRC_DIR/$TARBALL" -C "$TMP/x" "$root/plugins/berth-waf-linux-$a" 2>/dev/null || true
		[ -e "$X/plugins/berth-waf-linux-$a" ] || continue
		[ -f "$X/plugins/berth-waf-linux-$a" ] && [ ! -L "$X/plugins/berth-waf-linux-$a" ] ||
			die "archive entry plugins/berth-waf-linux-$a is not a regular file"
		check_sum "berth-waf-linux-$a" "$X/plugins/berth-waf-linux-$a"
		HAVE_PLUGINS=1
	done
	chmod 0755 "$X/berth-panel" "$X/berth-agent"
	info "binaries match SHA256SUMS"
	# Only now, after the checksums matched, the binaries run.
	got=$("$X/berth-panel" --version 2>/dev/null || true)
	[ "$got" = "$VERSION" ] || die "the panel binary reports version '$got', want $VERSION"
	got=$("$X/berth-agent" version 2>/dev/null || true)
	[ "$got" = "$VERSION" ] || die "the agent binary reports version '$got', want $VERSION"
	if [ "$HAVE_BUILDER" = 1 ]; then
		got=$("$X/berth-builder" version 2>/dev/null || true)
		[ "$got" = "$VERSION" ] || die "the builder binary reports version '$got', want $VERSION"
	fi
}

# ---------- install ----------

ensure_user() {
	if id "$SERVICE_USER" >/dev/null 2>&1; then
		return
	fi
	nologin=/usr/sbin/nologin
	[ -x "$nologin" ] || nologin=/sbin/nologin
	[ -x "$nologin" ] || nologin=/bin/false
	if command -v useradd >/dev/null 2>&1; then
		useradd --system --user-group --no-create-home --home-dir "$PANEL_DATA" --shell "$nologin" "$SERVICE_USER" ||
			die "could not create the $SERVICE_USER user"
	elif command -v adduser >/dev/null 2>&1; then
		addgroup -S "$SERVICE_USER" >/dev/null 2>&1 || true
		adduser -S -D -H -h "$PANEL_DATA" -s "$nologin" -G "$SERVICE_USER" "$SERVICE_USER" ||
			die "could not create the $SERVICE_USER user"
	else
		die "neither useradd nor adduser is available to create the $SERVICE_USER user"
	fi
	info "created system user $SERVICE_USER"
}

prepare_dirs() {
	mkdir -p "$DATA_DIR" "$PANEL_DATA" "$AGENT_DATA" "$PANEL_DIR" "$CONF_DIR" "$PANEL_DATA/agent-binaries" "$DYN_DIR"
	chmod 0755 "$DATA_DIR"
	chown "$SERVICE_USER:$SERVICE_USER" "$PANEL_DATA" "$PANEL_DIR" "$PANEL_DATA/agent-binaries"
	chmod 0700 "$PANEL_DATA"
	chmod 0755 "$PANEL_DIR" "$PANEL_DATA/agent-binaries"
	chown root:root "$AGENT_DATA" "$CONF_DIR"
	chmod 0700 "$AGENT_DATA" "$AGENT_DATA/traefik" "$DYN_DIR"
	chmod 0755 "$CONF_DIR"
}

backup_db() {
	[ -f "$PANEL_DATA/berth.db" ] && [ ! -L "$PANEL_DATA/berth.db" ] || return 0
	bdir="$PANEL_DATA/backups"
	[ ! -L "$bdir" ] || die "refusing to use symlinked backup directory $bdir"
	mkdir -p "$bdir"
	b="$bdir/install-pre-$VERSION-$(date -u +%Y%m%dT%H%M%SZ).db"
	tmp_b=$(mktemp "$bdir/.install-pre.XXXXXX")
	cp -P -p "$PANEL_DATA/berth.db" "$tmp_b"
	chown "$SERVICE_USER:$SERVICE_USER" "$bdir" "$tmp_b"
	chmod 0700 "$bdir"
	chmod 0600 "$tmp_b"
	mv -f "$tmp_b" "$b"
	if [ -f "$PANEL_DATA/berth.db-wal" ] && [ ! -L "$PANEL_DATA/berth.db-wal" ]; then
		tmp_wal=$(mktemp "$bdir/.install-pre-wal.XXXXXX")
		cp -P -p "$PANEL_DATA/berth.db-wal" "$tmp_wal"
		chown "$SERVICE_USER:$SERVICE_USER" "$tmp_wal"
		chmod 0600 "$tmp_wal"
		mv -f "$tmp_wal" "$b-wal"
	fi
	# Keep the newest 3 installer backups (the panel prunes its own pre-*.db separately).
	# shellcheck disable=SC2012 # names are ours: install-pre-<version>-<timestamp>.db
	ls -1t "$bdir"/install-pre-*.db 2>/dev/null | awk 'NR > 3' | while IFS= read -r old; do
		rm -f "$old" "$old-wal"
	done
	info "database backed up to $b"
}

run_panel_version_unprivileged() {
	[ -f "$PANEL_BIN" ] && [ ! -L "$PANEL_BIN" ] && [ -x "$PANEL_BIN" ] || return 0
	if id "$SERVICE_USER" >/dev/null 2>&1; then
		if command -v runuser >/dev/null 2>&1; then
			runuser -u "$SERVICE_USER" -- "$PANEL_BIN" --version 2>/dev/null || true
		elif command -v su >/dev/null 2>&1; then
			su -s /bin/sh "$SERVICE_USER" -c '"$1" --version' -- _ "$PANEL_BIN" 2>/dev/null || true
		fi
	fi
}

install_binaries() {
	step "Installing berth $VERSION"
	INSTALLED=''
	if [ -x "$PANEL_BIN" ] && [ ! -L "$PANEL_BIN" ]; then
		# PANEL_BIN is owned by SERVICE_USER for self-updates; never execute it as root.
		INSTALLED=$(run_panel_version_unprivileged)
		valid_version "$INSTALLED" || INSTALLED=''
	fi
	if [ -n "$INSTALLED" ] && [ "$INSTALLED" != "$VERSION" ]; then
		if [ "$(semver_cmp "$VERSION" "$INSTALLED")" = -1 ] && [ "$ALLOW_DOWNGRADE" = 0 ]; then
			die "$INSTALLED is installed and $VERSION is older; its database may not match. Pass --allow-downgrade to install it anyway (a backup is taken first)."
		fi
		info "upgrading from $INSTALLED"
	fi
	if [ -f "$PANEL_DATA/updates/pending.json" ]; then
		die "a panel self-update is in progress ($PANEL_DATA/updates/pending.json): start the panel (systemctl start berth-panel), wait a minute until it finishes or rolls back, then run this again"
	fi
	ensure_user
	prepare_dirs

	PANEL_CHANGED=0
	# AGENT_CHANGED: another binary. AGENT_RESTART: something only a new process picks up.
	AGENT_CHANGED=0
	AGENT_RESTART=0
	if [ -f "$PANEL_BIN" ] && [ "$(sha_of "$X/berth-panel")" = "$(sha_of "$PANEL_BIN")" ]; then
		:
	else
		if systemctl is-active --quiet berth-panel.service 2>/dev/null; then
			systemctl stop berth-panel.service
		fi
		backup_db
		install_binary "$X/berth-panel" "$PANEL_BIN" || true
		PANEL_CHANGED=1
	fi
	chown "$SERVICE_USER:$SERVICE_USER" "$PANEL_BIN"
	if [ -f "$PANEL_BIN.prev" ]; then
		chown "$SERVICE_USER:$SERVICE_USER" "$PANEL_BIN.prev"
	fi
	ln -sfn "$PANEL_BIN" "$PANEL_LINK"
	if install_binary "$X/berth-agent" "$AGENT_BIN"; then AGENT_CHANGED=1; fi
	if [ "$HAVE_BUILDER" = 1 ]; then
		if install_binary "$X/berth-builder" "$BUILDER_BIN"; then AGENT_CHANGED=1; fi
	fi
	for a in amd64 arm64; do
		install_file "$X/agent-binaries/berth-agent-linux-$a" "$PANEL_DATA/agent-binaries/berth-agent-linux-$a" 0755 || true
		chown "$SERVICE_USER:$SERVICE_USER" "$PANEL_DATA/agent-binaries/berth-agent-linux-$a"
		if [ -f "$X/agent-binaries/berth-builder-linux-$a" ]; then
			install_file "$X/agent-binaries/berth-builder-linux-$a" "$PANEL_DATA/agent-binaries/berth-builder-linux-$a" 0755 || true
			chown "$SERVICE_USER:$SERVICE_USER" "$PANEL_DATA/agent-binaries/berth-builder-linux-$a"
		else
			rm -f "$PANEL_DATA/agent-binaries/berth-builder-linux-$a"
		fi
	done
	# The bundled WAF plugins: one directory per version, so a panel rollback finds its own.
	# The version being replaced keeps its directory (the self-update does the same), and the
	# files are 0755 like the updater's.
	if [ "$HAVE_PLUGINS" = 1 ]; then
		bundled="$PANEL_DATA/plugins/bundled"
		mkdir -p "$bundled/$VERSION"
		for a in amd64 arm64; do
			[ -f "$X/plugins/berth-waf-linux-$a" ] || continue
			install_file "$X/plugins/berth-waf-linux-$a" "$bundled/$VERSION/berth-waf-linux-$a" 0755 || true
		done
		for d in "$bundled"/*; do
			[ -d "$d" ] || continue
			[ "${d##*/}" = "$VERSION" ] || [ "${d##*/}" = "$INSTALLED" ] || rm -rf "$d"
		done
		chown -R "$SERVICE_USER:$SERVICE_USER" "$PANEL_DATA/plugins"
		info "$bundled/$VERSION/ (WAF plugins bundled with this release)"
	fi
	info "$PANEL_BIN (owned by $SERVICE_USER, so the panel can update itself; $PANEL_LINK links to it)"
	info "$AGENT_BIN"
	if [ "$HAVE_BUILDER" = 1 ]; then info "$BUILDER_BIN"; fi
	info "$PANEL_DATA/agent-binaries/ (served to new nodes at /downloads/)"
}

# env_file PATH ARGS_KEY ARGS: rewrites the managed ARGS_KEY line and keeps every other line
# (the admin's extra flags and secrets). systemd reads it; no shell ever sources it.
env_file() {
	{
		echo "# Berth $3 settings, read by systemd (EnvironmentFile), never by a shell."
		echo "# install.sh rewrites $2 on every run (from $INSTALL_ENV); keep your own flags in"
		echo "# ${2%_ARGS}_EXTRA_ARGS and secrets (e.g. BERTH_SMTP_PASSWORD=...) on lines of their own."
		printf '%s=%s\n' "$2" "$4"
		if [ -f "$1" ]; then
			grep -v -e "^$2=" -e '^# Berth .* settings, read by systemd' -e '^# install.sh rewrites ' -e '^# BERTH_.*_EXTRA_ARGS and secrets' "$1" || true
		else
			printf '%s=\n' "${2%_ARGS}_EXTRA_ARGS"
		fi
	} | write_if_changed "$1" 0600
}

write_config() {
	step "Writing configuration and services"
	# install.env: the settings later runs start from.
	{
		echo "# Written by the Berth installer; later runs start from these values."
		printf 'DOMAIN=%s\nACME_EMAIL=%s\nBASE_DOMAIN=%s\nPUBLIC_IP=%s\nHTTP_ADDR=%s\nDATA_DIR=%s\nNO_TRAEFIK=%s\nNO_GVISOR=%s\n' \
			"$DOMAIN" "$ACME_EMAIL" "$BASE_DOMAIN" "$PUBLIC_IP" "$HTTP_ADDR" "$DATA_DIR" "$NO_TRAEFIK" "$NO_GVISOR"
		# How this installer installed runsc (removed again only by --uninstall --purge).
		printf 'GVISOR_SOURCE=%s\n' "$GVISOR_SOURCE"
	} | write_if_changed "$INSTALL_ENV" 0600 || true

	case "$PUBLIC_IP" in *:*) adv_ip="[$PUBLIC_IP]" ;; *) adv_ip=$PUBLIC_IP ;; esac
	adv="$adv_ip:$GRPC_PORT"
	if [ -n "$DOMAIN" ]; then
		adv="$DOMAIN:$GRPC_PORT"
	fi
	pargs="--data-dir $PANEL_DATA --http $HTTP_ADDR --grpc 0.0.0.0:$GRPC_PORT --advertise-grpc $adv --public-ip $PUBLIC_IP --agent-binaries $PANEL_DATA/agent-binaries"
	if [ -n "$DOMAIN" ]; then
		pargs="$pargs --panel-url https://$DOMAIN"
	fi
	if [ -n "$BASE_DOMAIN" ]; then
		pargs="$pargs --base-domain $BASE_DOMAIN"
	fi
	if [ -n "$ACME_EMAIL" ]; then
		pargs="$pargs --acme-email $ACME_EMAIL"
	fi
	if env_file "$PANEL_ENV" BERTH_PANEL_ARGS panel "$pargs"; then PANEL_CHANGED=1; fi

	aargs="run --panel 127.0.0.1:$GRPC_PORT --data-dir $AGENT_DATA --public-ip $PUBLIC_IP --traefik-api $TRAEFIK_API --traefik-metrics $TRAEFIK_METRICS --edge $EDGE_ADDR"
	if env_file "$AGENT_ENV" BERTH_AGENT_ARGS agent "$aargs"; then AGENT_RESTART=1; fi

	# The panel runs as its own user: it needs no root and no Docker for a single server (the
	# optional --registry is the only feature that talks to Docker; add the user to the docker
	# group for it). The sandbox leaves it write access to its data and binary directories only.
	if write_if_changed "$PANEL_UNIT" 0644 <<UNIT; then PANEL_CHANGED=1; fi
# Written by the Berth installer (rerunning it rewrites this file).
[Unit]
Description=Berth panel (control plane)
Documentation=https://github.com/$REPO
After=network-online.target
Wants=network-online.target
# A bad self-update rolls back after a few failed starts: never stop restarting.
StartLimitIntervalSec=0

[Service]
Type=simple
User=$SERVICE_USER
Group=$SERVICE_USER
EnvironmentFile=$PANEL_ENV
ExecStart=$PANEL_BIN \$BERTH_PANEL_ARGS \$BERTH_PANEL_EXTRA_ARGS
# A self-update replaces $PANEL_BIN and exits with status 75; Restart=always starts the new one.
Restart=always
RestartSec=2
TimeoutStopSec=60
LimitNOFILE=65536
UMask=0077
NoNewPrivileges=yes
CapabilityBoundingSet=
AmbientCapabilities=
ProtectSystem=strict
ReadWritePaths=$PANEL_DIR $PANEL_DATA
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
RestrictSUIDSGID=yes
RestrictRealtime=yes
RestrictNamespaces=yes
LockPersonality=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
SystemCallArchitectures=native

[Install]
WantedBy=multi-user.target
UNIT

	# The forwarder's data plane (ARCHITECTURE §11 "Dataplane process"): a unit of its own that
	# restarting or stopping the agent does not touch (no PartOf/BindsTo), so forwarded
	# connections outlive agent restarts. It is started, never restarted, here: the agent
	# re-executes it in place (handing its connections over) when its binary changed.
	write_if_changed "$DATAPLANE_UNIT" 0644 <<UNIT || true
# Written by the Berth agent or installer (the installer rewrites this file).
[Unit]
Description=Berth node dataplane (agent forwarder)
Documentation=https://github.com/$REPO
After=network-online.target docker.service
Wants=network-online.target
# Independent of berth-agent.service on purpose: an agent restart must not drop forwarded
# connections. The agent finds it on its control socket.
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart=$AGENT_BIN dataplane --data-dir $AGENT_DATA
# An upgrade re-executes the binary in place (same PID); a crash restarts it at once.
Restart=always
RestartSec=1
TimeoutStopSec=15
LimitNOFILE=1048576
NoNewPrivileges=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
UNIT

	# The agent needs root: Docker, iptables isolation rules, /etc/docker/certs.d, tailscale.
	if write_if_changed "$AGENT_UNIT" 0644 <<UNIT; then AGENT_RESTART=1; fi
# Written by the Berth installer (rerunning it rewrites this file).
[Unit]
Description=Berth node agent
Documentation=https://github.com/$REPO
After=network-online.target docker.service tailscaled.service berth-panel.service
Wants=network-online.target docker.service berth-dataplane.service
StartLimitIntervalSec=0

[Service]
Type=simple
EnvironmentFile=$AGENT_ENV
ExecStart=$AGENT_BIN \$BERTH_AGENT_ARGS \$BERTH_AGENT_EXTRA_ARGS
# A self-update replaces $AGENT_BIN and exits with status 75; Restart=always starts the new one.
Restart=always
RestartSec=2
TimeoutStopSec=30
LimitNOFILE=1048576
NoNewPrivileges=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
UNIT
	systemctl daemon-reload
	info "$PANEL_ENV, $AGENT_ENV (0600, root)"
	info "$PANEL_UNIT, $AGENT_UNIT, $DATAPLANE_UNIT"
}

setup_gvisor() {
	GV_NEW=0
	GV_READY=0
	if [ "$NO_GVISOR" = 1 ]; then
		step "Skipping gVisor (--no-gvisor): user containers use Docker's default runtime (runc)"
		return
	fi
	GV_AGENT=$AGENT_BIN
	gvisor_setup
	gv_ensure_docker || die "Docker is not running (systemctl status docker); fix it and rerun the installer"
	if [ -n "$GV_SOURCE" ]; then
		GVISOR_SOURCE=$GV_SOURCE
	fi
	# The agent looks for runsc when it starts.
	if [ "$GV_NEW" = 1 ]; then AGENT_RESTART=1; fi
}

start_traefik() {
	if [ "$NO_TRAEFIK" = 1 ]; then
		step "Skipping Traefik (--no-traefik)"
		info "point your Traefik's file provider at $DYN_DIR, API on $TRAEFIK_API, metrics on $TRAEFIK_METRICS"
		return
	fi
	step "Starting Traefik on ports 80/443"
	# http3 serves QUIC on UDP 443 (the same port as --entrypoints.websecure.address, so no
	# advertisedPort override is needed) and advertises it to clients via Alt-Svc; clients fall
	# back to HTTP/2 on their own when UDP 443 is not reachable (DEPLOYMENT.md).
	set -- --entrypoints.web.address=:80 \
		--entrypoints.websecure.address=:443 \
		--entrypoints.websecure.http3 \
		--api.insecure=true \
		--entrypoints.traefik.address=127.0.0.1:8082 \
		--metrics.prometheus=true \
		--metrics.prometheus.addrouterslabels=true \
		--entrypoints.metrics.address=127.0.0.1:8083 \
		--metrics.prometheus.entrypoint=metrics \
		--providers.file.directory="$DYN_DIR" \
		--providers.file.watch=true \
		--providers.providersThrottleDuration=200ms \
		--log.level=INFO
	# The agent writes this when the platform client-IP policy needs Traefik to trust a proxy
	# header it would otherwise strip (custom mode, X-Forwarded-For/X-Real-IP; WAF.md "Visitor
	# IP and Cloudflare"). Re-running the installer must keep that trust, not silently drop it.
	trust_file="$AGENT_DATA/traefik-trusted-proxies"
	trust_csv=''
	if [ -s "$trust_file" ]; then
		trust_csv=$(paste -sd, "$trust_file")
		set -- "$@" "--entrypoints.web.forwardedHeaders.trustedIPs=$trust_csv" "--entrypoints.websecure.forwardedHeaders.trustedIPs=$trust_csv"
	fi
	conf=$( { printf '%s\n' "$TRAEFIK_IMAGE" "$DYN_DIR" "$@"; [ -s "$trust_file" ] && cat "$trust_file"; } | sha256sum | cut -c 1-16)
	cur=$(docker container inspect -f '{{index .Config.Labels "berth.install.config"}} {{.State.Running}}' "$TRAEFIK_NAME" 2>/dev/null || true)
	if [ "$cur" = "$conf true" ]; then
		info "$TRAEFIK_NAME is running with this configuration"
		return
	fi
	if ! docker image inspect "$TRAEFIK_IMAGE" >/dev/null 2>&1; then
		docker pull --quiet "$TRAEFIK_IMAGE" >/dev/null || die "could not pull $TRAEFIK_IMAGE; the running Traefik, if any, was left alone"
	fi
	if docker container inspect "$TRAEFIK_NAME" >/dev/null 2>&1; then
		docker rm -f "$TRAEFIK_NAME" >/dev/null
	fi
	docker run -d --name "$TRAEFIK_NAME" --restart unless-stopped --network host \
		--label berth.system=traefik --label "berth.install.config=$conf" \
		--log-opt max-size=10m --log-opt max-file=3 \
		-v "$DYN_DIR:$DYN_DIR:ro" \
		"$TRAEFIK_IMAGE" "$@" >/dev/null || die "could not start Traefik ($TRAEFIK_IMAGE)"
	info "$TRAEFIK_NAME ($TRAEFIK_IMAGE)"
}

wait_panel() {
	i=0
	while [ "$i" -lt 90 ]; do
		if curl -fsS --noproxy '*' -m 3 -o "$TMP/setup.json" "$LOCAL_PANEL/api/v1/setup" 2>/dev/null; then
			return 0
		fi
		i=$((i + 1))
		sleep 1
	done
	journalctl -u berth-panel.service --no-pager -n 40 >&2 || true
	die "the panel did not answer on $LOCAL_PANEL within 90 s (journalctl -u berth-panel)"
}

start_panel() {
	step "Starting the panel"
	systemctl enable berth-panel.service >/dev/null 2>&1 || die "systemctl enable berth-panel failed"
	if [ "$PANEL_CHANGED" = 1 ] || ! systemctl is-active --quiet berth-panel.service; then
		# A fresh bootstrap token is written on start while no node exists.
		rm -f "$PANEL_DATA/bootstrap-join.env"
		systemctl restart berth-panel.service || die "systemctl restart berth-panel failed"
	fi
	wait_panel
	info "the panel answers on $LOCAL_PANEL"
}

# read_join FILE sets JOIN_TOKEN and JOIN_CA from the panel's bootstrap-join.env (parsed, not
# sourced).
read_join() {
	JOIN_TOKEN=''
	JOIN_CA=''
	while IFS= read -r line || [ -n "$line" ]; do
		case "$line" in
		BERTH_JOIN_TOKEN=*) JOIN_TOKEN=${line#*=} ;;
		BERTH_CA_SHA256=*) JOIN_CA=${line#*=} ;;
		esac
	done <"$1"
	case "$JOIN_TOKEN" in '' | *[!A-Za-z0-9_]*) return 1 ;; esac
	case "$JOIN_CA" in '' | *[!A-Fa-f0-9:]*) return 1 ;; esac
	return 0
}

enroll_agent() {
	step "Registering this server as the first node (ingress + worker)"
	if [ -f "$AGENT_DATA/node.json" ]; then
		info "already registered ($AGENT_DATA/node.json)"
		return
	fi
	f="$PANEL_DATA/bootstrap-join.env"
	i=0
	while [ ! -f "$f" ] && [ "$i" -lt 20 ]; do
		if [ "$i" = 3 ]; then
			# The panel writes it on start when it has no node yet.
			systemctl restart berth-panel.service
			wait_panel
		fi
		i=$((i + 1))
		sleep 1
	done
	[ -f "$f" ] || die "the panel already has nodes but this server's agent is not registered ($AGENT_DATA/node.json is missing). In the panel: Nodes → Add node (ingress), then run: BERTH_JOIN_TOKEN=<token> $AGENT_BIN enroll --panel 127.0.0.1:$GRPC_PORT --ca-sha256 <fingerprint> --data-dir $AGENT_DATA and run this installer again."
	read_join "$f" || die "malformed $f"
	# The token goes through the environment, not argv.
	BERTH_JOIN_TOKEN=$JOIN_TOKEN "$AGENT_BIN" enroll --panel "127.0.0.1:$GRPC_PORT" --ca-sha256 "$JOIN_CA" \
		--data-dir "$AGENT_DATA" >/dev/null || die "enrollment failed (journalctl -u berth-panel)"
	JOIN_TOKEN=''
	rm -f "$f"
	AGENT_RESTART=1
	info "registered as $(uname -n)"
}

# replace_agent has the running agent start the new binary in its own place, as an upgrade from
# the panel does: its listeners stay open, so requests wait instead of failing. It fails when
# the running agent or the new one does not know how, or does not do it in time.
replace_agent() {
	pid=$(systemctl show -p MainPID --value berth-agent.service)
	case "$pid" in '' | 0 | *[!0-9]*) return 1 ;; esac
	# SIGUSR2 ends an agent that does not know it.
	marker=BERTH_AGENT_REPLACES_ON_SIGUSR2
	grep -aq "$marker" "/proc/$pid/exe" 2>/dev/null && grep -aq "$marker" "$AGENT_BIN" || return 1
	kill -USR2 "$pid" || return 1
	i=0
	while [ "$i" -lt 20 ]; do
		sleep 1
		# The same process, now running the file on disk instead of the one that was replaced.
		if [ "/proc/$pid/exe" -ef "$AGENT_BIN" ]; then
			return 0
		fi
		i=$((i + 1))
	done
	return 1
}

start_agent() {
	step "Starting the agent"
	# Started, not restarted: a running dataplane keeps its forwarded connections.
	systemctl enable berth-dataplane.service >/dev/null 2>&1 || die "systemctl enable berth-dataplane failed"
	systemctl start berth-dataplane.service || die "systemctl start berth-dataplane failed"
	systemctl enable berth-agent.service >/dev/null 2>&1 || die "systemctl enable berth-agent failed"
	if ! systemctl is-active --quiet berth-agent.service || [ "$AGENT_RESTART" = 1 ] ||
		{ [ "$AGENT_CHANGED" = 1 ] && ! replace_agent; }; then
		systemctl restart berth-agent.service || die "systemctl restart berth-agent failed"
	fi
	# The panel pushes routes as soon as the agent is connected: Traefik's config file appearing
	# shows the whole chain works.
	i=0
	while [ "$i" -lt 45 ]; do
		if [ -f "$DYN_DIR/berth.yaml" ]; then
			info "connected; routes delivered to $DYN_DIR"
			return
		fi
		i=$((i + 1))
		sleep 1
	done
	systemctl is-active --quiet berth-agent.service || {
		journalctl -u berth-agent.service --no-pager -n 40 >&2 || true
		die "berth-agent is not running (journalctl -u berth-agent)"
	}
	warn "the agent runs but no routes arrived yet; check journalctl -u berth-agent -u berth-panel"
}

summary() {
	needs_setup=0
	if grep -q '"needs_setup": *true' "$TMP/setup.json" 2>/dev/null; then needs_setup=1; fi
	case "$PUBLIC_IP" in *:*) host="[$PUBLIC_IP]" ;; *) host=$PUBLIC_IP ;; esac
	ip_url="http://$host:$HTTP_PORT"
	case "$HTTP_HOST" in
	127.* | localhost | '[::1]') ip_url='' ;;
	# A specific --http address is where the panel listens: the public IP may not reach it.
	'' | 0.0.0.0 | '[::]' | '::') ;;
	*) ip_url="http://$HTTP_HOST:$HTTP_PORT" ;;
	esac
	printf '\n'
	if [ "$SIGNED" = 1 ]; then
		echo "Berth $VERSION is installed (release signature verified)."
	else
		echo "Berth $VERSION is installed (checksums verified; signature not checked)."
	fi
	echo
	if [ -n "$ip_url" ]; then
		echo "  Panel:      $ip_url"
	else
		echo "  Panel:      $LOCAL_PANEL (loopback only: ssh -L $HTTP_PORT:127.0.0.1:$HTTP_PORT root@<server>)"
	fi
	if [ -n "$DOMAIN" ]; then
		echo "              https://$DOMAIN once its DNS points here and the certificate is issued"
	fi
	if [ "$needs_setup" = 1 ]; then
		echo
		echo "  Next: open the panel now and create the first admin account. Until you do,"
		echo "  anyone who can reach port $HTTP_PORT can claim it."
	fi
	if [ -z "$DOMAIN" ]; then
		echo
		echo "  Then bind a domain: point its A/AAAA record at $PUBLIC_IP and set it in"
		echo "  Settings → Platform → Panel domain. The panel gets a Let's Encrypt certificate"
		echo "  through Traefik and switches to https://<domain>. Close port $HTTP_PORT in the firewall"
		echo "  afterwards (or rerun with --http 127.0.0.1:$HTTP_PORT)."
	fi
	echo
	if [ "$GV_READY" = 1 ]; then
		echo "  Sandbox:    user containers run in gVisor (runsc)"
	else
		echo "  Sandbox:    gVisor is not active; user containers use runc (see the warnings above)"
	fi
	echo "  Logs:       journalctl -u berth-panel -f     journalctl -u berth-agent -f"
	echo "              docker logs -f $TRAEFIK_NAME"
	echo "  Config:     $PANEL_ENV (add flags to BERTH_PANEL_EXTRA_ARGS), $AGENT_ENV"
	echo "              installer settings: $INSTALL_ENV"
	echo "  Data:       $PANEL_DATA (database, keys, CA), $AGENT_DATA"
	echo "  More nodes: Nodes → Add node in the panel (needs an https panel domain);"
	echo "              open port $GRPC_PORT/tcp to them."
	echo "  Upgrades:   from the panel's Updates page, or run this installer again."
	if [ -n "$INSTALLED" ] && [ "$INSTALLED" != "$VERSION" ]; then
		echo "              Other nodes keep $INSTALLED until you start their upgrade on the Updates page."
	fi
	echo "  Uninstall:  rerun with --uninstall (keeps data) or --uninstall --purge."
}

# ---------- uninstall ----------

uninstall() {
	[ "$(id -u)" = 0 ] || die "run as root"
	if [ "$PURGE" = 1 ]; then
		ask "Delete ALL Berth data ($DATA_DIR, $CONF_DIR) and every Berth app container, network and volume on this server?" ||
			die "aborted; nothing was changed"
	fi
	step "Stopping the services"
	for u in berth-agent.service berth-dataplane.service berth-panel.service; do
		systemctl disable --now "$u" >/dev/null 2>&1 || true
	done
	rm -f "$AGENT_UNIT" "$DATAPLANE_UNIT" "$PANEL_UNIT"
	systemctl daemon-reload >/dev/null 2>&1 || true
	info "berth-agent, berth-dataplane and berth-panel stopped and removed"
	if command -v docker >/dev/null 2>&1; then
		if [ "$(docker container inspect -f '{{index .Config.Labels "berth.system"}}' "$TRAEFIK_NAME" 2>/dev/null || true)" = traefik ]; then
			docker rm -f "$TRAEFIK_NAME" >/dev/null
			info "$TRAEFIK_NAME removed"
		fi
	fi
	if [ "$PURGE" = 1 ] && [ -x "$AGENT_BIN" ]; then
		if out=$("$AGENT_BIN" setup-runtime --remove --name runsc 2>&1); then
			info "/etc/docker/daemon.json: $out (backup kept next to it; Docker drops runsc at its next restart)"
		else
			warn "could not remove runsc from /etc/docker/daemon.json: $out"
		fi
		case "$GVISOR_SOURCE" in
		apt)
			DEBIAN_FRONTEND=noninteractive apt-get remove -y -qq runsc >/dev/null 2>&1 || true
			rm -f /etc/apt/sources.list.d/gvisor.list /usr/share/keyrings/gvisor-archive-keyring.gpg
			info "gVisor package removed"
			;;
		binary)
			rm -f /usr/local/bin/runsc /usr/local/bin/containerd-shim-runsc-v1
			rm -rf "$GV_DIR"
			info "gVisor ($GV_DIR) removed"
			;;
		esac
	fi
	step "Removing the binaries"
	rm -f "$PANEL_LINK" "$PANEL_BIN" "$PANEL_BIN.prev" "$AGENT_BIN" "$AGENT_BIN.prev" "$AGENT_BIN.new" \
		"$BUILDER_BIN" "$BUILDER_BIN.prev" "$BUILDER_BIN.new"
	rm -f "$PANEL_DIR"/.berth-panel.new-* "$AGENT_BIN".berth-new "$BUILDER_BIN".berth-new \
		/usr/local/bin/.berth-agent.new-* /usr/local/bin/.berth-builder.new-* 2>/dev/null || true
	rmdir "$PANEL_DIR" 2>/dev/null || true
	info "removed $PANEL_DIR, $AGENT_BIN, $BUILDER_BIN"
	if [ "$PURGE" = 0 ]; then
		echo
		echo "Berth is uninstalled. Kept: $DATA_DIR (data), $CONF_DIR (settings), gVisor and the"
		echo "app containers (they keep running, unreachable without Traefik). Running the"
		echo "installer again picks everything up; --uninstall --purge deletes it."
		return
	fi
	step "Purging data and app containers"
	if command -v docker >/dev/null 2>&1; then
		for f in label=berth.managed=1 label=berth.buildkit label=berth.system; do
			ids=$(docker ps -aq --filter "$f")
			for id in $ids; do docker rm -f "$id" >/dev/null 2>&1 || true; done
		done
		for f in label=berth.managed=1 label=berth.buildkit; do
			ids=$(docker network ls -q --filter "$f")
			for id in $ids; do docker network rm "$id" >/dev/null 2>&1 || true; done
			ids=$(docker volume ls -q --filter "$f")
			for id in $ids; do docker volume rm -f "$id" >/dev/null 2>&1 || true; done
		done
		info "containers, networks and volumes labelled by Berth removed"
	fi
	rm -rf "$DATA_DIR/panel" "$DATA_DIR/agent" "$CONF_DIR"
	rmdir "$DATA_DIR" 2>/dev/null || true
	if id "$SERVICE_USER" >/dev/null 2>&1; then
		if command -v userdel >/dev/null 2>&1; then
			userdel "$SERVICE_USER" >/dev/null 2>&1 || true
		elif command -v deluser >/dev/null 2>&1; then
			deluser "$SERVICE_USER" >/dev/null 2>&1 || true
		fi
	fi
	echo
	echo "Berth and all its data are removed. Docker itself, its images and the Docker"
	echo "certs.d entries were left in place."
}

# ---------- main ----------

main() {
	parse_args "$@"
	load_saved
	validate_settings
	if [ "$UNINSTALL" = 1 ]; then
		uninstall
		return
	fi
	TMP=$(mktemp -d)
	trap cleanup EXIT
	trap 'exit 130' INT TERM
	check_host
	step "Network"
	detect_public_ip
	if [ -n "$FROM_DIR" ]; then
		pick_from_dir
	else
		download_release
	fi
	verify_release
	install_binaries
	setup_gvisor
	write_config
	start_traefik
	start_panel
	enroll_agent
	start_agent
	summary
}

main "$@"
