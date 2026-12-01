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
