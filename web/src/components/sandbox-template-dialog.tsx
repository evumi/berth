import * as React from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Globe, Plus, ShieldCheck, ShieldOff, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type {
  CustomSandboxTemplate,
  CustomSandboxTemplateInput,
  CustomSandboxTemplateUpdate,
  SandboxNetworkMode,
  SandboxRootfsMode,
  SandboxRuntimeMode,
} from '@/lib/types'
import { cn } from '@/lib/utils'
import { errorText, useT } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import { toastError, useOrgRole } from '@/components/shell'
import { canListSandboxRegistryCredentials } from '@/components/sandbox-create-dialog'
import { Chip } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, toast } from '@/components/ui/feedback'
import { Field, Input, NativeSelect, Textarea } from '@/components/ui/input'

const ENV_KEY_RE = /^[A-Za-z_][A-Za-z0-9_]{0,127}$/
const TIMEOUT_PRESETS = [300, 900, 1800, 3600] as const
const QUICK_MINIMAL_IMAGES = ['alpine:3.21', 'ghcr.io/void-linux/void-musl:latest', 'debian:bookworm-slim', 'archlinux:base'] as const

interface EnvRow {
  id: number
  key: string
  value: string
}

function parseAllowlist(raw: string): string[] {
  return Array.from(
    new Set(
      raw
        .split(/[\s,]+/)
        .map((s) => s.trim().toLowerCase().replace(/\.$/, ''))
        .filter(Boolean),
    ),
  )
}

