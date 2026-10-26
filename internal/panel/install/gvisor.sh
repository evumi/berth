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

GV_RELEASES='https://storage.googleapis.com/gvisor/releases'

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
	curl -fsSL --proto '=https' --tlsv1.2 https://gvisor.dev/archive.key -o "$TMP/gvisor.key" || return 1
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
	curl -fsSL --proto '=https' --tlsv1.2 -o "$TMP/gvisor.tar.bz2" "$gv_url" || return 1
	curl -fsSL --proto '=https' --tlsv1.2 -o "$TMP/gvisor.tar.bz2.sha512" "$gv_url.sha512" || return 1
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
	docker info >/dev/null 2>&1 && return 0
	systemctl reset-failed docker.service >/dev/null 2>&1 || true
	systemctl start docker.service >/dev/null 2>&1 || true
	gv_wait_docker
}

gv_wait_docker() {
	gv_i=0
	while [ "$gv_i" -lt 60 ]; do
		docker info >/dev/null 2>&1 && return 0
		gv_i=$((gv_i + 1))
		sleep 1
	done
	return 1
}

# gv_restart_docker: Docker loads new runtimes only on a restart, which restarts running
# containers unless live-restore is on. Asks when containers run; returns 1 when not restarted.
gv_restart_docker() {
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

gvisor_setup() {
	GV_SOURCE=''
	GV_READY=0
	GV_NEW=0
	step "gVisor sandbox for user containers (runsc)"
	if "$GV_AGENT" setup-runtime --check --name runsc >/dev/null 2>&1; then
		gv_bin=$(command -v runsc 2>/dev/null || true)
		info "Docker already has the runsc runtime${gv_bin:+ ($(gv_version "$gv_bin"))}"
		GV_READY=1
		return 0
	fi
	gv_bin=$(command -v runsc 2>/dev/null || true)
	if [ -z "$gv_bin" ]; then
		if gv_install_apt; then
			GV_SOURCE=apt
		elif gv_install_binary; then
			GV_SOURCE=binary
		else
			warn "could not install gVisor; user containers use Docker's default runtime (runc). Rerun the installer to retry."
			return 0
		fi
		gv_bin=$(command -v runsc 2>/dev/null || true)
		# Docker gets the real path: runsc finds gvisor-bin/ next to it.
		if [ "$GV_SOURCE" = binary ]; then gv_bin="$GV_DIR/runsc"; fi
		[ -n "$gv_bin" ] || {
			warn "runsc is not on PATH after installing it; containers use runc"
			return 0
		}
		info "installed gVisor $(gv_version "$gv_bin") ($GV_SOURCE: $gv_bin)"
	else
		info "found gVisor $(gv_version "$gv_bin") at $gv_bin"
	fi
	# Does this kernel run gVisor at all (nested virtualization, seccomp, ...)? Ask runsc itself
	# before Docker is touched.
	if ! "$gv_bin" --network=none 'do' /bin/true >/dev/null 2>&1; then
		warn "gVisor does not run on this machine (runsc do failed: kernel or virtualization limits); containers use runc. Docker was not changed."
		return 0
	fi
	if ! gv_out=$("$GV_AGENT" setup-runtime --name runsc --path "$gv_bin" 2>&1); then
		warn "could not add runsc to /etc/docker/daemon.json: $gv_out. Containers use runc; fix the file and rerun the installer."
		return 0
	fi
	info "/etc/docker/daemon.json: $gv_out"
	if ! gv_restart_docker; then
		warn "gVisor is installed and registered, but Docker has not loaded it yet. To finish: systemctl restart docker (restarts running containers), then systemctl restart berth-agent."
		return 0
	fi
	if ! "$GV_AGENT" setup-runtime --check --name runsc >/dev/null 2>&1; then
		warn "Docker restarted but does not list the runsc runtime (docker info); containers use runc"
		return 0
	fi
	if docker run --rm --runtime=runsc --network=none busybox:1.37 true >/dev/null 2>&1; then
		GV_READY=1
		GV_NEW=1
		info "Docker runs containers with runsc (smoke test passed)"
		return 0
	fi
	# Registered but broken would make every deploy fail: take it out again.
	warn "a test container failed under runsc; removing the runtime from Docker so containers use runc"
	"$GV_AGENT" setup-runtime --remove --name runsc >/dev/null 2>&1 || true
	gv_systemctl_restart_docker >/dev/null 2>&1 || true
	gv_wait_docker || true
	return 0
}
# ---- END gvisor ----
