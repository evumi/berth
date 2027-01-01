// Package sandboxes orchestrates ephemeral isolated sandbox containers across worker nodes.
package sandboxes

import (
	"maps"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
)

var builtinTemplates = []core.SandboxTemplate{
	{
		Key:             "code-interpreter",
		Name:            "Code Interpreter (Python 3.12)",
		Description:     "Stateful Python 3.12 kernel with IPython, NumPy, Pandas, Matplotlib, and Pillow (works offline)",
		Category:        "agent",
		Image:           "ghcr.io/evumi/berth-sandbox-code-interpreter:latest",
		DefaultCPUMilli: 2000,
		DefaultMemoryMB: 2048,
		DefaultDiskMB:   1024,
	},
	{
		Key:                    "claude-code",
		Name:                   "Claude Code",
		Description:            "Anthropic Claude Code CLI with Git for isolated AI coding",
		Category:               "agent",
		Image:                  "docker/sandbox-templates:claude-code-minimal",
		DefaultCPUMilli:        2000,
		DefaultMemoryMB:        1024,
		DefaultDiskMB:          512,
		DefaultNetworkMode:     core.SandboxNetworkAllowlist,
		DefaultEgressAllowlist: []string{"api.anthropic.com", "github.com", "api.github.com", "registry.npmjs.org"},
		RecommendedEnvKeys:     []string{"ANTHROPIC_API_KEY"},
	},
	{
		Key:                    "codex",
		Name:                   "OpenAI Codex",
		Description:            "OpenAI Codex CLI with Node.js, Python 3, and Git",
		Category:               "agent",
		Image:                  "docker/sandbox-templates:codex",
		DefaultCPUMilli:        2000,
		DefaultMemoryMB:        1024,
		DefaultDiskMB:          512,
		DefaultNetworkMode:     core.SandboxNetworkAllowlist,
		DefaultEgressAllowlist: []string{"api.openai.com", "chatgpt.com", "github.com", "api.github.com", "registry.npmjs.org"},
		RecommendedEnvKeys:     []string{"OPENAI_API_KEY"},
	},
	bosunTemplate("bosun-claude-code", "Bosun + Claude Code", "Bosun machine running bosund with the Claude Code CLI", "ghcr.io/evumi/berth-sandbox-bosun-claude-code:latest"),
	bosunTemplate("bosun-codex", "Bosun + OpenAI Codex", "Bosun machine running bosund with the OpenAI Codex CLI", "ghcr.io/evumi/berth-sandbox-bosun-codex:latest"),
	{
		Key:             "alpine",
		Name:            "Alpine 3.21",
		Description:     "Minimal Alpine Linux container (~3.6 MB, fastest cold start)",
		Category:        "linux",
		Image:           "alpine:3.21",
		DefaultCPUMilli: core.DefaultSandboxCPUMilli,
		DefaultMemoryMB: core.DefaultSandboxMemoryMB,
		DefaultDiskMB:   core.DefaultSandboxDiskMB,
	},
	{
		Key:             "void",
		Name:            "Void Linux",
		Description:     "Minimal musl Void Linux (~19.5 MB) with xbps package manager",
		Category:        "linux",
		Image:           "ghcr.io/void-linux/void-musl:latest",
		DefaultCPUMilli: core.DefaultSandboxCPUMilli,
		DefaultMemoryMB: core.DefaultSandboxMemoryMB,
		DefaultDiskMB:   core.DefaultSandboxDiskMB,
	},
	{
		Key:             "debian",
		Name:            "Debian 12 Slim",
		Description:     "Minimal Debian Bookworm slim glibc Linux (~28 MB)",
		Category:        "linux",
		Image:           "debian:bookworm-slim",
		DefaultCPUMilli: core.DefaultSandboxCPUMilli,
		DefaultMemoryMB: core.DefaultSandboxMemoryMB,
		DefaultDiskMB:   core.DefaultSandboxDiskMB,
	},
	{
		Key:             "arch",
		Name:            "Arch Linux",
		Description:     "Minimal rolling Arch Linux base image with pacman",
		Category:        "linux",
		Image:           "archlinux:base",
		DefaultCPUMilli: core.DefaultSandboxCPUMilli,
		DefaultMemoryMB: core.DefaultSandboxMemoryMB,
		DefaultDiskMB:   core.DefaultSandboxDiskMB,
	},
	{
		Key:             "base",
		Name:            "Base (Ubuntu 24.04)",
		Description:     "General-purpose Ubuntu 24.04 Linux environment",
		Category:        "linux",
		Image:           "ubuntu:24.04",
		DefaultCPUMilli: core.DefaultSandboxCPUMilli,
		DefaultMemoryMB: core.DefaultSandboxMemoryMB,
		DefaultDiskMB:   core.DefaultSandboxDiskMB,
	},
	{
		Key:             "python",
		Name:            "Python 3.13",
		Description:     "Python 3.13 slim interpreter environment",
		Category:        "runtime",
		Image:           "python:3.13-slim",
		DefaultCPUMilli: core.DefaultSandboxCPUMilli,
		DefaultMemoryMB: core.DefaultSandboxMemoryMB,
		DefaultDiskMB:   core.DefaultSandboxDiskMB,
	},
	{
		Key:             "node",
		Name:            "Node.js 22",
		Description:     "Node.js 22 LTS slim runtime",
		Category:        "runtime",
		Image:           "node:22-slim",
		DefaultCPUMilli: core.DefaultSandboxCPUMilli,
		DefaultMemoryMB: core.DefaultSandboxMemoryMB,
		DefaultDiskMB:   core.DefaultSandboxDiskMB,
	},
	{
		Key:             "bun",
		Name:            "Bun",
		Description:     "Bun JavaScript and TypeScript runtime",
		Category:        "runtime",
		Image:           "oven/bun:1-slim",
		DefaultCPUMilli: core.DefaultSandboxCPUMilli,
		DefaultMemoryMB: core.DefaultSandboxMemoryMB,
		DefaultDiskMB:   core.DefaultSandboxDiskMB,
	},
	{
		Key:             "go",
		Name:            "Go 1.25",
		Description:     "Go 1.25 Alpine toolchain",
		Category:        "runtime",
		Image:           "golang:1.25-alpine",
		DefaultCPUMilli: core.DefaultSandboxCPUMilli,
		DefaultMemoryMB: core.DefaultSandboxMemoryMB,
		DefaultDiskMB:   core.DefaultSandboxDiskMB,
	},
	{
		Key:             "rust",
		Name:            "Rust 1.86",
		Description:     "Rust 1.86 slim toolchain",
		Category:        "runtime",
		Image:           "rust:1.86-slim",
		DefaultCPUMilli: core.DefaultSandboxCPUMilli,
		DefaultMemoryMB: core.DefaultSandboxMemoryMB,
		DefaultDiskMB:   core.DefaultSandboxDiskMB,
	},
}

