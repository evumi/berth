// Package sandboxes orchestrates ephemeral isolated sandbox containers across worker nodes.
package sandboxes

import (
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

func cloneBuiltinTemplate(t core.SandboxTemplate) core.SandboxTemplate {
	t.DefaultEgressAllowlist = slices.Clone(t.DefaultEgressAllowlist)
	t.RecommendedEnvKeys = slices.Clone(t.RecommendedEnvKeys)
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
