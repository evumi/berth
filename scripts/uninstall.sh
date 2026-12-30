#!/usr/bin/env bash
# Berth uninstaller: removes Berth from one Linux server (a worker or ingress node, or the
# control node). Remove a node from the panel first, and uninstall the control node last
# (docs/UNINSTALL.md).
#
#   sudo bash uninstall.sh                     dry run: print what --keep-data would do
#   sudo bash uninstall.sh --yes               uninstall, keep data (the default mode)
#   sudo bash uninstall.sh --purge             dry run of a full purge
#   sudo bash uninstall.sh --purge --yes       delete everything Berth created, data included
#
# Nothing changes without --yes: the default is a dry run that prints every action.
# Only resources carrying Berth's labels or names are touched (docs/UNINSTALL.md lists them):
# containers, networks, volumes and images by label, unlabelled service volumes by Berth's
# name pattern, iptables chains named BERTH-*, the berth-vip dummy interface, the berth-*
# systemd units. Docker itself, other containers and other volumes are never touched.
# Docker is never restarted.
#
# On a node installed with --engine podman the same is done through podman (the engine is read
# from berth-agent.service, or given with --engine podman): Docker is not touched there.
#
# Values read from files are validated before use and always quoted; nothing is eval'ed.
# Everything that acts lives in main, called on the last line, so a truncated download does
# nothing.
set -euo pipefail

# Layout written by scripts/install.sh, the panel's node installer
# (internal/panel/install/install.sh.tmpl) and the agent (internal/agent).
PANEL_DIR='/opt/berth'
PANEL_BIN="$PANEL_DIR/berth-panel"
PANEL_LINK='/usr/local/bin/berth-panel'
AGENT_BIN='/usr/local/bin/berth-agent'
BUILDER_BIN='/usr/local/bin/berth-builder'
CONF_DIR='/etc/berth'
HOSTS_FILE='/etc/hosts'
INSTALL_ENV="$CONF_DIR/install.env"
PANEL_ENV="$CONF_DIR/panel.env"
AGENT_ENV="$CONF_DIR/agent.env"
UNIT_DIR='/etc/systemd/system'
# Stopped in this order: the agent first, so it cannot recreate what is removed after it.
# berth-podman-runsc.service exists on Podman nodes only; it is skipped where absent.
UNITS=(berth-agent.service berth-podman-runsc.service berth-dataplane.service berth-panel.service)
# Transient (systemd-run --collect) during a panel move: it can be stopped, not disabled.
MOVE_IN_UNIT='berth-panel-move-in.service'
# Transient too: an upgrade, rollback or set-up of the mesh's Headscale.
HEADSCALE_OP_UNIT='berth-headscale-op.service'

SERVICE_USER='berth'
DEFAULT_DATA_DIR='/var/lib/berth'
# gVisor as internal/panel/install/gvisor.sh installs it.
GV_DIR='/usr/local/lib/gvisor'
GV_APT_LIST='/etc/apt/sources.list.d/gvisor.list'
GV_APT_KEY='/usr/share/keyrings/gvisor-archive-keyring.gpg'
DOCKER_CERTS_DIR='/etc/docker/certs.d'
PODMAN_CERTS_DIR='/etc/containers/certs.d'
# Runtime drop-ins of `berth-agent setup-runtime` on a Podman node
# (internal/agent/engine/podmanconf.go).
PODMAN_CONF_DIR='/etc/containers/containers.conf.d'
# Subject of the panel CA (internal/panel/agentsrv/ca.go) that trust-registry copies to certs.d.
PANEL_CA_CN='Berth panel CA'
VIP_LINK='berth-vip'
WAF_CGROUP='/sys/fs/cgroup/berth-waf'
# The Headscale container; panel.env can give another name (discover_settings). An upgrade keeps
# the old version as <name>-prev, its copies in headscale-backups and its state in headscale-ops.
HEADSCALE_DEFAULT='berth-headscale'
HEADSCALE_NAME=$HEADSCALE_DEFAULT
# berth.headscale: created by Berth; berth.panel-move: recreated by a panel move, from an image
# id, so its image has no name to go by (internal/core/headscale.go).
HEADSCALE_FILTERS=(label=berth.headscale label=berth.panel-move)
# Where its data can be: always the default directory for what Berth and the guide set up
# (internal/panel/headscale), and the installer's --data-dir when that is another one.
HEADSCALE_ROOTS=("$DEFAULT_DATA_DIR")
# Chains of internal/agent/eastwest (iptables.go, external.go) and where they are jumped from.
FILTER_CHAINS=(BERTH-ISOLATION BERTH-ISOLATION-INPUT BERTH-ISO-FWD BERTH-ISO-IN BERTH-EXTERNAL BERTH-EXTERNAL-INPUT)
FILTER_JUMPS=(DOCKER-USER:BERTH-ISOLATION INPUT:BERTH-ISOLATION-INPUT DOCKER-USER:BERTH-EXTERNAL INPUT:BERTH-EXTERNAL-INPUT)
NAT_CHAIN='BERTH-VIP-DNAT'
# On Podman the forwarded-traffic chains live in the mangle table, jumped to from its FORWARD
# (internal/agent/engine FirewallHook).
MANGLE_CHAINS=(BERTH-ISOLATION BERTH-ISO-FWD BERTH-EXTERNAL)
MANGLE_JUMPS=(FORWARD:BERTH-ISOLATION FORWARD:BERTH-EXTERNAL)
# Docker labels (internal/agent/docker/spec.go, internal/agent/build/buildkitd.go,
# internal/panel/registry, internal/agent/volcopy).
CONTAINER_FILTERS=(label=berth.managed=1 label=berth.buildkit label=berth.system)
NETWORK_FILTERS=(label=berth.managed=1 label=berth.buildkit)
VOLUME_FILTERS=(label=berth.managed=1 label=berth.buildkit label=berth.system label=berth.volume-transfer)
IMAGE_FILTERS=(label=berth.org label=berth.system)
# Service volumes carry no label; their names are berth-<org>-<service>-<env>-<name>
# (internal/panel/deploy dockerVolumeName, matched like internal/agent/docker/cleanup.go).
SERVICE_VOLUME_RE='^berth-[a-z]+_[a-z0-9]{1,64}-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?-.+$'

# ---------- output ----------

step() { printf '\n==> %s\n' "$*"; }
info() { printf '    %s\n' "$*"; }
warn() { printf 'berth uninstall: warning: %s\n' "$*" >&2; }
die() {
	printf 'berth uninstall: error: %s\n' "$*" >&2
	exit 1
}