// bosunTemplate is a long-running Bosun machine. bosund cannot use an HTTP proxy, so its network
// is internet rather than allowlist, and its programs are published for amd64 only.
func bosunTemplate(key, name, description, image string) core.SandboxTemplate {
	return core.SandboxTemplate{
		Key:                key,
		Name:               name,
		Description:        description,
		Category:           "agent",
		Image:              image,
		DefaultCPUMilli:    1000,
		DefaultMemoryMB:    2048,
		DefaultDiskMB:      10240,
		DefaultNetworkMode: core.SandboxNetworkInternet,
		// A machine's identity and workspace live in /home/user, so they must outlive a stop.
		DefaultStorageMode:   core.SandboxStorageVolume,
		DefaultLifecycleMode: core.SandboxLifecyclePersistent,
		Architectures:        []string{"amd64"},
		DefaultStartup: &core.SandboxStartupInput{
			Argv:    []string{"/usr/local/bin/bosun", "daemon"},
			Restart: core.SandboxRestartAlways,
		},
	}
}

// imageArchitectures returns the GOARCH names image is published for, or nil when any node may
// run it. It matches by repository, so a pinned tag or digest of a built-in image, also through a
// custom template, is placed like the template itself.
func imageArchitectures(image string) []string {
	repo := imageRepository(image)
	for _, tpl := range builtinTemplates {
		if len(tpl.Architectures) > 0 && imageRepository(tpl.Image) == repo {
			return tpl.Architectures
		}
	}
	return nil
}

func imageRepository(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndexByte(image, ':'); i > strings.LastIndexByte(image, '/') {
		image = image[:i]
	}
	return strings.ToLower(image)
}

func cloneBuiltinTemplate(t core.SandboxTemplate) core.SandboxTemplate {
	t.DefaultEgressAllowlist = slices.Clone(t.DefaultEgressAllowlist)
	t.RecommendedEnvKeys = slices.Clone(t.RecommendedEnvKeys)
	t.Architectures = slices.Clone(t.Architectures)
	if t.DefaultStartup != nil {
		st := *t.DefaultStartup
		st.Argv = slices.Clone(st.Argv)
		st.Env = maps.Clone(st.Env)
		t.DefaultStartup = &st
	}
	return t
}

// Templates returns a deep copy of the built-in sandbox runtime template catalog.
func Templates() []core.SandboxTemplate {
	out := make([]core.SandboxTemplate, len(builtinTemplates))
	for i, t := range builtinTemplates {
		out[i] = cloneBuiltinTemplate(t)
	}
	return out
}

// LookupTemplate finds a built-in template by key (case-insensitive).
func LookupTemplate(key string) (core.SandboxTemplate, bool) {
	k := strings.ToLower(strings.TrimSpace(key))
	for _, tpl := range builtinTemplates {
		if tpl.Key == k {
			return cloneBuiltinTemplate(tpl), true
		}
	}
	return core.SandboxTemplate{}, false
}

// imageNestsSandbox reports whether the image's agent runs its commands in a sandbox of its own
// (Codex with bubblewrap), which takes user namespaces. Only Berth's own Codex machine image gets
// them, and the agent grants them only under gVisor.
func imageNestsSandbox(image string) bool {
	tpl, ok := LookupTemplate("bosun-codex")
	return ok && imageRepository(image) == imageRepository(tpl.Image)
}
