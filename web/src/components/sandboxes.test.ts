import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'
import { qk } from '@/lib/queries'
import { sandboxTerminalUrl } from '@/lib/terminal'
import { isValidExtendTimeout } from './sandbox-common'
import { canListSandboxRegistryCredentials, looksLikeImageRef } from './sandbox-create-dialog'
import { resolveSandboxIconKind } from './sandbox-icons'
import { computeUsagePercent } from './sandbox-metrics'
import {
  applySavedFileState,
  createLatestRequestGate,
  decodeSandboxFileContent,
  isValidNewSandboxFilePath,
  type OpenSandboxFile,
} from './sandbox-files'
import { isSandboxTemplatesQueryKey } from './sandbox-platform-settings'
import { protectedPreviewUrl } from './sandbox-ports'

function readRelative(rel: string): string {
  return readFileSync(fileURLToPath(new URL(rel, import.meta.url)), 'utf8')
}

function toBase64(bytes: Uint8Array): string {
  return Buffer.from(bytes).toString('base64')
}

describe('Hard Rule 3: sandbox secrets never enter TanStack MutationCache (C6, C7)', () => {
  it('sandbox-ports does not wrap exposeSandboxPort in useMutation', () => {
    const src = readRelative('./sandbox-ports.tsx')
    expect(src).toContain('api.exposeSandboxPort(')
    // Only unexpose may use useMutation; exposeSandboxPort returns a one-time access_token.
    const mutationCalls = src.match(/useMutation\(\{[\s\S]*?\n  \}\)/g) ?? []
    expect(mutationCalls).toHaveLength(1)
    expect(mutationCalls[0]).toContain('api.unexposeSandboxPort')
    expect(mutationCalls[0]).not.toContain('api.exposeSandboxPort')
  })

  it('sandbox-create-dialog does not use useMutation for createSandbox (plaintext env) and clears egressSecretRows', () => {
    const src = readRelative('./sandbox-create-dialog.tsx')
    expect(src).toContain('api.createSandbox(')
    expect(src).not.toContain('useMutation')
    expect(src).not.toContain('header_prefix.trim()')
    const clearCalls = src.match(/setEgressSecretRows\(\[\]\)/g) ?? []
    expect(clearCalls.length).toBeGreaterThanOrEqual(5)
  })

  it('sandbox detail route does not wrap issueSandboxToken in useMutation (bst_v1 secret)', () => {
    const src = readRelative('../routes/o.$org.sandboxes.$sandbox.tsx')
    expect(src).toContain('api.issueSandboxToken(')
    const mutationCalls = src.match(/useMutation\(\{[\s\S]*?\n  \}\)/g) ?? []
    for (const call of mutationCalls) {
      expect(call).not.toContain('api.issueSandboxToken')
    }
  })

  it('sandbox-template-dialog does not use useMutation for template writes (plaintext env)', () => {
    const src = readRelative('./sandbox-template-dialog.tsx')
    expect(src).toContain('api.createSandboxTemplate(')
    expect(src).toContain('api.updateSandboxTemplate(')
    expect(src).not.toContain('useMutation')
  })
})

describe('Sandbox preview port one-time URL builder (H11)', () => {
  it('builds _berth_sandbox_token URL cleanly and rejects unsafe schemes', () => {
    expect(protectedPreviewUrl('https://demo-3000.preview.berth.dev', 'tok_abc+1/2=')).toBe(
      'https://demo-3000.preview.berth.dev/?_berth_sandbox_token=tok_abc%2B1%2F2%3D',
    )
    expect(protectedPreviewUrl('https://demo-3000.preview.berth.dev/', 'tok_123')).toBe(
      'https://demo-3000.preview.berth.dev/?_berth_sandbox_token=tok_123',
    )
    expect(protectedPreviewUrl('https://demo-3000.preview.berth.dev/app?foo=1', 'tok_123')).toBe(
      'https://demo-3000.preview.berth.dev/app?foo=1&_berth_sandbox_token=tok_123',
    )
    expect(protectedPreviewUrl('javascript:alert(1)', 'tok_123')).toBeUndefined()
    expect(protectedPreviewUrl('https://demo-3000.preview.berth.dev', '')).toBeUndefined()
  })
})