usage() {
	cat <<'USAGE'
usage: uninstall.sh [--keep-data | --purge] [--yes] [options]

Removes Berth from this server. Without --yes nothing is changed: every action is printed.

Modes:
  --keep-data              (default) stop and remove the Berth services, binaries, containers,
                           networks, iptables chains and the berth-vip interface. Keeps the
                           data and config directories, every volume, images, gVisor, the
                           Docker runtime entry, the registry CA trust and the mesh login, so
                           running the installer again picks everything up
  --purge                  everything --keep-data removes, plus the data and config
                           directories (database, keys, CA, node identity), Berth's volumes
                           and the images Berth built, gVisor and its runsc entry in
                           daemon.json when Berth installed them, the registry CA in certs.d,
                           (on a Podman node: Berth's containers.conf.d drop-in instead),
                           the berth-headscale container, the old version an upgrade kept
                           (berth-headscale-prev), its directories and backups: every other
                           node still in the mesh loses its control plane. Also the mesh login
                           (tailscale logout, only while tailscale is on the login server
                           recorded in <agent data>/mesh.json) and the installer's berth user.
                           Recovery material (/etc/berth/recovery, recovery-exports) is kept

Options:
  --yes, -y                apply the actions (default: dry run)
  --keep-runtime           with --purge: keep gVisor and the runsc entry in daemon.json
  --keep-mesh              with --purge: do not log this machine out of the mesh
  --data-dir DIR           installer data directory (default: from /etc/berth/install.env,
                           else /var/lib/berth)
  --agent-data-dir DIR     agent data directory (default: from the installed units)
  --engine ENGINE          docker or podman: the engine Berth's containers run on (default:
                           read from berth-agent.service; needed for a Podman node only when
                           that unit is already gone)
  -h, --help               this help
USAGE
}

# ---------- validation ----------

# valid_data_dir accepts a normalized absolute path that is not a system directory (the
# installers' rule), so a malformed or hostile setting can never point a purge at /.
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

# ---------- settings ----------

MODE='keep-data'
APPLY=0
KEEP_RUNTIME=0
KEEP_MESH=0
DATA_DIR=''
SET_DATA_DIR=0
AGENT_DATA=''
SET_AGENT_DATA=0
GVISOR_SOURCE=''
ENGINE=''
ENGINE_NAME='Docker'
CERTS_DIR=$DOCKER_CERTS_DIR

need_value() {
	[ "$2" -ge 2 ] || die "$1 needs a value"
}

parse_args() {
	while [ $# -gt 0 ]; do
		case "$1" in
		--keep-data) MODE='keep-data'; shift ;;
		--purge) MODE='purge'; shift ;;
		--yes | -y) APPLY=1; shift ;;
		--keep-runtime) KEEP_RUNTIME=1; shift ;;
		--keep-mesh) KEEP_MESH=1; shift ;;
		--data-dir) need_value "$1" $#; DATA_DIR=$2; SET_DATA_DIR=1; shift 2 ;;
		--data-dir=*) DATA_DIR=${1#*=}; SET_DATA_DIR=1; shift ;;
		--agent-data-dir) need_value "$1" $#; AGENT_DATA=$2; SET_AGENT_DATA=1; shift 2 ;;
		--agent-data-dir=*) AGENT_DATA=${1#*=}; SET_AGENT_DATA=1; shift ;;
		--engine) need_value "$1" $#; ENGINE=$2; shift 2 ;;
		--engine=*) ENGINE=${1#*=}; shift ;;
		-h | --help) usage; exit 0 ;;
		*) die "unknown argument: $1 (see --help)" ;;
		esac
	done
	if [ "$SET_DATA_DIR" = 1 ] && [ -z "$DATA_DIR" ]; then
		die "--data-dir needs a non-empty value"
	fi
	if [ "$SET_AGENT_DATA" = 1 ] && [ -z "$AGENT_DATA" ]; then
		die "--agent-data-dir needs a non-empty value"
	fi
	case "$ENGINE" in '' | docker | podman) ;; *) die "--engine must be docker or podman" ;; esac
}

# saved_value FILE KEY prints KEY's value from a KEY=value file (parsed, never sourced).
saved_value() {
	[ -r "$1" ] || return 0
	sed -n "s/^$2=//p" "$1" | tail -n 1
}

# flag_arg FLAG LINE prints the value after FLAG in a command line read from a file.
flag_arg() {
	local flag=$1 word prev='' words=()
	# read -a splits on blanks without glob expansion.
	read -r -a words <<<"$2" || true
	[ "${#words[@]}" -gt 0 ] || return 0
	for word in "${words[@]}"; do
		if [ "$prev" = "$flag" ]; then
			printf '%s\n' "$word"
			return 0
		fi
		case "$word" in "$flag"=*) printf '%s\n' "${word#*=}"; return 0 ;; esac
		prev=$word
	done
	return 0
}

data_dir_arg() { flag_arg --data-dir "$1"; }

# discover_headscale_name reads the container's name as the panel does: the flag, then the
# environment, then the default.
discover_headscale_name() {
	local name=''
	[ -r "$PANEL_ENV" ] || return 0
	name=$(flag_arg --headscale-container "$(saved_value "$PANEL_ENV" BERTH_PANEL_EXTRA_ARGS)")
	[ -n "$name" ] || name=$(flag_arg --headscale-container "$(saved_value "$PANEL_ENV" BERTH_PANEL_ARGS)")
	if [ -z "$name" ]; then
		name=$(saved_value "$PANEL_ENV" BERTH_HEADSCALE_CONTAINER)
		# systemd accepts a quoted value in an environment file.
		case "$name" in
		\"*\") name=${name#\"} name=${name%\"} ;;
		\'*\') name=${name#\'} name=${name%\'} ;;
		esac
	fi
	case "$name" in
	'') ;;
	[!A-Za-z0-9]* | *[!A-Za-z0-9_.-]*) warn "the Headscale container name in $PANEL_ENV is malformed; looking for $HEADSCALE_NAME" ;;
	*) HEADSCALE_NAME=$name ;;
	esac
}

