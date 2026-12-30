package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Labels the agent owns. The panel sets the berth.org/project/env/service/deployment/instance
// labels; LabelInstance is what makes a container "managed".
const (
	LabelInstance  = "berth.instance"
	LabelManaged   = "berth.managed"
	LabelNoExec    = "berth.no_exec"    // set on managed infrastructure containers (e.g. DB proxies) that reject user terminals
	LabelRedactEnv = "berth.redact-env" // comma-separated env keys whose values are redacted from logs
	LabelFiles     = "berth.files"      // JSON array of RunContainer.files paths; their contents are redacted from logs
	LabelTest      = "berth.test"
	// LabelResolver marks a container created with the agent's DNS on its bridge gateway as
	// its first nameserver and search domain (ResolverAgent). The earlier "agent" value
	// still allowed Docker's proxy aliases to win, so it remains legacy during migration.
	LabelResolver = "berth.resolver"
	// LabelHealthcheck marks a container whose Docker HEALTHCHECK Berth set from
	// RunContainer.healthcheck_command (agent-owned). An image's own HEALTHCHECK, which the
	// user never configured in Berth, is never acted on.
	LabelHealthcheck = "berth.healthcheck"
	// LabelImageRef is the image reference the panel asked for (agent-owned): the container
	// may be created from the local id of a pinned platform image (findPinned), so this, not
	// Config.Image, names it (proxy_runtime reports it; node cleanup keeps by it).
	LabelImageRef   = "berth.image"
	ResolverAgent   = "agent-search"
	NetworkPrefix   = "berth-"
	RuntimeGVisor   = "runsc"
	defaultPids     = 2048
	defaultStopWait = 10
	maxStopWait     = 600 // the panel's limit for stop_grace_seconds
)

// systemEnv are injected by the panel and are not secret; redacting e.g. PORT=8080 would mask
// every port number in the logs.
var systemEnv = map[string]bool{
	"BERTH_SERVICE": true, "BERTH_ENVIRONMENT": true, "PORT": true, "PREVIEW_URL": true, "PR_NUMBER": true,
	// the service's public address, the same kind of value as PREVIEW_URL
	"BERTH_PUBLIC_URL": true,
	// an address, not a secret (the token, BERTH_CONFIG_TOKEN, is redacted)
	"BERTH_CONFIG_URL": true,
	// an address too; the enrollment request authenticates with BERTH_CONFIG_TOKEN
	"BERTH_ENROLL_URL": true,
	// a key prefix, not a secret (BERTH_KV_URL, which holds the password, is redacted)
	"BERTH_KV_PREFIX": true,
}

// droppedCaps are removed on top of Docker's default set: raw sockets (ARP/ICMP spoofing on the
// shared bridge) and device node creation have no place in a web workload.
var droppedCaps = []string{"NET_RAW", "MKNOD"}