export function SandboxTemplateDialog({
  org,
  open,
  onOpenChange,
  editing,
  allowStandardRuntime,
}: {
  org: string
  open: boolean
  onOpenChange: (v: boolean) => void
  editing?: CustomSandboxTemplate | null
  allowStandardRuntime?: boolean
}) {
  const t = useT()
  const st = useSandboxText()
  const qc = useQueryClient()
  const orgRole = useOrgRole(org)
  const canListRegistryCreds = canListSandboxRegistryCredentials(orgRole)
  const isEdit = !!editing

  const [name, setName] = React.useState('')
  const [description, setDescription] = React.useState('')
  const [image, setImage] = React.useState('')
  const [registryCredId, setRegistryCredId] = React.useState('')
  const [networkMode, setNetworkMode] = React.useState<SandboxNetworkMode>('isolated')
  const [allowlistRaw, setAllowlistRaw] = React.useState('')
  const [cpuMilli, setCpuMilli] = React.useState('1000')
  const [memoryMb, setMemoryMb] = React.useState('512')
  const [diskMb, setDiskMb] = React.useState('256')
  const [pidsLimit, setPidsLimit] = React.useState('256')
  const [rootfsMode, setRootfsMode] = React.useState<SandboxRootfsMode>('readonly')
  const [runtimeMode, setRuntimeMode] = React.useState<SandboxRuntimeMode>('runsc')
  const [idleTimeout, setIdleTimeout] = React.useState('300')
  // Hard Rule 3: Write-only env values stay strictly in ephemeral React state and bypass query/mutation caches.
  const [replaceEnv, setReplaceEnv] = React.useState(false)
  const [envRows, setEnvRows] = React.useState<EnvRow[]>([])
  const [validationError, setValidationError] = React.useState('')
  const [saving, setSaving] = React.useState(false)
  const [saveError, setSaveError] = React.useState<unknown>(null)
  const rowSeq = React.useRef(1)
  const savingRef = React.useRef(false)
  const abortRef = React.useRef<AbortController | null>(null)

  const credsQ = useQuery({
    queryKey: qk.registryCredentials(org),
    queryFn: () => api.registryCredentials(org),
    enabled: open && canListRegistryCreds,
    retry: false,
  })

  React.useEffect(() => {
    if (open) {
      if (editing) {
        setName(editing.name)
        setDescription(editing.description ?? '')
        setImage(editing.image)
        setRegistryCredId(editing.registry_credential_id ?? '')
        setNetworkMode(editing.network_mode || 'isolated')
        setAllowlistRaw((editing.egress_allowlist ?? []).join('\n'))
        setCpuMilli(String(editing.cpu_milli || 1000))
        setMemoryMb(String(editing.memory_mb || 512))
        setDiskMb(String(editing.disk_mb || 256))
        setPidsLimit(String(editing.pids_limit || 256))
        setRootfsMode(editing.rootfs_mode || 'readonly')
        setRuntimeMode(editing.runtime_mode || 'runsc')
        setIdleTimeout(String(editing.idle_timeout_seconds || 300))
        setReplaceEnv(false)
        setEnvRows([])
      } else {
        setName('')
        setDescription('')
        setImage('')
        setRegistryCredId('')
        setNetworkMode('isolated')
        setAllowlistRaw('')
        setCpuMilli('1000')
        setMemoryMb('512')
        setDiskMb('256')
        setPidsLimit('256')
        setRootfsMode('readonly')
        setRuntimeMode('runsc')
        setIdleTimeout('300')
        setReplaceEnv(true)
        setEnvRows([])
      }
      setValidationError('')
      setSaveError(null)
    } else {
      setEnvRows([])
      setValidationError('')
      setSaveError(null)
    }
  }, [open, editing])

  React.useEffect(() => () => {
    abortRef.current?.abort()
    abortRef.current = null
    savingRef.current = false
    setEnvRows([])
  }, [])

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (savingRef.current) return
    setValidationError('')
    setSaveError(null)

    if (!name.trim() || !image.trim()) {
      setValidationError(t.errors.invalid)
      return
    }
    const allowlist = parseAllowlist(allowlistRaw)
    if (networkMode === 'allowlist' && allowlist.length === 0) {
      setValidationError(st.createDialog.allowlistRequired)
      return
    }

    const envMap: Record<string, string> = {}
    if (!isEdit || replaceEnv) {
      for (const row of envRows) {
        const k = row.key.trim()
        if (!k && !row.value) continue
        if (!ENV_KEY_RE.test(k) || k.toUpperCase().startsWith('BERTH_')) {
          setValidationError(st.createDialog.envInvalidKey)
          return
        }
        envMap[k] = row.value
      }
    }

    const ctl = new AbortController()
    abortRef.current = ctl
    savingRef.current = true
    setSaving(true)
    try {
      if (isEdit && editing) {
        const patch: CustomSandboxTemplateUpdate = {
          name: name.trim(),
          description: description.trim(),
          image: image.trim(),
          registry_credential_id: registryCredId,
          cpu_milli: Number(cpuMilli) || 1000,
          memory_mb: Number(memoryMb) || 512,
          disk_mb: Number(diskMb) || 256,
          pids_limit: Number(pidsLimit) || 256,
          network_mode: networkMode,
          ...(networkMode === 'allowlist' ? { egress_allowlist: allowlist } : {}),
          rootfs_mode: rootfsMode,
          runtime_mode: runtimeMode,
          idle_timeout_seconds: Number(idleTimeout) || 300,
          ...(replaceEnv ? { env: envMap } : {}),
        }
        await api.updateSandboxTemplate(org, editing.id, patch, ctl.signal)
        if (ctl.signal.aborted) return
        toast(st.customTemplates.updated)
      } else {
        const body: CustomSandboxTemplateInput = {
          name: name.trim(),
          ...(description.trim() ? { description: description.trim() } : {}),
          image: image.trim(),
          ...(registryCredId ? { registry_credential_id: registryCredId } : {}),
          cpu_milli: Number(cpuMilli) || 1000,
          memory_mb: Number(memoryMb) || 512,
          disk_mb: Number(diskMb) || 256,
          pids_limit: Number(pidsLimit) || 256,
          network_mode: networkMode,
          ...(networkMode === 'allowlist' ? { egress_allowlist: allowlist } : {}),
          rootfs_mode: rootfsMode,
          runtime_mode: runtimeMode,
          idle_timeout_seconds: Number(idleTimeout) || 300,
          ...(Object.keys(envMap).length > 0 ? { env: envMap } : {}),
        }
        await api.createSandboxTemplate(org, body, ctl.signal)
        if (ctl.signal.aborted) return
        toast(st.customTemplates.created)
      }
      setEnvRows([])
      void qc.invalidateQueries({ queryKey: qk.sandboxTemplates(org) })
      onOpenChange(false)
    } catch (err) {
      if (ctl.signal.aborted) return
      if (err instanceof DOMException && err.name === 'AbortError') return
      setSaveError(err)
      toastError(t, err)
    } finally {
      if (abortRef.current === ctl) {
        abortRef.current = null
        savingRef.current = false
        setSaving(false)
      }
    }
  }

  return (
    <Dialog open={open} onOpenChange={(v) => { if (!saving) onOpenChange(v) }}>
      <DialogContent
        title={isEdit ? st.customTemplates.dialogEditTitle : st.customTemplates.dialogCreateTitle}
        description={st.customTemplates.dialogDescription}
        className="sm:top-[6vh] sm:max-h-[88vh] sm:max-w-[660px]"
        dismissible={!saving}
        footer={
          <>
            <Button type="button" disabled={saving} onClick={() => onOpenChange(false)}>
              {t.common.cancel}
            </Button>
            <Button
              type="submit"
              form="sandbox-template-form"
              variant="primary"
              loading={saving}
              disabled={!name.trim() || !image.trim()}
            >
              {isEdit ? st.customTemplates.saveEdit : st.customTemplates.saveCreate}
            </Button>
          </>
        }
      >
        <form id="sandbox-template-form" onSubmit={(e) => void handleSubmit(e)} className="flex flex-col gap-4">
          <div className="grid gap-3 sm:grid-cols-2">
            <Field label={st.customTemplates.nameLabel} htmlFor="stpl-name">
              <Input
                id="stpl-name"
                inputSize="md"
                maxLength={64}
                placeholder={st.customTemplates.namePlaceholder}
                value={name}
                onChange={(e) => setName(e.target.value)}
              />
            </Field>
            <Field label={st.customTemplates.descLabel} optional={st.createDialog.optional} htmlFor="stpl-desc">
              <Input
                id="stpl-desc"
                inputSize="md"
                maxLength={240}
                placeholder={st.customTemplates.descPlaceholder}
                value={description}
                onChange={(e) => setDescription(e.target.value)}
              />
            </Field>
          </div>

          <Field label={st.customTemplates.imageLabel} htmlFor="stpl-image" hint={st.createDialog.imageHint}>
            <Input
              id="stpl-image"
              inputSize="md"
              className="font-mono"
              placeholder={st.customTemplates.imagePlaceholder}
              value={image}
              onChange={(e) => setImage(e.target.value)}
            />
            <div className="mt-1.5 flex flex-wrap items-center gap-1.5 font-desc text-xs text-description">
              <span>{st.customTemplates.quickImages}</span>
              {QUICK_MINIMAL_IMAGES.map((img) => (
                <button
                  key={img}
                  type="button"
                  onClick={() => setImage(img)}
                  className="rounded-md border border-border-light bg-fill-weak px-2 py-0.5 font-mono text-[11px] text-subtitle transition-colors hover:border-border hover:text-title"
                >
                  {img}
                </button>
              ))}
            </div>
          </Field>

          {(credsQ.data?.items.length ?? 0) > 0 && (
            <Field label={st.createDialog.registryCredLabel} optional={st.createDialog.optional} htmlFor="stpl-cred">
              <NativeSelect
                id="stpl-cred"
                inputSize="md"
                value={registryCredId}
                onChange={(e) => setRegistryCredId(e.target.value)}
              >
                <option value="">{st.createDialog.registryCredNone}</option>
                {credsQ.data!.items.map((c) => (
                  <option key={c.id} value={c.id}>
                    {c.name} ({c.server})
                  </option>
                ))}
              </NativeSelect>
            </Field>
          )}

          <div className="flex flex-col gap-2">
            <span className="text-sm font-medium text-title">{st.createDialog.networkLabel}</span>
            <div className="grid gap-2 sm:grid-cols-3" role="radiogroup" aria-label={st.createDialog.networkLabel}>
              {(
                [
                  { mode: 'isolated' as const, icon: ShieldOff, title: st.network.isolated, desc: st.network.isolatedHint },
                  { mode: 'internet' as const, icon: Globe, title: st.network.internet, desc: st.network.internetHint },
                  { mode: 'allowlist' as const, icon: ShieldCheck, title: st.network.allowlist, desc: st.network.allowlistHint },
                ] as const
              ).map((opt) => {
                const selected = networkMode === opt.mode
                const Icon = opt.icon
                return (
                  <button
                    key={opt.mode}
                    type="button"
                    role="radio"
                    aria-checked={selected}
                    onClick={() => setNetworkMode(opt.mode)}
                    className={cn(
                      'flex flex-col gap-1 rounded-lg border p-3 text-left transition-colors',
                      selected
                        ? 'border-primary bg-fill-weak ring-1 ring-primary/20'
                        : 'border-border-light bg-surface hover:border-border hover:bg-fill-weak/50',
                    )}
                  >
                    <span className="inline-flex items-center gap-1.5 text-sm font-medium text-title">
                      <Icon className="size-3.5 shrink-0" />
                      {opt.title}
                    </span>
                    <span className="font-desc text-xs text-description">{opt.desc}</span>
                  </button>
                )
              })}
            </div>
            {networkMode === 'allowlist' && (
              <Field label={st.createDialog.allowlistLabel} htmlFor="stpl-allowlist" hint={st.createDialog.allowlistHint}>
                <Textarea
                  id="stpl-allowlist"
                  rows={2}
                  className="font-mono text-sm"
                  placeholder={st.createDialog.allowlistPlaceholder}
                  value={allowlistRaw}
                  onChange={(e) => setAllowlistRaw(e.target.value)}
                />
              </Field>
            )}
          </div>

          <div className="grid gap-3 sm:grid-cols-4">
            <Field label={st.createDialog.cpuLabel} htmlFor="stpl-cpu" hint={st.createDialog.cpuHint}>
              <Input id="stpl-cpu" type="number" min={100} max={16000} step={100} inputSize="md" value={cpuMilli} onChange={(e) => setCpuMilli(e.target.value)} />
            </Field>
            <Field label={st.createDialog.memoryLabel} htmlFor="stpl-mem" hint={st.createDialog.memoryHint}>
              <Input id="stpl-mem" type="number" min={128} max={16384} step={128} inputSize="md" value={memoryMb} onChange={(e) => setMemoryMb(e.target.value)} />
            </Field>
            <Field label={st.createDialog.diskLabel} htmlFor="stpl-disk" hint={st.createDialog.diskHint}>
              <Input id="stpl-disk" type="number" min={64} max={4096} step={64} inputSize="md" value={diskMb} onChange={(e) => setDiskMb(e.target.value)} />
            </Field>
            <Field label={st.customTemplates.pidsLabel} htmlFor="stpl-pids" hint={st.customTemplates.pidsHint}>
              <Input id="stpl-pids" type="number" min={32} max={2048} step={32} inputSize="md" value={pidsLimit} onChange={(e) => setPidsLimit(e.target.value)} />
            </Field>
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <Field label={st.createDialog.rootfsLabel} htmlFor="stpl-rootfs">
              <NativeSelect id="stpl-rootfs" inputSize="md" value={rootfsMode} onChange={(e) => setRootfsMode(e.target.value as SandboxRootfsMode)}>
                <option value="readonly">{st.rootfs.readonly}</option>
                <option value="writable">{st.rootfs.writable}</option>
              </NativeSelect>
            </Field>
            <Field label={st.createDialog.runtimeLabel} htmlFor="stpl-runtime">
              <NativeSelect id="stpl-runtime" inputSize="md" value={runtimeMode} onChange={(e) => setRuntimeMode(e.target.value as SandboxRuntimeMode)}>
                <option value="runsc">{st.runtime.runsc}</option>
                {allowStandardRuntime && <option value="standard">{st.runtime.standard}</option>}
              </NativeSelect>
            </Field>
          </div>

          <Field label={st.createDialog.timeoutLabel} htmlFor="stpl-timeout" hint={st.createDialog.timeoutHint}>
            <div className="flex flex-wrap items-center gap-2">
              <Input
                id="stpl-timeout"
                type="number"
                min={60}
                max={3600}
                step={60}
                inputSize="md"
                className="w-28"
                value={idleTimeout}
                onChange={(e) => setIdleTimeout(e.target.value)}
              />
              {TIMEOUT_PRESETS.map((sec) => (
                <Button
                  key={sec}
                  type="button"
                  size="xs"
                  variant={Number(idleTimeout) === sec ? 'secondary' : 'outline'}
                  onClick={() => setIdleTimeout(String(sec))}
                >
                  {sec / 60}m
                </Button>
              ))}
            </div>
          </Field>

          <div className="flex flex-col gap-2 rounded-lg border border-border-light bg-fill-weak p-3.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="text-sm font-medium text-title">{st.createDialog.envLabel}</span>
              {(!isEdit || replaceEnv) && (
                <Button
                  type="button"
                  size="xs"
                  variant="outline"
                  onClick={() => setEnvRows((prev) => [...prev, { id: ++rowSeq.current, key: '', value: '' }])}
                >
                  <Plus />
                  {st.createDialog.envAdd}
                </Button>
              )}
            </div>
            <p className="font-desc text-xs text-description">{st.createDialog.envHint}</p>

            {isEdit && editing && (
              <div className="flex flex-col gap-2 pt-1">
                {editing.env.length > 0 && (
                  <div className="flex flex-wrap gap-1.5">
                    {editing.env.map((ev) => (
                      <Chip key={ev.key} mono>
                        {ev.key}={ev.last4 ? `••••${ev.last4}` : '••••'}
                      </Chip>
                    ))}
                  </div>
                )}
                <label className="inline-flex items-center gap-2 text-xs text-subtitle">
                  <input
                    type="checkbox"
                    checked={replaceEnv}
                    onChange={(e) => setReplaceEnv(e.target.checked)}
                    className="size-3.5 rounded border-border accent-primary"
                  />
                  <span>{st.customTemplates.envReplaceToggle}</span>
                </label>
                {!replaceEnv && <p className="font-desc text-xs text-description">{st.customTemplates.envKeepHint}</p>}
              </div>
            )}

            {(!isEdit || replaceEnv) && envRows.length > 0 && (
              <div className="flex flex-col gap-2 pt-1">
                {envRows.map((row) => (
                  <div key={row.id} className="flex items-center gap-2">
                    <Input
                      inputSize="sm"
                      className="flex-1 font-mono"
                      placeholder={st.createDialog.envKeyPlaceholder}
                      value={row.key}
                      onChange={(e) => setEnvRows((prev) => prev.map((r) => (r.id === row.id ? { ...r, key: e.target.value } : r)))}
                    />
                    <Input
                      inputSize="sm"
                      type="password"
                      autoComplete="new-password"
                      className="flex-1 font-mono"
                      placeholder={st.createDialog.envValPlaceholder}
                      value={row.value}
                      onChange={(e) => setEnvRows((prev) => prev.map((r) => (r.id === row.id ? { ...r, value: e.target.value } : r)))}
                    />
                    <Button
                      type="button"
                      size="icon-sm"
                      variant="ghost"
                      aria-label={t.common.delete}
                      onClick={() => setEnvRows((prev) => prev.filter((r) => r.id !== row.id))}
                    >
                      <Trash2 className="size-3.5" />
                    </Button>
                  </div>
                ))}
              </div>
            )}
          </div>

          {validationError && <Callout tone="danger">{validationError}</Callout>}
          {saveError ? <Callout tone="danger">{errorText(t, saveError)}</Callout> : null}
        </form>
      </DialogContent>
    </Dialog>
  )
}