describe('Sandbox create dialog RBAC gating for registry credentials (M13)', () => {
  it('enables registry credentials lookup only for owners', () => {
    expect(canListSandboxRegistryCredentials('owner')).toBe(true)
    expect(canListSandboxRegistryCredentials('eng')).toBe(false)
    expect(canListSandboxRegistryCredentials('member')).toBe(false)
    expect(canListSandboxRegistryCredentials('qa')).toBe(false)
    expect(canListSandboxRegistryCredentials('viewer')).toBe(false)
  })
})

describe('Sandbox file editor binary & truncated decoding guards (H15)', () => {
  it('decodes valid UTF-8 base64 content including multi-byte characters', () => {
    const text = 'print("你好, world 🚀")\n'
    const encoded = toBase64(new TextEncoder().encode(text))
    expect(decodeSandboxFileContent(encoded, 'base64', false)).toEqual({ text, binary: false })
  })

  it('flags files containing NUL bytes as binary', () => {
    const bytes = new Uint8Array([0x7f, 0x45, 0x4c, 0x46, 0x00, 0x01])
    expect(decodeSandboxFileContent(toBase64(bytes), 'base64', false)).toEqual({ text: '', binary: true })
    expect(decodeSandboxFileContent('hello\u0000world', 'utf8', false)).toEqual({ text: '', binary: true })
  })

  it('flags invalid UTF-8 byte sequences as binary', () => {
    const invalid = new Uint8Array([0xff, 0xfe, 0xfd, 0x80])
    expect(decodeSandboxFileContent(toBase64(invalid), 'base64', false)).toEqual({ text: '', binary: true })
    expect(decodeSandboxFileContent(toBase64(invalid), 'base64', true)).toEqual({ text: '', binary: true })
    expect(decodeSandboxFileContent('!!!not-valid-base64!!!', 'base64', false)).toEqual({ text: '', binary: true })
  })

  it('tolerates a trailing split multi-byte UTF-8 sequence only when truncated=true', () => {
    // "你好" = [0xe4, 0xbd, 0xa0, 0xe5, 0xa5, 0xbd]; cut after first 2 bytes of "好".
    const full = new TextEncoder().encode('你好')
    const cut = full.subarray(0, 5)
    expect(decodeSandboxFileContent(toBase64(cut), 'base64', false)).toEqual({ text: '', binary: true })
    expect(decodeSandboxFileContent(toBase64(cut), 'base64', true)).toEqual({ text: '你', binary: false })
  })
})

describe('Sandbox file browser/editor race protection (H16)', () => {
  it('aborts and discards stale file reads when a newer click or cancel occurs', () => {
    const gate = createLatestRequestGate()
    const slow = gate.begin()
    expect(gate.isCurrent(slow.id, slow.signal)).toBe(true)

    const fast = gate.begin()
    expect(slow.signal.aborted).toBe(true)
    expect(gate.isCurrent(slow.id, slow.signal)).toBe(false)
    expect(gate.finish(slow.id, slow.signal)).toBe(false)

    expect(fast.signal.aborted).toBe(false)
    expect(gate.isCurrent(fast.id, fast.signal)).toBe(true)

    // Unmount or directory navigation cancels the active read too.
    gate.cancel()
    expect(fast.signal.aborted).toBe(true)
    expect(gate.isCurrent(fast.id, fast.signal)).toBe(false)
    expect(gate.finish(fast.id, fast.signal)).toBe(false)
  })

  it('preserves keystrokes typed while a save is in flight and ignores saves from another file', () => {
    const current: OpenSandboxFile = {
      path: '/home/user/main.py',
      original: 'v0',
      draft: 'v2-typed-during-save',
      size: 2,
      truncated: false,
      binary: false,
    }
    const updated = applySavedFileState(current, '/home/user/main.py', 'v1-submitted', 12)
    expect(updated).not.toBeNull()
    expect(updated!.original).toBe('v1-submitted')
    expect(updated!.draft).toBe('v2-typed-during-save')
    expect(updated!.draft !== updated!.original).toBe(true)
    expect(updated!.size).toBe(12)

    // Saving a previously open file must never touch the currently open file.
    const untouched = applySavedFileState(current, '/home/user/other.py', 'other', 5)
    expect(untouched).toBe(current)
  })
})