discover_settings() {
	if [ "$SET_DATA_DIR" = 0 ]; then
		DATA_DIR=$(saved_value "$INSTALL_ENV" DATA_DIR)
	fi
	[ -n "$DATA_DIR" ] || DATA_DIR=$DEFAULT_DATA_DIR
	[ "$DATA_DIR" = "$DEFAULT_DATA_DIR" ] || HEADSCALE_ROOTS=("$DATA_DIR" "$DEFAULT_DATA_DIR")
	valid_data_dir "$DATA_DIR" || die "data directory must be a normalized absolute path that is not a system directory: $DATA_DIR"
	GVISOR_SOURCE=$(saved_value "$INSTALL_ENV" GVISOR_SOURCE)
	case "$GVISOR_SOURCE" in '' | apt | binary) ;; *) die "malformed GVISOR_SOURCE in $INSTALL_ENV" ;; esac

	PANEL_DATA=''
	if [ -r "$PANEL_ENV" ]; then
		# ExecStart passes BERTH_PANEL_ARGS, then BERTH_PANEL_EXTRA_ARGS; the later flag wins.
		PANEL_DATA=$(data_dir_arg "$(saved_value "$PANEL_ENV" BERTH_PANEL_EXTRA_ARGS)")
		[ -n "$PANEL_DATA" ] || PANEL_DATA=$(data_dir_arg "$(saved_value "$PANEL_ENV" BERTH_PANEL_ARGS)")
	fi
	[ -n "$PANEL_DATA" ] || PANEL_DATA="$DATA_DIR/panel"
	valid_data_dir "$PANEL_DATA" || die "panel data directory is not a safe path: $PANEL_DATA"
	discover_headscale_name

	if [ -z "$AGENT_DATA" ] && [ -r "$UNIT_DIR/berth-dataplane.service" ]; then
		AGENT_DATA=$(data_dir_arg "$(sed -n 's/^ExecStart=//p' "$UNIT_DIR/berth-dataplane.service" | tail -n 1)")
	fi
	if [ -z "$AGENT_DATA" ] && [ -r "$AGENT_ENV" ]; then
		AGENT_DATA=$(data_dir_arg "$(saved_value "$AGENT_ENV" BERTH_AGENT_EXTRA_ARGS)")
		[ -n "$AGENT_DATA" ] || AGENT_DATA=$(data_dir_arg "$(saved_value "$AGENT_ENV" BERTH_AGENT_ARGS)")
	fi
	if [ -z "$AGENT_DATA" ] && [ -r "$UNIT_DIR/berth-agent.service" ]; then
		AGENT_DATA=$(data_dir_arg "$(sed -n 's/^ExecStart=//p' "$UNIT_DIR/berth-agent.service" | tail -n 1)")
	fi
	[ -n "$AGENT_DATA" ] || AGENT_DATA="$DATA_DIR/agent"
	valid_data_dir "$AGENT_DATA" || die "agent data directory is not a safe path: $AGENT_DATA"

	if [ -z "$ENGINE" ]; then
		ENGINE=docker
		if grep -qs -e '--container-engine[ =]podman' "$UNIT_DIR/berth-agent.service" "$AGENT_ENV"; then
			ENGINE=podman
		fi
	fi
	if [ "$ENGINE" = podman ]; then
		ENGINE_NAME='Podman'
		CERTS_DIR=$PODMAN_CERTS_DIR
	fi

	# Host-wide steps (daemon.json, gVisor, tailscale logout, the berth user) run only where
	# Berth was installed, never on a machine that merely has a Docker or a tailnet.
	HAS_AGENT=0
	if [ -e "$UNIT_DIR/berth-agent.service" ] || [ -e "$AGENT_BIN" ] || [ -e "$BUILDER_BIN" ] || [ -e "$AGENT_DATA/node.json" ]; then
		HAS_AGENT=1
	fi
	HAS_PANEL=0
	if [ -e "$UNIT_DIR/berth-panel.service" ] || [ -e "$PANEL_BIN" ] || [ -e "$PANEL_DATA/berth.db" ] || [ -e "$INSTALL_ENV" ]; then
		HAS_PANEL=1
	fi
}

# ---------- actions ----------

ACTIONS=0
FOUND=0

# run prints a command and executes it with --yes. A failing command is reported, never fatal:
# the rest of the uninstall still runs.
run() {
	ACTIONS=$((ACTIONS + 1))
	if [ "$APPLY" = 1 ]; then
		printf '    + %s\n' "$(printf '%q ' "$@")"
		if ! "$@"; then
			warn "failed (continuing): $*"
		fi
	else
		printf '    would run: %s\n' "$(printf '%q ' "$@")"
	fi
}

has() { command -v "$1" >/dev/null 2>&1; }

IS_ROOT=0
HAVE_ENGINE=0
HAVE_SYSTEMD=0

check_host() {
	local os
	os=$(uname -s)
	[ "$(id -u)" = 0 ] && IS_ROOT=1
	if [ "$os" != Linux ]; then
		[ "$APPLY" = 0 ] || die "Berth runs on Linux; this is $os. Nothing was changed."
		warn "this is $os, not Linux: Berth is not installed here. Checking anyway (dry run)."
	fi
	if [ "$APPLY" = 1 ] && [ "$IS_ROOT" = 0 ]; then
		die "run as root (sudo) to apply; nothing was changed"
	fi
	if [ "$IS_ROOT" = 0 ]; then
		warn "not root: the dry run cannot see everything (iptables, root-owned files). Run it with sudo for a complete list."
	fi
	if has systemctl && [ -d /run/systemd/system ]; then
		HAVE_SYSTEMD=1
	fi
}

# check_engine runs after discover_settings, which knows the engine.
check_engine() {
	if has "$ENGINE" && "$ENGINE" info >/dev/null 2>&1; then
		HAVE_ENGINE=1
	elif has "$ENGINE"; then
		warn "$ENGINE_NAME is installed but not reachable: containers, networks and volumes are not checked"
	fi
}

# ---------- services ----------

stop_services() {
	step "systemd units"
	local u sock found=0
	if [ "$HAVE_SYSTEMD" = 1 ]; then
		if systemctl is-active --quiet "$MOVE_IN_UNIT" 2>/dev/null; then
			found=1
			run systemctl stop "$MOVE_IN_UNIT"
		fi
		for u in "${UNITS[@]}"; do
			if systemctl is-active --quiet "$u" 2>/dev/null || systemctl is-enabled --quiet "$u" 2>/dev/null; then
				found=1
				run systemctl disable --now "$u"
			fi
		done
		if systemctl is-active --quiet "$HEADSCALE_OP_UNIT" 2>/dev/null; then
			found=1
			if [ "$MODE" = purge ]; then
				run systemctl stop "$HEADSCALE_OP_UNIT"
			else
				info "left running: $HEADSCALE_OP_UNIT; stopping it halfway could leave Headscale down"
			fi
		fi
	fi
	for u in "${UNITS[@]}"; do
		if [ -e "$UNIT_DIR/$u" ]; then
			found=1
			run rm -f -- "$UNIT_DIR/$u"
		fi
		if [ -d "$UNIT_DIR/$u.d" ]; then
			found=1
			run rm -rf -- "$UNIT_DIR/$u.d"
		fi
	done
	# What the agent wrote for a mesh node's next boot (internal/agent/meshboot.go). The running
	# kernel keeps ip_nonlocal_bind until a reboot: something else may have set it too.
	for u in /etc/sysctl.d/60-berth-mesh.conf "$UNIT_DIR/docker.service.d/60-berth-mesh.conf"; do
		if [ -e "$u" ]; then
			found=1
			run rm -f -- "$u"
		fi
	done
	if [ -d "$UNIT_DIR/docker.service.d" ] && [ -z "$(ls -A "$UNIT_DIR/docker.service.d")" ]; then
		run rmdir -- "$UNIT_DIR/docker.service.d"
	fi
	# The gVisor API socket of a Podman node; systemd removes it with the service, this covers a crash.
	if [ "$ENGINE" = podman ] && [ -e /run/berth/podman-runsc.sock ]; then
		found=1
		run rm -f -- /run/berth/podman-runsc.sock
	fi
	# Stale builder IPC sockets if the agent or builder exited abruptly.
	for sock in "$AGENT_DATA"/run/builder-*.sock "$AGENT_DATA"/run/builder-cb-*.sock \
		"$AGENT_DATA/run/builder.sock" "$AGENT_DATA/run/builder-cb.sock"; do
		if [ -e "$sock" ] || [ -S "$sock" ]; then
			found=1
			run rm -f -- "$sock"
		fi
	done
	if [ "$found" = 1 ]; then
		FOUND=1
		if [ "$HAVE_SYSTEMD" = 1 ]; then
			run systemctl daemon-reload
		fi
	else
		info "no berth-agent, berth-dataplane or berth-panel unit"
	fi
}