var (
	volumeNameRE  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)
	networkNameRE = regexp.MustCompile(`^berth-[a-zA-Z0-9][a-zA-Z0-9_.-]{0,120}$`)
	containerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,200}$`)
	envKeyRE      = regexp.MustCompile(`^[^=,\x00]+$`)
)

// BridgePrefix starts the Linux interface name of every network EnsureNetwork creates, so the
// east-west isolation rules (internal/agent/eastwest) cover new networks with one wildcard,
// before any rewrite of the rules.
const BridgePrefix = "bth-"

// Sandbox network and bridge names. Sandboxes never share the bth- prefix with tenant apps so
// their traffic enters the dedicated BERTH-SBX-FWD / BERTH-SBX-IN chains.
const (
	SandboxBridgePrefix = "bsx-"
	SandboxNetworkName  = "berth-sandbox"
	SandboxBridgeName   = "bsx-egress"
)

// SandboxPerNetName returns the dedicated per-sandbox bridge network name used on Podman
// (where netavark ignores enable_icc=false on a shared bridge).
func SandboxPerNetName(sandboxID string) string {
	return SandboxNamePrefix + sandboxID
}

// SandboxPerBridgeName returns the Linux bridge interface name for a per-sandbox network
// ("bsx-" + 8 hex chars = 12 chars <= IFNAMSIZ-1, matching bsx-+ in iptables).
func SandboxPerBridgeName(network string) string {
	h := sha256.Sum256([]byte(network))
	return SandboxBridgePrefix + hex.EncodeToString(h[:])[:8]
}

// BridgeName is the interface name of a Berth network: BridgePrefix + 11 hex characters of the
// network name's SHA-256 (Linux allows 15 characters).
func BridgeName(network string) string {
	h := sha256.Sum256([]byte(network))
	return BridgePrefix + hex.EncodeToString(h[:])[:11]
}

// BridgeNameOption is the network option that names a bridge network's Linux interface.
const BridgeNameOption = "com.docker.network.bridge.name"

// NetworkBridge is the Linux interface of a bridge network as the engine reports it. Docker
// returns the option the network was created with, and names a network without one
// br-<id>. Podman honours the option at creation but its Docker-compatible API does not
// report it back, so there a Berth network's interface is the name it was created with,
// BridgeName(name) (or SandboxPerBridgeName for per-sandbox networks).
func NetworkBridge(podman bool, name, id string, options map[string]string) string {
	switch br := options[BridgeNameOption]; {
	case br != "":
		return br
	case name == SandboxNetworkName:
		return SandboxBridgeName
	case strings.HasPrefix(name, SandboxNamePrefix):
		return SandboxPerBridgeName(name)
	case podman:
		return BridgeName(name)
	case len(id) >= 12:
		return "br-" + id[:12]
	}
	return ""
}

// ContainerNetwork is the Berth network a container was created on. Docker reports it as the
// container's network mode; Podman reports "bridge" for every bridge network, so there it is
// the Berth network among the ones the container is attached to (a managed container is
// created on exactly one). attached lists those names; "" when there is none.
func ContainerNetwork(mode string, attached []string) string {
	if strings.HasPrefix(mode, NetworkPrefix) {
		return mode
	}
	found := ""
	for _, n := range attached {
		if strings.HasPrefix(n, NetworkPrefix) && (found == "" || n < found) {
			found = n
		}
	}
	return found
}

// ErrInvalid marks a request the agent refuses to run.
var ErrInvalid = errors.New("invalid request")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

func validateNetworkName(n string) error {
	if !networkNameRE.MatchString(n) {
		return invalid("network name must match berth-<id>")
	}
	return nil
}

// validateVolume accepts only named Docker volumes. Anything that could be read as a host path
// (slashes, dots, ~, drive letters) is rejected because Docker would bind-mount it.
func validateVolume(v *agentpb.VolumeMount) error {
	if !volumeNameRE.MatchString(v.GetName()) {
		return invalid("volume %q: only named volumes are allowed", v.GetName())
	}
	if strings.HasPrefix(v.GetName(), ".") || strings.Contains(v.GetName(), "..") {
		return invalid("volume %q: only named volumes are allowed", v.GetName())
	}
	p := v.GetMountPath()
	if !path.IsAbs(p) || path.Clean(p) != p || p == "/" || strings.ContainsAny(p, ":\x00") {
		return invalid("volume %q: mount path must be an absolute, clean path other than /", v.GetName())
	}
	return nil
}

// volumeIDRE is one org or service id of ownedVolumeRE's form (a service id may have a second
// part). volumeEnvIDRE also admits three-part environment ids (env_resources_prj_<id>). Ids
// never contain '-', so berth-<org>-<service>-<env>- is an exact prefix.
var (
	volumeIDRE    = regexp.MustCompile(`^[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?$`)
	volumeEnvIDRE = regexp.MustCompile(`^[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64}){0,2}$`)
)

// checkVolumeOwners enforces deny-by-default volume ownership for service instance containers:
// every volume mounted by a container with berth.service (or any mount carrying from_service)
// must match ownedVolumeRE and belong to the container's own org, service (or from_service),
// and environment (its berth.org, berth.service and berth.env labels). Even when shared via
// from_service, the org and environment are the container's, so a preview never mounts
// production's volume, and platform volumes (berth-buildkit-*, berth-registry-*) or foreign
// three-part env_resources_prj_* volumes are never mounted by a service container. A container
// without a service label and without from_service is not an instance of a service and is not
// checked here.
func checkVolumeOwners(req *agentpb.RunContainer) error {
	l := req.GetLabels()
	org, svc, env := strings.ToLower(l[LabelOrg]), strings.ToLower(l[LabelService]), strings.ToLower(l["berth.env"])
	for _, v := range req.GetVolumes() {
		from := strings.ToLower(v.GetFromService())
		if svc == "" && from == "" {
			continue
		}
		name := v.GetName()
		if !ownedVolumeRE.MatchString(name) {
			if from != "" {
				return invalid("volume %q: a volume shared from another service must be that service's Berth volume", name)
			}
			return invalid("volume %q: a service container may only mount its own service's Berth volumes (or shared volumes with from_service)", name)
		}
		owner := svc
		if from != "" {
			if !volumeIDRE.MatchString(from) {
				return invalid("volume %q: from_service must be a service id", name)
			}
			owner = from
		}
		if !volumeIDRE.MatchString(org) || !volumeIDRE.MatchString(owner) || !volumeEnvIDRE.MatchString(env) {
			return invalid("volume %q: the container's org, service and environment labels are needed to mount it", name)
		}
		if !strings.HasPrefix(name, "berth-"+org+"-"+owner+"-"+env+"-") {
			return invalid("volume %q belongs to another service, organization or environment: a container mounts its own service's volumes and the ones the panel shares with it (from_service)", name)
		}
	}
	return nil
}

func validateRun(req *agentpb.RunContainer) error {
	if req.GetInstanceId() == "" {
		return invalid("instance_id is required")
	}
	if !containerName.MatchString(req.GetName()) {
		return invalid("container name %q", req.GetName())
	}
	if err := checkImageRef(req.GetImage()); err != nil {
		return err
	}
	if !core.ValidRunUser(req.GetUser()) {
		return invalid("user must be uid[:gid] or user[:group]")
	}
	if n := req.GetNetwork(); n != "" {
		if err := validateNetworkName(n); err != nil {
			return err
		}
	} else if len(req.GetNetworkAliases()) > 0 {
		return invalid("network aliases need a network")
	}
	if p := req.GetContainerPort(); p < 0 || p > 65535 {
		return invalid("container port %d", p)
	}
	if req.GetCpuMilli() < 0 || req.GetMemoryMb() < 0 || req.GetCpuRequestMilli() < 0 {
		return invalid("negative resources")
	}
	if req.GetCpuRequestMilli() > req.GetCpuMilli() && req.GetCpuMilli() > 0 {
		return invalid("CPU reservation exceeds CPU limit")
	}
	if a := req.GetOomScoreAdj(); a < 0 || a > 1000 {
		return invalid("OOM score adjustment %d", a)
	}
	for k := range req.GetEnv() {
		if !envKeyRE.MatchString(k) {
			return invalid("env key %q", k)
		}
	}
	if v, ok := req.GetLabels()[LabelInstance]; ok && v != req.GetInstanceId() {
		return invalid("label %s does not match instance_id", LabelInstance)
	}
	seen := map[string]bool{}
	for _, v := range req.GetVolumes() {
		if err := validateVolume(v); err != nil {
			return err
		}
		if seen[v.GetMountPath()] {
			return invalid("duplicate mount path %q", v.GetMountPath())
		}
		seen[v.GetMountPath()] = true
	}
	if err := checkVolumeOwners(req); err != nil {
		return err
	}
	if len(req.GetExternalPorts()) > 0 {
		if req.GetNetwork() == "" {
			return invalid("external ports need a network")
		}
		if req.GetContainerPort() <= 0 {
			for _, e := range req.GetExternalPorts() {
				if e.GetProtocol() != "udp" {
					return invalid("external tcp ports need a container port")
				}
			}
		}
	}
	if err := validateExtraPorts(req); err != nil {
		return err
	}
	if err := validateFiles(req.GetFiles()); err != nil {
		return err
	}
	if err := validateHealthcheck(req); err != nil {
		return err
	}
	if err := validateConfigFiles(req); err != nil {
		return err
	}
	if err := validateEntrypoint(req); err != nil {
		return err
	}
	if len(req.GetFiles()) > 0 {
		for _, v := range req.GetVolumes() {
			p := v.GetMountPath()
			if p == FilesDir || strings.HasPrefix(FilesDir, p+"/") || strings.HasPrefix(p, FilesDir+"/") {
				return invalid("volumes must not overlap container TLS files")
			}
		}
	}
	return ValidateExternalPorts(req.GetExternalPorts())
}

// validateHealthcheck bounds the liveness argv. It is exec form, so its words are never
// interpreted by a shell; only size and NUL bytes need checking.
func validateHealthcheck(req *agentpb.RunContainer) error {
	cmd := req.GetHealthcheckCommand()
	if len(cmd) > 32 {
		return invalid("healthcheck command has %d arguments", len(cmd))
	}
	if len(cmd) > 0 && strings.TrimSpace(cmd[0]) == "" {
		return invalid("healthcheck command without a program")
	}
	for _, a := range cmd {
		if len(a) > 1024 || strings.ContainsRune(a, 0) {
			return invalid("healthcheck command argument")
		}
	}
	if req.GetHealthcheckIntervalSeconds() < 0 || req.GetHealthcheckTimeoutSeconds() < 0 || req.GetHealthcheckStartPeriodSeconds() < 0 {
		return invalid("negative healthcheck timing")
	}
	return nil
}

// healthcheck is the container's Docker HEALTHCHECK: exec form ("CMD"), never "CMD-SHELL", so
// the user's argv runs as given. nil keeps the image's own.
func healthcheck(req *agentpb.RunContainer) *container.HealthConfig {
	cmd := req.GetHealthcheckCommand()
	if len(cmd) == 0 {
		return nil
	}
	secs := func(v int32, def time.Duration) time.Duration {
		if v <= 0 {
			return def
		}
		return time.Duration(v) * time.Second
	}
	return &container.HealthConfig{
		Test:     append([]string{"CMD"}, cmd...),
		Interval: secs(req.GetHealthcheckIntervalSeconds(), 10*time.Second),
		Timeout:  secs(req.GetHealthcheckTimeoutSeconds(), 5*time.Second),
		Retries:  3,
		// Failures in the start period do not count against Retries; the panel sends its start
		// timeout, so a deploy waits exactly as long. Checks run every second meanwhile, then
		// every Interval (the panel sends at least 10 s).
		StartPeriod:   secs(req.GetHealthcheckStartPeriodSeconds(), 10*time.Second),
		StartInterval: time.Second,
	}
}

// redactEnvKeys excludes system variables and validated public diagnostic settings.
func redactEnvKeys(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k, v := range env {
		if !systemEnv[k] && !core.DeploymentVariable(k) && !core.PublicLogVariable(k, v) && !strings.Contains(k, ",") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// DefaultLogMaxBytes is a container's json-file log cap when the panel sends none.
const DefaultLogMaxBytes = 30 << 20

// logFiles is how many json-file files the cap is split over: Docker rotates whole files, so
// more files lose less history at each rotation.
const logFiles = 3

// logConfig caps the container's json-file log at maxBytes (DefaultLogMaxBytes when 0).
func logConfig(maxBytes int64) container.LogConfig {
	if maxBytes <= 0 {
		maxBytes = DefaultLogMaxBytes
	}
	kb := max(1, (maxBytes/logFiles+1023)/1024)
	return container.LogConfig{
		Type:   "json-file",
		Config: map[string]string{"max-size": strconv.FormatInt(kb, 10) + "k", "max-file": strconv.Itoa(logFiles)},
	}
}

// engineLogConfig rewrites the log settings createOptions chose for Docker into the engine's
// (engine.Kind.LogConfig).
func (r *Runtime) engineLogConfig(hc *container.HostConfig) {
	if hc != nil {
		hc.LogConfig = r.engine.EngineKind().LogConfig(hc.LogConfig)
	}
}

// createOptions translates a RunContainer into Docker create options. It is a pure function so
// the security-relevant settings are unit-tested without Docker.
func createOptions(req *agentpb.RunContainer, backendIP netip.Addr, runtime string) client.ContainerCreateOptions {
	labels := map[string]string{}
	maps.Copy(labels, req.GetLabels())
	labels[LabelInstance] = req.GetInstanceId()
	labels[LabelManaged] = "1"
	delete(labels, LabelExternal) // agent-owned: only external_ports below set it
	delete(labels, LabelResolver) // agent-owned: only withResolver sets it
	// Always set: Docker merges the image's labels into the container's, so an image LABEL
	// berth.healthcheck=1 would otherwise survive.
	labels[LabelHealthcheck] = "0"
	if len(req.GetHealthcheckCommand()) > 0 {
		labels[LabelHealthcheck] = "1"
	}
	labels[LabelImageRef] = req.GetImage()
	// Always set, for the same reason; empty means a container without names on its network.
	labels[LabelNetworkAliases] = strings.Join(req.GetNetworkAliases(), ",")
	delete(labels, LabelExtraPorts)
	if l := extraPortsLabel(req.GetExtraPorts()); l != "" {
		labels[LabelExtraPorts] = l
	}
	if ext := req.GetExternalPorts(); len(ext) > 0 {
		labels[LabelExternal] = externalLabel(ext)
	}
	if keys := redactEnvKeys(req.GetEnv()); len(keys) > 0 {
		labels[LabelRedactEnv] = strings.Join(keys, ",")
	}
	if fl := filesLabel(req.GetFiles()); fl != "" {
		labels[LabelFiles] = fl
	}

	env := make([]string, 0, len(req.GetEnv()))
	for k, v := range req.GetEnv() {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)

	pids := int64(defaultPids)
	// The engine's own wait, when no StopContainer says otherwise (host shutdown, docker stop).
	stopTimeout := defaultStopWait
	if g := int(req.GetStopGraceSeconds()); g > 0 {
		stopTimeout = min(g, maxStopWait)
	}
	cfg := &container.Config{
		Image:       req.GetImage(),
		Env:         env,
		Labels:      labels,
		StopTimeout: &stopTimeout,
	}
	if len(req.GetCommand()) > 0 {
		cfg.Cmd = append([]string(nil), req.GetCommand()...)
		if len(req.GetFiles()) > 0 || req.GetExecCommand() {
			// Proxies write complete configs; image bootstrap scripts would overwrite them, print
			// credential-bearing defaults or refuse to start. Execute the supplied binary directly.
			cfg.Entrypoint = []string{req.GetCommand()[0]}
			cfg.Cmd = append([]string(nil), req.GetCommand()[1:]...)
		}
	}

	if len(req.GetEntrypoint()) > 0 {
		// The service's own entrypoint; command (possibly none: the image's default command is
		// not inherited, as in Compose) is its arguments.
		cfg.Entrypoint = append([]string(nil), req.GetEntrypoint()...)
		cfg.Cmd = append([]string(nil), req.GetCommand()...)
	}

	cfg.Healthcheck = healthcheck(req)
	cfg.User = req.GetUser() // validated by validateRun; empty keeps the image's USER

	host := &container.HostConfig{
		LogConfig: logConfig(req.GetLogMaxBytes()),
		// on-failure (not unless-stopped) so a crash loop ends and the panel sees the instance die.
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyOnFailure, MaximumRetryCount: 5},
		CapDrop:       append([]string(nil), droppedCaps...),
		SecurityOpt:   []string{"no-new-privileges:true"},
		Privileged:    false,
		Runtime:       runtime,
		OomScoreAdj:   int(req.GetOomScoreAdj()),
		Resources: container.Resources{
			PidsLimit: &pids,
		},
	}
	if m := req.GetMemoryMb(); m > 0 {
		host.Memory = int64(m) << 20
		host.MemorySwap = host.Memory // no swap beyond the limit
	}
	if c := req.GetCpuMilli(); c > 0 {
		host.NanoCPUs = int64(c) * 1_000_000
	}
	if c := req.GetCpuRequestMilli(); c > 0 {
		host.CPUShares = max(2, min(262144, int64(c)*1024/1000))
	}
	host.ExtraHosts = databaseExtraHosts(req.GetDatabaseHosts())
	for _, v := range req.GetVolumes() {
		host.Mounts = append(host.Mounts, mount.Mount{Type: mount.TypeVolume, Source: v.GetName(), Target: v.GetMountPath()})
	}
	if p := req.GetContainerPort(); p > 0 {
		port, _ := network.PortFrom(uint16(p), network.TCP)
		cfg.ExposedPorts = network.PortSet{port: {}}
		// HostPort "" lets Docker pick a free port; it is read back after start.
		host.PortBindings = network.PortMap{port: {{HostIP: backendIP, HostPort: ""}}}
		for _, x := range req.GetExtraPorts() {
			xp, _ := network.PortFrom(uint16(x), network.TCP)
			cfg.ExposedPorts[xp] = struct{}{}
			host.PortBindings[xp] = []network.PortBinding{{HostIP: backendIP, HostPort: ""}}
		}
	}
	// External ports (databases and direct TCP/UDP public ports): published on every host address
	// (the unspecified HostIP: 0.0.0.0 and ::) at the fixed host port. The BERTH-EXTERNAL chains
	// (internal/agent/eastwest) filter sources and enforce optional UDP rate limits.
	for _, e := range req.GetExternalPorts() {
		proto := network.TCP
		if e.GetProtocol() == "udp" {
			proto = network.UDP
		}
		port, _ := network.PortFrom(uint16(e.GetContainerPort()), proto)
		if cfg.ExposedPorts == nil {
			cfg.ExposedPorts = network.PortSet{}
		}
		if host.PortBindings == nil {
			host.PortBindings = network.PortMap{}
		}
		cfg.ExposedPorts[port] = struct{}{}
		host.PortBindings[port] = append(host.PortBindings[port], network.PortBinding{HostPort: strconv.Itoa(int(e.GetHostPort()))})
	}
	var netCfg *network.NetworkingConfig
	if n := req.GetNetwork(); n != "" {
		host.NetworkMode = container.NetworkMode(n)
		netCfg = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
			n: {Aliases: append([]string(nil), req.GetNetworkAliases()...)},
		}}
	}
	return client.ContainerCreateOptions{Name: req.GetName(), Config: cfg, HostConfig: host, NetworkingConfig: netCfg}
}

// ContainerResolver is how a container on an environment network resolves names with the agent
// forwarder (eastwest.Manager.ContainerResolver).
type ContainerResolver struct {
	// Servers: the bridge gateway, where the agent's DNS answers, then fallback resolvers.
	Servers []netip.Addr
	// Search and Options make the agent's search candidates precede Docker's network aliases.
	// A failed candidate still allows local container and public names to resolve normally.
	Options []string
	Search  []string
}

// withResolver makes a container on an environment network resolve through the agent's DNS.
// Search candidates miss Docker's aliases and reach the gateway before clients can cache a
// retiring proxy IP. A container without a network or resolver keeps Docker's defaults.
func withResolver(opts *client.ContainerCreateOptions, rc *ContainerResolver) {
	if rc == nil || len(rc.Servers) == 0 || opts.HostConfig == nil || !strings.HasPrefix(string(opts.HostConfig.NetworkMode), NetworkPrefix) {
		return
	}
	opts.HostConfig.DNS = append([]netip.Addr(nil), rc.Servers...)
	opts.HostConfig.DNSSearch = append([]string(nil), rc.Search...)
	if len(rc.Options) > 0 {
		opts.HostConfig.DNSOptions = append([]string(nil), rc.Options...)
	}
	opts.Config.Labels[LabelResolver] = ResolverAgent
}

// backendAddr reads the published host port of containerPort from an inspect result. External
// ports (berth.external) are bound on every address and are never the backend address.
func backendAddr(ins container.InspectResponse, containerPort int32, backendIP netip.Addr) (string, bool) {
	if containerPort <= 0 || ins.NetworkSettings == nil {
		return "", containerPort <= 0
	}
	var ext map[string]bool
	if ins.Config != nil {
		ext = externalHostPorts(ins.Config.Labels)
	}
	port, _ := network.PortFrom(uint16(containerPort), network.TCP)
	for _, b := range ins.NetworkSettings.Ports[port] {
		if b.HostPort == "" || ext[b.HostPort] {
			continue
		}
		if b.HostIP.IsValid() && !b.HostIP.IsUnspecified() && b.HostIP != backendIP {
			continue
		}
		if _, err := strconv.Atoi(b.HostPort); err != nil {
			continue
		}
		return netip.AddrPortFrom(backendIP, mustPort(b.HostPort)).String(), true
	}
	return "", false
}

// anyBackendAddr is backendAddr for whichever container port is the backend one (the
// container's exposed ports: one backend port, plus external ones).
func anyBackendAddr(ins container.InspectResponse, backendIP netip.Addr) string {
	if ins.NetworkSettings == nil {
		return ""
	}
	ports := make([]network.Port, 0, len(ins.NetworkSettings.Ports))
	for p := range ins.NetworkSettings.Ports {
		if p.Proto() == network.TCP {
			ports = append(ports, p)
		}
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i].Num() < ports[j].Num() })
	var extra map[int32]bool
	if ins.Config != nil {
		extra = extraPortSet(ins.Config.Labels)
	}
	for _, p := range ports {
		if extra[int32(p.Num())] {
			continue
		}
		if a, ok := backendAddr(ins, int32(p.Num()), backendIP); ok && a != "" {
			return a
		}
	}
	return ""
}

func mustPort(s string) uint16 {
	n, _ := strconv.Atoi(s)
	return uint16(n)
}