describe('Sandbox Ghostty PTY terminal parity & retention hint placement', () => {
  it('builds sandboxTerminalUrl matching service terminal query parameters', () => {
    expect(
      sandboxTerminalUrl('org_1', 'sbx_abc', { cols: 120, rows: 36, shell: 'bash' }, { protocol: 'https:', host: 'berth.test' }),
    ).toBe('wss://berth.test/api/v1/orgs/org_1/sandboxes/sbx_abc/terminal?cols=120&rows=36&shell=bash')
    expect(
      sandboxTerminalUrl('org_1', 'sbx_abc', { cols: 999, rows: 0 }, { protocol: 'http:', host: 'localhost:8080' }),
    ).toBe('ws://localhost:8080/api/v1/orgs/org_1/sandboxes/sbx_abc/terminal?cols=500&rows=24')
  })

  it('uses the same Ghostty @wterm/react terminal and keys detail panels by sandbox ID', () => {
    const detailSrc = readRelative('../routes/o.$org.sandboxes.$sandbox.tsx')
    expect(detailSrc).toMatch(/<SandboxFilesPanel[\s\S]*?key=\{sbx\.id\}/)
    expect(detailSrc).toMatch(/<SandboxConsolePanel[\s\S]*?key=\{sbx\.id\}/)
    expect(detailSrc).toMatch(/<SandboxPortsPanel[\s\S]*?key=\{sbx\.id\}/)

    const consoleSrc = readRelative('./sandbox-console.tsx')
    expect(consoleSrc).toContain("from '@wterm/react'")
    expect(consoleSrc).toContain('loadTerminalCore')
    expect(consoleSrc).toContain('openSandboxTerminal')
    expect(consoleSrc).toContain('berth-tty')
  })

  it('shows the retention note inside SandboxCreateDialog instead of the sandboxes list footer', () => {
    const listSrc = readRelative('../routes/o.$org.sandboxes.index.tsx')
    const dialogSrc = readRelative('./sandbox-create-dialog.tsx')
    expect(listSrc).not.toContain('st.retentionNote')
    expect(dialogSrc).toContain('st.retentionNote')
  })
})