# ---------- container engine ----------

# list_ids KIND FILTER... prints the unique IDs (or names, for volumes) the engine lists for
# any of the filters. Podman's CLI takes the same arguments.
list_ids() {
	local kind=$1 f
	shift
	for f in "$@"; do
		case "$kind" in
		container) "$ENGINE" ps -aq --no-trunc --filter "$f" ;;
		network) "$ENGINE" network ls -q --no-trunc --filter "$f" ;;
		volume) "$ENGINE" volume ls -q --filter "$f" ;;
		image) "$ENGINE" image ls -q --no-trunc --filter "$f" ;;
		esac
	done | sort -u
}

# What find_headscale found: the containers that are the mesh's Headscale (name and image), and
# why others were not taken for it. HS_LEFT=1: one may stay behind, so its data must too.
HS_NAMES=()
HS_IMAGES=()
HS_SKIPPED=()
HS_LEFT=0
HS_LEFT_WHY="a Headscale container was left alone or could not be checked and may still use it; once it is gone, delete this by hand"

# has_line TEXT LINE reports whether LINE is one of TEXT's lines.
has_line() {
	case $'\n'"$1"$'\n' in *$'\n'"$2"$'\n'*) return 0 ;; esac
	return 1
}

# find_headscale looks at the containers with Headscale's names, with a label Berth gives it, or
# with its host directories mounted. A label is proof. An image name is proof for the default
# names; under another name it can be a Headscale of the operator's own, so it must also use
# Berth's directories. It changes and prints nothing.
find_headscale() {
	HS_NAMES=() HS_IMAGES=() HS_SKIPPED=() HS_LEFT=0
	if [ "$HAVE_ENGINE" = 0 ] || ! "$ENGINE" info >/dev/null 2>&1; then
		# Installed but not answering: a container may be there.
		if has "$ENGINE"; then HS_LEFT=1; fi
		return 0
	fi
	local labelled users ref line id name image seen='' ours root mounts=()
	for root in "${HEADSCALE_ROOTS[@]}"; do mounts+=("volume=$root/headscale"); done
	labelled=$(list_ids container "${HEADSCALE_FILTERS[@]}" || true)
	users=$(list_ids container "volume=$CONF_DIR/headscale" "${mounts[@]}" || true)
	while IFS= read -r ref; do
		[ -n "$ref" ] || continue
		line=$("$ENGINE" container inspect -f '{{.Id}} {{.Name}} {{.Config.Image}}' "$ref" 2>/dev/null || true)
		[ -n "$line" ] || continue
		read -r id name image <<<"$line"
		name=${name#/}
		if has_line "$seen" "$id"; then continue; fi
		seen="$seen"$'\n'"$id"
		ours=0
		if has_line "$labelled" "$id"; then
			ours=1
		else
			case "$image" in
			headscale/headscale* | */headscale/headscale* | */juanfont/headscale*)
				case "$name" in
				"$HEADSCALE_DEFAULT" | "$HEADSCALE_DEFAULT-prev") ours=1 ;;
				*) if has_line "$users" "$id"; then ours=1; fi ;;
				esac
				[ "$ours" = 1 ] || HS_SKIPPED+=("$name ($image) does not use Berth's Headscale directories, so it may be one of your own; remove it by hand if not")
				;;
			*) HS_SKIPPED+=("$name runs $image and has no Berth label, so it is not known to be Headscale") ;;
			esac
		fi
		if [ "$ours" = 1 ]; then
			HS_NAMES+=("$name")
			HS_IMAGES+=("$image")
		else
			HS_LEFT=1
		fi
	done <<<"$HEADSCALE_NAME
$HEADSCALE_NAME-prev
$HEADSCALE_DEFAULT
$HEADSCALE_DEFAULT-prev
$labelled
$users"
}

# warn_mesh says what purging the mesh's Headscale does to the other nodes. The --yes run is the
# confirmation, so the dry run before it says the same.
warn_mesh() {
	[ "$MODE" = purge ] && [ "${#HS_NAMES[@]}" -gt 0 ] || return 0
	local out='' n limit=()
	if has timeout; then limit=(timeout 10); fi
	# The first one is the current container; an old version kept next to it is stopped.
	if out=$(${limit[@]+"${limit[@]}"} "$ENGINE" exec "${HS_NAMES[0]}" headscale nodes list --output json 2>/dev/null); then
		case "$out" in '[]' | null) return 0 ;; esac
		n=$(printf '%s\n' "$out" | { grep -o '"machine_key"' || true; } | wc -l | tr -d ' ')
		[ "$n" != 1 ] || return 0
		if [ "$n" -gt 1 ]; then
			warn "this machine runs the mesh's Headscale (${HS_NAMES[0]}) and $n nodes are registered with it. The others lose the mesh's control plane for good: they stop reaching each other and cannot rejoin. Remove them from the panel first (docs/UNINSTALL.md), or use --keep-data."
			return 0
		fi
	fi
	warn "this machine has the mesh's Headscale (${HS_NAMES[0]}). If other nodes still use it, they lose the mesh's control plane for good: they stop reaching each other and cannot rejoin. Remove them from the panel first (docs/UNINSTALL.md), or use --keep-data."
}

remove_containers() {
	step "$ENGINE_NAME containers"
	if [ "$HAVE_ENGINE" = 0 ]; then
		info "$ENGINE_NAME not available; skipped"
		return
	fi
	local id desc any=0
	while IFS= read -r id; do
		[ -n "$id" ] || continue
		any=1
		desc=$("$ENGINE" container inspect -f '{{.Name}} ({{.Config.Image}}) berth.system={{index .Config.Labels "berth.system"}}' "$id" 2>/dev/null || echo "$id")
		info "${desc#/}"
		run "$ENGINE" rm -f -- "$id"
	done < <(list_ids container "${CONTAINER_FILTERS[@]}")
	# Again: stop_services may have ended an upgrade that was renaming them.
	find_headscale
	local i name
	for ((i = 0; i < ${#HS_NAMES[@]}; i++)); do
		any=1
		name=${HS_NAMES[i]}
		if [ "$MODE" != purge ]; then
			info "kept: $name (${HS_IMAGES[i]}); --purge removes it"
			continue
		fi
		info "$name (${HS_IMAGES[i]})"
		run "$ENGINE" rm -f -- "$name"
		if [ "$APPLY" = 1 ] && "$ENGINE" container inspect "$name" >/dev/null 2>&1; then
			HS_LEFT=1
		fi
	done
	for ((i = 0; i < ${#HS_SKIPPED[@]}; i++)); do
		info "left alone: ${HS_SKIPPED[i]}"
	done
	if [ "$any" = 1 ]; then FOUND=1; else info "no container with a Berth label"; fi
}

remove_networks() {
	step "$ENGINE_NAME networks with Berth labels"
	[ "$HAVE_ENGINE" = 1 ] || { info "$ENGINE_NAME not available; skipped"; return; }
	local id name fmt any=0
	while IFS= read -r id; do
		[ -n "$id" ] || continue
		any=1
		# Podman has no bridge-name option: the interface is a field of its own.
		fmt='{{.Name}} bridge={{index .Options "com.docker.network.bridge.name"}}'
		[ "$ENGINE" != podman ] || fmt='{{.Name}} bridge={{.NetworkInterface}}'
		name=$("$ENGINE" network inspect -f "$fmt" "$id" 2>/dev/null || echo "$id")
		info "$name"
		run "$ENGINE" network rm -- "$id"
	done < <(list_ids network "${NETWORK_FILTERS[@]}")
	if [ "$any" = 1 ]; then FOUND=1; else info "no network with a Berth label"; fi
	# gvisor.sh's smoke test (berth-gvisor-<tmp> network, busybox image) cleans up after itself;
	# an interrupted install can leave the network behind. It has no label: listed, not removed.
	local leftover
	leftover=$("$ENGINE" network ls --format '{{.Name}}' | LC_ALL=C grep -E '^berth-gvisor-' | tr '\n' ' ' || true)
	[ -z "$leftover" ] || info "unlabelled gVisor probe networks (remove by hand with $ENGINE network rm): $leftover"
}

remove_volumes() {
	step "$ENGINE_NAME volumes"
	[ "$HAVE_ENGINE" = 1 ] || { info "$ENGINE_NAME not available; skipped"; return; }
	local v any=0
	while IFS= read -r v; do
		[ -n "$v" ] || continue
		any=1
		if [ "$MODE" = purge ]; then
			info "$v"
			run "$ENGINE" volume rm -- "$v"
		else
			info "kept: $v"
		fi
	done < <({ list_ids volume "${VOLUME_FILTERS[@]}"; "$ENGINE" volume ls -q | LC_ALL=C grep -E "$SERVICE_VOLUME_RE" || true; } | sort -u)
	if [ "$any" = 1 ]; then
		FOUND=1
		[ "$MODE" = purge ] || info "volumes hold application and database data; --purge deletes them"
	else
		info "no Berth volume"
	fi
}

remove_images() {
	step "$ENGINE_NAME images built or imported by Berth"
	[ "$HAVE_ENGINE" = 1 ] || { info "$ENGINE_NAME not available; skipped"; return; }
	local id tags tag any=0
	while IFS= read -r id; do
		[ -n "$id" ] || continue
		any=1
		tags=$("$ENGINE" image inspect -f '{{join .RepoTags ", "}}' "$id" 2>/dev/null || true)
		if [ "$MODE" = purge ]; then
			info "${tags:-$id}"
			# Each tag first (removing an ID with several tags would need -f), then the ID. No
			# -f anywhere: an image another container still uses stays.
			while IFS= read -r tag; do
				if [ -z "$tag" ] || [ "$tag" = '<none>:<none>' ]; then continue; fi
				run "$ENGINE" image rm -- "$tag"
			done < <("$ENGINE" image inspect -f '{{range .RepoTags}}{{println .}}{{end}}' "$id" 2>/dev/null || true)
			if [ "$APPLY" = 0 ] || "$ENGINE" image inspect "$id" >/dev/null 2>&1; then
				run "$ENGINE" image rm -- "$id"
			fi
		else
			info "kept: ${tags:-$id}"
		fi
	done < <(list_ids image "${IMAGE_FILTERS[@]}")
	if [ "$any" = 1 ]; then FOUND=1; else info "no image with a Berth label"; fi
	info "pulled images (traefik, registry, buildkit, haproxy, busybox from the gVisor check, app images) are not labelled and are left; see docs/UNINSTALL.md"
}

# ---------- host networking ----------

# ipt FAMILY ARGS... runs iptables or ip6tables with the xtables lock wait.
ipt() {
	local bin=iptables
	[ "$1" = 6 ] && bin=ip6tables
	shift
	"$bin" -w 5 "$@"
}

remove_iptables() {
	step "iptables chains and jumps"
	if [ "$IS_ROOT" = 0 ]; then
		info "needs root to read; would remove the jumps to and the chains ${FILTER_CHAINS[*]} $NAT_CHAIN"
		return
	fi
	local fam bin j from to c n any=0
	for fam in 4 6; do
		bin=iptables
		[ "$fam" = 6 ] && bin=ip6tables
		has "$bin" || continue
		for j in "${FILTER_JUMPS[@]}"; do
			from=${j%%:*}
			to=${j#*:}
			# A jump inserted twice (a race between two applies) is removed as often as it is
			# there; the bound stops a delete that keeps failing from looping forever.
			n=0
			while [ "$n" -lt 10 ] && ipt "$fam" -C "$from" -j "$to" >/dev/null 2>&1; do
				any=1
				n=$((n + 1))
				run "$bin" -w 5 -D "$from" -j "$to"
				[ "$APPLY" = 1 ] || break
			done
		done
		if [ "$fam" = 4 ]; then
			n=0
			while [ "$n" -lt 10 ] && ipt 4 -t nat -C PREROUTING -j "$NAT_CHAIN" >/dev/null 2>&1; do
				any=1
				n=$((n + 1))
				run iptables -w 5 -t nat -D PREROUTING -j "$NAT_CHAIN"
				[ "$APPLY" = 1 ] || break
			done
			if ipt 4 -t nat -n -L "$NAT_CHAIN" >/dev/null 2>&1; then
				any=1
				run iptables -w 5 -t nat -F "$NAT_CHAIN"
				run iptables -w 5 -t nat -X "$NAT_CHAIN"
			fi
		fi
		# Flush all first: BERTH-ISOLATION jumps to BERTH-ISO-FWD, and a referenced chain
		# cannot be deleted.
		for c in "${FILTER_CHAINS[@]}"; do
			if ipt "$fam" -n -L "$c" >/dev/null 2>&1; then
				any=1
				run "$bin" -w 5 -F "$c"
			fi
		done
		for c in "${FILTER_CHAINS[@]}"; do
			if ipt "$fam" -n -L "$c" >/dev/null 2>&1; then
				run "$bin" -w 5 -X "$c"
			fi
		done
		# Podman nodes: the same, for the chains kept in the mangle table.
		for j in "${MANGLE_JUMPS[@]}"; do
			from=${j%%:*}
			to=${j#*:}
			n=0
			while [ "$n" -lt 10 ] && ipt "$fam" -t mangle -C "$from" -j "$to" >/dev/null 2>&1; do
				any=1
				n=$((n + 1))
				run "$bin" -w 5 -t mangle -D "$from" -j "$to"
				[ "$APPLY" = 1 ] || break
			done
		done
		for c in "${MANGLE_CHAINS[@]}"; do
			if ipt "$fam" -t mangle -n -L "$c" >/dev/null 2>&1; then
				any=1
				run "$bin" -w 5 -t mangle -F "$c"
			fi
		done
		for c in "${MANGLE_CHAINS[@]}"; do
			if ipt "$fam" -t mangle -n -L "$c" >/dev/null 2>&1; then
				run "$bin" -w 5 -t mangle -X "$c"
			fi
		done
	done
	if [ "$any" = 1 ]; then FOUND=1; else info "no BERTH-* chain"; fi
}

remove_vip() {
	step "The $VIP_LINK interface"
	if ! has ip; then
		info "no ip command; skipped"
		return
	fi
	if ip -d link show dev "$VIP_LINK" 2>/dev/null | grep -qw dummy; then
		FOUND=1
		run ip link delete dev "$VIP_LINK"
	elif ip link show dev "$VIP_LINK" >/dev/null 2>&1; then
		warn "$VIP_LINK exists but is not a dummy interface; left alone"
	else
		info "no $VIP_LINK interface"
	fi
	if [ -d "$WAF_CGROUP" ]; then
		FOUND=1
		# rmdir: a cgroup directory goes only once no process is left in it.
		run rmdir -- "$WAF_CGROUP"
	fi
}

# ---------- runtime, mesh, trust ----------

remove_runtime() {
	step "gVisor (runsc) runtime"
	if [ "$HAS_AGENT" = 0 ] && [ "$HAS_PANEL" = 0 ]; then
		info "no Berth agent or panel here; $ENGINE_NAME's runtimes are left alone"
		return
	fi
	if [ "$MODE" != purge ] || [ "$KEEP_RUNTIME" = 1 ]; then
		if [ "$ENGINE" = podman ]; then
			info "kept: Berth's runtime drop-in in $PODMAN_CONF_DIR and gVisor"
		else
			info "kept: the runsc entry in /etc/docker/daemon.json and gVisor"
		fi
		return
	fi
	if [ "$HAVE_ENGINE" = 0 ]; then
		info "$ENGINE_NAME cannot be queried (which containers use runsc?); the runtime is left alone"
		return
	fi
	# Podman: the drop-ins are Berth's own files, whoever installed runsc.
	local f dropins=()
	if [ "$ENGINE" = podman ]; then
		for f in "$PODMAN_CONF_DIR"/50-berth-runtime-*.conf; do
			if [ -f "$f" ]; then dropins+=("$f"); fi
		done
	fi
	# Only a gVisor Berth installed: one recorded in install.env, or Berth's own binary layout.
	local berth_gv=0
	case "$GVISOR_SOURCE" in apt | binary) berth_gv=1 ;; esac
	if [ -d "$GV_DIR" ]; then berth_gv=1; fi
	if [ -L /usr/local/bin/runsc ]; then
		case "$(readlink -- /usr/local/bin/runsc)" in "$GV_DIR"/*) berth_gv=1 ;; esac
	fi
	if [ "$berth_gv" = 0 ] && [ "${#dropins[@]}" = 0 ]; then
		info "kept: runsc was not installed by Berth (no GVISOR_SOURCE, no $GV_DIR); daemon.json is left alone"
		return
	fi
	# Podman reports the runtime's path or name in .OCIRuntime; HostConfig.Runtime is always "oci".
	local id rt users='' fmt='{{.HostConfig.Runtime}} {{.Name}}'
	[ "$ENGINE" != podman ] || fmt='{{.OCIRuntime}} {{.Name}}'
	while IFS= read -r id; do
		[ -n "$id" ] || continue
		rt=$("$ENGINE" container inspect -f "$fmt" "$id" 2>/dev/null || true)
		case "$rt" in runsc\ * | */runsc\ *) users="$users ${rt#* }" ;; esac
	done < <("$ENGINE" ps -aq --no-trunc)
	if [ -n "$users" ] && [ "$APPLY" = 1 ]; then
		warn "containers that are not Berth's use runsc:$users. Kept gVisor and its registration in $ENGINE_NAME."
		return
	fi
	[ -z "$users" ] || info "note: containers other than Berth's use runsc:$users (checked again before applying)"
	if [ "$ENGINE" = podman ]; then
		if [ "${#dropins[@]}" -gt 0 ]; then
			FOUND=1
			run rm -f -- "${dropins[@]}"
			if [ "$HAVE_SYSTEMD" = 1 ]; then
				# podman.service only serves the API: restarting it stops no container.
				run systemctl restart podman.service
			fi
		fi
		if [ "$berth_gv" = 0 ]; then
			info "kept: runsc itself was not installed by Berth (no GVISOR_SOURCE, no $GV_DIR)"
			return
		fi
	elif [ -x "$AGENT_BIN" ]; then
		FOUND=1
		# The agent edits daemon.json through internal/agent/dockerconf and keeps daemon.json.bak.
		run "$AGENT_BIN" setup-runtime --remove --name runsc
		if [ "$HAVE_SYSTEMD" = 1 ]; then
			# A reload (SIGHUP) makes dockerd drop the runtime; running containers are untouched.
			run systemctl reload docker.service
			if [ "$APPLY" = 1 ]; then verify_runtime_absent; fi
		fi
	elif [ -f /etc/docker/daemon.json ] && grep -q '"runsc"' /etc/docker/daemon.json; then
		FOUND=1
		warn "berth-agent is gone, so the runsc entry in /etc/docker/daemon.json stays: remove it by hand, then systemctl reload docker (docs/UNINSTALL.md)"
	fi
	case "$GVISOR_SOURCE" in
	apt)
		FOUND=1
		run env DEBIAN_FRONTEND=noninteractive apt-get remove -y -qq runsc
		run rm -f -- "$GV_APT_LIST" "$GV_APT_KEY"
		;;
	*)
		if [ -d "$GV_DIR" ]; then
			FOUND=1
			local l
			for l in /usr/local/bin/runsc /usr/local/bin/containerd-shim-runsc-v1; do
				if [ -L "$l" ] && [ "$(readlink -- "$l")" = "$GV_DIR/${l##*/}" ]; then
					run rm -f -- "$l"
				fi
			done
			run rm -rf -- "$GV_DIR"
		elif [ -f "$GV_APT_LIST" ]; then
			info "kept: the gVisor apt package ($GV_APT_LIST); this script cannot tell whether Berth added it. Remove it with apt-get remove runsc if nothing else uses it"
		fi
		;;
	esac
}

# verify_runtime_absent waits for Docker to stop listing runsc after the reload, as
# install.sh's gv_restart_docker does for the opposite change. It never restarts Docker.
verify_runtime_absent() {
	local i=0 state
	while [ "$i" -lt 5 ]; do
		state=$(docker info --format '{{if index .Runtimes "runsc"}}present{{else}}absent{{end}}' 2>/dev/null || true)
		if [ "$state" = absent ]; then
			info "Docker no longer lists runsc; running containers were not restarted"
			return 0
		fi
		i=$((i + 1))
		sleep 1
	done
	warn "Docker still lists runsc after the reload. It drops it at its next restart; do not restart Docker just for this unless live-restore is on (docs/UNINSTALL.md 6.5)"
}

remove_registry_trust() {
	step "Registry CA in $CERTS_DIR"
	[ -d "$CERTS_DIR" ] || { info "no $CERTS_DIR"; return; }
	if ! has openssl; then
		info "no openssl to identify the Berth panel CA; check $CERTS_DIR/*/ca.crt by hand"
		return
	fi
	local f any=0
	for f in "$CERTS_DIR"/*/ca.crt; do
		[ -f "$f" ] || continue
		if openssl x509 -noout -subject -in "$f" 2>/dev/null | grep -q "CN *= *$PANEL_CA_CN"; then
			any=1
			if [ "$MODE" = purge ]; then
				run rm -f -- "$f"
				run rmdir -- "${f%/ca.crt}"
			else
				info "kept: $f"
			fi
		fi
	done
	if [ "$any" = 1 ]; then FOUND=1; else info "no Berth panel CA"; fi
}

leave_mesh() {
	step "Mesh (Tailscale logged in to Berth's Headscale)"
	if ! has tailscale; then
		info "no tailscale client"
		return
	fi
	if [ "$HAS_AGENT" = 0 ]; then
		info "no Berth agent here; tailscale is left alone"
		return
	fi
	# The agent records the login server it joined in mesh.json (internal/agent/meshnode.go).
	# Log out only while tailscale is still on exactly that server, never from a tailnet of the
	# operator's own.
	local state="$AGENT_DATA/mesh.json" want url
	if [ ! -f "$state" ]; then
		info "left alone: no $state, so Berth did not join this machine to a mesh"
		return
	fi
	want=$(sed -n 's/.*"login_server": *"\([^"]*\)".*/\1/p' "$state" | head -n 1 || true)
	url=$(tailscale debug prefs 2>/dev/null | sed -n 's/.*"ControlURL": *"\([^"]*\)".*/\1/p' | head -n 1 || true)
	if [ -z "$want" ] || [ -z "$url" ] || [ "${want%/}" != "${url%/}" ]; then
		info "left alone: tailscale's control server (${url:-unknown}) is not the login server Berth recorded (${want:-none})"
		return
	fi
	FOUND=1
	if [ "$MODE" != purge ] || [ "$KEEP_MESH" = 1 ]; then
		info "kept: logged in to $url"
		return
	fi
	info "logged in to $url"
	run tailscale logout
	info "the tailscale client itself was installed by you and is left installed"
}

# ---------- binaries and data ----------

remove_binaries() {
	step "Binaries"
	local f any=0
	for f in "$PANEL_LINK" "$PANEL_BIN" "$PANEL_BIN.prev" "$PANEL_BIN.berth-new" \
		"$AGENT_BIN" "$AGENT_BIN.prev" "$AGENT_BIN.new" "$AGENT_BIN.berth-new" \
		"$BUILDER_BIN" "$BUILDER_BIN.prev" "$BUILDER_BIN.new" "$BUILDER_BIN.berth-new" \
		"$PANEL_DIR"/.berth-panel.new-* /usr/local/bin/.berth-agent.new-* /usr/local/bin/.berth-builder.new-*; do
		if [ -e "$f" ] || [ -L "$f" ]; then
			any=1
			run rm -f -- "$f"
		fi
	done
	if [ -d "$PANEL_DIR" ]; then
		any=1
		run rmdir -- "$PANEL_DIR"
	fi
	if [ "$any" = 1 ]; then FOUND=1; else info "no Berth binary"; fi
}

# remove_dir DIR MARKER... removes DIR only when it holds every marker (files only Berth writes
# there), so a mistyped or reused path is never deleted. It also refuses a directory that holds
# recovery archives, is a config, binary or home directory, or equals or contains another data
# directory. A symlinked DIR loses the link only; its target is kept.
remove_dir() {
	local dir=$1 m other target
	shift
	[ -d "$dir" ] || return 0
	FOUND=1
	for m in "$@"; do
		if [ ! -f "$dir/$m" ]; then
			warn "$dir lacks $m (Berth's needs all of: $*), so it may not be Berth's; left alone"
			return 0
		fi
	done
	if [ "$MODE" != purge ]; then
		info "kept: $dir"
		return 0
	fi
	if [ -e "$dir/recovery-exports" ]; then
		warn "$dir holds recovery-exports; left alone. Copy the archives off this host, then delete it by hand"
		return 0
	fi
	case "$dir" in
	"$CONF_DIR" | "$CONF_DIR"/* | "$PANEL_DIR" | "$PANEL_DIR"/* | /home/* | /root | /root/*)
		warn "$dir is not a place Berth keeps data; left alone"
		return 0
		;;
	esac
	for other in "$PANEL_DATA" "$PANEL_DATA-standby" "$AGENT_DATA" "$DATA_DIR/headscale" "$DEFAULT_DATA_DIR/headscale"; do
		[ "$other" != "$dir" ] || continue
		case "$other" in
		"$dir"/*)
			warn "$dir contains another data directory ($other); left alone"
			return 0
			;;
		esac
	done
	if [ -L "$dir" ]; then
		target=$(readlink -- "$dir" || echo '?')
		run rm -f -- "$dir"
		info "$dir is a symlink: only the link goes; its target $target is kept (delete it by hand)"
		return 0
	fi
	run rm -rf -- "$dir"
}

# remove_user deletes the berth user only when it is the one the installer creates (home the
# panel data directory, no login shell), never an account that existed before.
remove_user() {
	local entry home shell
	if ! has getent; then
		warn "no getent to check the $SERVICE_USER user; kept it"
		return
	fi
	entry=$(getent passwd "$SERVICE_USER" || true)
	home=$(printf '%s\n' "$entry" | cut -d: -f6)
	shell=$(printf '%s\n' "$entry" | cut -d: -f7)
	case "$shell" in */nologin | */false) ;; *) shell='' ;; esac
	if [ -z "$entry" ] || [ "$home" != "$PANEL_DATA" ] || [ -z "$shell" ]; then
		warn "the $SERVICE_USER user (home ${home:-?}) is not the installer's system user (home $PANEL_DATA, nologin shell); kept it"
		return
	fi
	if has userdel; then
		run userdel -- "$SERVICE_USER"
	elif has deluser; then
		run deluser -- "$SERVICE_USER"
	fi
}

remove_data() {
	step "Data and configuration"
	if [ "$MODE" != purge ]; then
		info "--keep-data: nothing in this step is removed"
	fi
	if [ "$PANEL_DATA" = "$AGENT_DATA" ]; then
		warn "the panel and agent data directories are the same ($PANEL_DATA); left alone"
	else
		remove_dir "$PANEL_DATA" berth.db master.key
		remove_dir "$AGENT_DATA" node.json
	fi
	remove_dir "$PANEL_DATA-standby" berth.db master.key
	local root d keep_conf=''
	if [ "$MODE" = purge ] && [ "$HS_LEFT" = 1 ]; then keep_conf="$CONF_DIR/headscale"; fi
	for root in "${HEADSCALE_ROOTS[@]}"; do
		if [ -n "$keep_conf" ]; then
			for d in "$root/headscale" "$root/headscale-backups" "$root/headscale-ops"; do
				if [ -d "$d" ]; then
					FOUND=1
					info "kept: $d ($HS_LEFT_WHY)"
				fi
			done
			continue
		fi
		remove_dir "$root/headscale" db.sqlite noise_private.key
		# Only Berth writes these two, and their entries are named by time: no marker to ask for.
		remove_dir "$root/headscale-backups"
		remove_dir "$root/headscale-ops"
	done
	# A panel move maps the mesh's name to this machine: left behind, the machine could never
	# join a mesh of that name again.
	if [ "$MODE" = purge ] && [ "$HS_LEFT" != 1 ] && grep -q '# berth panel move ' "$HOSTS_FILE" 2>/dev/null; then
		FOUND=1
		run sed -i '/# berth panel move /d' "$HOSTS_FILE"
	fi
	if [ -d "$CONF_DIR" ]; then
		FOUND=1
		local f
		for f in "$CONF_DIR"/* "$CONF_DIR"/.[!.]*; do
			[ -e "$f" ] || [ -L "$f" ] || continue
			if [ "$f" = "$CONF_DIR/recovery" ]; then
				info "kept: $f (recovery key; copy it off this host, then delete it by hand)"
			elif [ "$f" = "$keep_conf" ]; then
				info "kept: $f ($HS_LEFT_WHY)"
			elif [ "$MODE" = purge ]; then
				run rm -rf -- "$f"
			else
				info "kept: $f"
			fi
		done
		if [ "$MODE" = purge ] && [ ! -d "$CONF_DIR/recovery" ] && { [ -z "$keep_conf" ] || [ ! -e "$keep_conf" ]; }; then
			run rmdir -- "$CONF_DIR"
		fi
	fi
	if [ -d "$DATA_DIR/recovery-exports" ]; then
		FOUND=1
		info "kept: $DATA_DIR/recovery-exports (control-plane archives; delete them by hand once copied off this host)"
	fi
	if [ "$MODE" = purge ] && [ -d "$DATA_DIR" ]; then
		# rmdir: only when nothing else is left in it.
		run rmdir --ignore-fail-on-non-empty -- "$DATA_DIR"
	fi
	if [ "$MODE" = purge ] && [ "$HAS_PANEL" = 1 ] && id "$SERVICE_USER" >/dev/null 2>&1; then
		FOUND=1
		remove_user
	fi
}

# ---------- summary ----------

summary() {
	echo
	if [ "$FOUND" = 0 ]; then
		echo "No Berth installation was found on this host; nothing to do."
		echo "Checked: the berth-* systemd units and binaries, $CONF_DIR, $DATA_DIR, $ENGINE_NAME"
		echo "resources with Berth labels, BERTH-* iptables chains and the $VIP_LINK interface."
		return
	fi
	if [ "$ACTIONS" = 0 ]; then
		echo "Nothing left to remove in $MODE mode; what is kept is listed above."
		return
	fi
	if [ "$APPLY" = 0 ]; then
		echo "Dry run ($MODE): $ACTIONS action(s) listed above; nothing was changed."
		echo "Run again with --yes to apply them."
		return
	fi
	if [ "$MODE" = purge ]; then
		echo "Berth was purged from this host. $ENGINE_NAME, pulled images and the tailscale client"
		echo "were left in place."
	else
		echo "Berth was uninstalled; data kept: $DATA_DIR, $CONF_DIR, $ENGINE_NAME volumes, images,"
		echo "gVisor and the mesh login. Running the installer again picks them up; redeploy"
		echo "services afterwards. --purge deletes the data."
	fi
	echo "Next: DNS records and certificates at your DNS provider, and checks that nothing is"
	echo "left (docs/UNINSTALL.md, \"Verify\")."
}

# ---------- main ----------

main() {
	parse_args "$@"
	check_host
	discover_settings
	check_engine
	if [ "$APPLY" = 1 ]; then
		echo "berth uninstall: mode $MODE, applying"
	else
		echo "berth uninstall: mode $MODE, dry run (nothing is changed without --yes)"
	fi
	echo "    data dir $DATA_DIR, panel data $PANEL_DATA, agent data $AGENT_DATA, engine $ENGINE"
	find_headscale
	warn_mesh
	stop_services
	remove_containers
	remove_networks
	remove_iptables
	remove_vip
	remove_volumes
	remove_images
	# Before remove_binaries: the agent binary edits daemon.json.
	remove_runtime
	remove_registry_trust
	leave_mesh
	remove_binaries
	remove_data
	summary
}

main "$@"