describe('Sandbox polish validators and platform settings cache invalidation (L4)', () => {
  it('validates new file paths including trailing-slash guard', () => {
    expect(isValidNewSandboxFilePath('/home/user/script.py')).toBe(true)
    expect(isValidNewSandboxFilePath('  /tmp/a.txt  ')).toBe(true)
    expect(isValidNewSandboxFilePath('/')).toBe(false)
    expect(isValidNewSandboxFilePath('/home/user/')).toBe(false)
    expect(isValidNewSandboxFilePath('relative.py')).toBe(false)
    expect(isValidNewSandboxFilePath('')).toBe(false)
  })

  it('rejects non-integer and out-of-range Extend Timeout inputs', () => {
    expect(isValidExtendTimeout('60')).toBe(true)
    expect(isValidExtendTimeout('900')).toBe(true)
    expect(isValidExtendTimeout('3600')).toBe(true)
    expect(isValidExtendTimeout('120.5')).toBe(false)
    expect(isValidExtendTimeout('59')).toBe(false)
    expect(isValidExtendTimeout('3601')).toBe(false)
    expect(isValidExtendTimeout('')).toBe(false)
    expect(isValidExtendTimeout('abc')).toBe(false)
  })

  it('matches org sandboxTemplates query keys for invalidation after platform settings save', () => {
    expect(isSandboxTemplatesQueryKey(qk.sandboxTemplates('org_acme'))).toBe(true)
    expect(isSandboxTemplatesQueryKey(['sandbox-templates'])).toBe(true)
    expect(isSandboxTemplatesQueryKey(qk.sandboxesList('org_acme'))).toBe(false)
    expect(isSandboxTemplatesQueryKey(qk.sandbox('org_acme', 'sbx_1'))).toBe(false)
  })

  it('resolves template/image icons, usage percentages, and pasted Docker image refs', () => {
    expect(resolveSandboxIconKind('claude-code')).toBe('claude-code')
    expect(resolveSandboxIconKind('codex')).toBe('codex')
    expect(resolveSandboxIconKind('void')).toBe('void')
    expect(resolveSandboxIconKind(undefined, 'ghcr.io/void-linux/void-glibc-full:latest')).toBe('void')
    expect(resolveSandboxIconKind(undefined, 'docker/sandbox-templates:claude-code-minimal')).toBe('claude-code')
    expect(resolveSandboxIconKind(undefined, 'myorg/custom-tool:1.0', true)).toBe('custom')
    expect(resolveSandboxIconKind(undefined, 'nginx:alpine', false)).toBe('image')

    expect(computeUsagePercent(250, 1000)).toBe(25)
    expect(computeUsagePercent(1500, 1000)).toBe(100)
    expect(computeUsagePercent(0, 512)).toBe(0)
    expect(computeUsagePercent(-1, 512)).toBeNull()
    expect(computeUsagePercent(10, 0)).toBeNull()

    expect(looksLikeImageRef('ghcr.io/void-linux/void-musl:latest')).toBe(true)
    expect(looksLikeImageRef('nginx:alpine')).toBe(true)
    expect(looksLikeImageRef('claude')).toBe(false)
    expect(looksLikeImageRef('my tool')).toBe(false)
  })

  it('uses narrow sandboxesLists prefix for list invalidations and valid Tailwind tokens in sandbox UI', () => {
    const listPrefix = qk.sandboxesLists('org_acme')
    const listAll = qk.sandboxesList('org_acme', '')
    const listRunning = qk.sandboxesList('org_acme', 'running')
    const item = qk.sandbox('org_acme', 'sbx_1')
    const stats = qk.sandboxStats('org_acme', 'sbx_1')
    const files = qk.sandboxFiles('org_acme', 'sbx_1', '/home/user')
    const tpls = qk.sandboxTemplates('org_acme')
    const snaps = qk.sandboxSnapshots('org_acme')

    const startsWith = (key: readonly unknown[], prefix: readonly unknown[]) =>
      prefix.every((part, i) => key[i] === part)

    expect(startsWith(listAll, listPrefix)).toBe(true)
    expect(startsWith(listRunning, listPrefix)).toBe(true)
    expect(startsWith(item, listPrefix)).toBe(false)
    expect(startsWith(stats, listPrefix)).toBe(false)
    expect(startsWith(files, listPrefix)).toBe(false)
    expect(startsWith(tpls, listPrefix)).toBe(false)
    expect(startsWith(snaps, listPrefix)).toBe(false)

    const iconsSrc = readRelative('./sandbox-icons.tsx')
    const dialogSrc = readRelative('./sandbox-create-dialog.tsx')
    const listSrc = readRelative('../routes/o.$org.sandboxes.index.tsx')
    const detailSrc = readRelative('../routes/o.$org.sandboxes.$sandbox.tsx')

    for (const src of [iconsSrc, dialogSrc, listSrc, detailSrc]) {
      expect(src).not.toMatch(/border-border-(?:default|strong)|ring-border-strong/)
    }
    expect(iconsSrc).not.toMatch(/text-(?:amber|emerald|sky|rose|cyan|orange|blue)-\d+/)
    expect(dialogSrc).toContain('wasOpenRef')
    expect(dialogSrc).toContain('qk.sandboxesLists(org)')
    expect(listSrc).not.toContain('qk.sandboxes(org)')
    expect(detailSrc).not.toContain('qk.sandboxes(org)')
    expect(detailSrc).toContain('qc.removeQueries({ queryKey: qk.sandbox(org, sandboxId) })')
  })
})
