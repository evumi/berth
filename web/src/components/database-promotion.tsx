import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { q } from '@/lib/queries'
import { errorText, useT } from '@/i18n'
import type { PromotionMember, PromotionOutcome } from '@/lib/types'
import { useOrgRole } from './shell'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Field, Input, Radio } from './ui/input'
import { Callout, Skeleton } from './ui/feedback'

// Shown on a PostgreSQL or MySQL cluster whose primary's node is offline: these engines never
// fail over by themselves, so an owner promotes a replica after the panel's own checks pass
// (docs/ARCHITECTURE.md, "Forced promotion"). The assessment, not this component, decides what
// may be promoted and which phrase confirms it.
export function DatabasePromotion({ org, service, environment }: { org: string; service: string; environment: string }) {
  const t = useT()
  const p = t.dbPromote
  const owner = useOrgRole(org) === 'owner'
  const qc = useQueryClient()
  const assessment = useQuery(q.databasePromotion(org, service, environment))
  const [picked, setPicked] = React.useState<number | null>(null)
  const [open, setOpen] = React.useState(false)
  const [confirm, setConfirm] = React.useState('')
  const [result, setResult] = React.useState<PromotionOutcome | null>(null)
  const promote = useMutation({
    retry: false,
    mutationFn: (m: PromotionMember) => api.promoteDatabase(org, service, environment, { member: m.ordinal, confirm: confirm.trim(), accept_data_loss: m.behind > 0 }),
    onSuccess: async (out) => {
      setResult(out)
      setOpen(false)
      setConfirm('')
      await Promise.all([
        qc.invalidateQueries({ queryKey: q.databaseMembers(org, service, environment).queryKey }),
        qc.invalidateQueries({ queryKey: q.databasePromotion(org, service, environment).queryKey }),
      ])
    },
  })
  if (assessment.isPending) return <Skeleton className="h-16 w-full" />
  if (assessment.isError) return <Callout tone="warn">{p.loadError}</Callout>
  const a = assessment.data
  const unit = a.unit === 'bytes' ? p.bytes : p.transactions
  const candidates = a.members.filter((m) => m.promotable)
  const chosen = candidates.find((m) => m.ordinal === picked) ?? (candidates.length === 1 ? candidates[0] : undefined)
  return (
    <div className="space-y-3 border-t border-border-light pt-4">
      {result && (
        <Callout tone="ok" title={p.done(result.member)}>
          {result.loss > 0 && <p>{p.lost(result.loss, result.unit === 'bytes' ? p.bytes : p.transactions)}</p>}
          {result.reseed.length > 0 && <p>{p.reseed(result.reseed.map((n) => `#${n}`).join(', '))}</p>}
          {result.warnings.length > 0 && <p>{p.warnings} {result.warnings.join(' ')}</p>}
        </Callout>
      )}
      <Callout tone="warn" title={p.title}>{p.intro}</Callout>
      {a.blockers.length > 0 && (
        <div>
          <p className="text-sm font-medium text-title">{p.blockedTitle}</p>
          <ul className="mt-1 list-disc space-y-1 pl-5 text-sm text-description">
            {a.blockers.map((b) => <li key={b} className="break-words">{b}</li>)}
          </ul>
        </div>
      )}
      {a.eligible && owner && (
        <fieldset className="space-y-2.5">
          <legend className="text-sm font-medium text-title">{p.pick}</legend>
          {candidates.map((m) => (
            <label
              key={m.ordinal}
              className="flex cursor-pointer items-start gap-3 rounded-lg border border-transparent bg-fill-weak p-3 text-sm transition-[border-color,background-color] duration-100 hover:border-border has-[:checked]:border-primary has-[:checked]:bg-surface has-[:checked]:shadow-xs"
            >
              <Radio name="promote-member" className="mt-0.5" checked={chosen?.ordinal === m.ordinal} onChange={() => setPicked(m.ordinal)} />
              <span className="min-w-0">
                <span className="block font-medium text-title">{p.member(m.ordinal, m.node_name || m.node_id)}</span>
                <span className="block font-desc text-description">{m.behind > 0 ? p.behind(m.behind, unit) : p.mostAdvanced}</span>
                {m.position && <span className="block break-all font-mono text-xs text-description">{p.position(m.position)}</span>}
              </span>
            </label>
          ))}
          <Button variant="danger" disabled={!chosen} onClick={() => { setConfirm(''); promote.reset(); setOpen(true) }}>{p.action}</Button>
        </fieldset>
      )}
      {a.eligible && !owner && <p className="font-desc text-sm text-description">{p.ownerOnly}</p>}
      <Dialog open={open} onOpenChange={(value) => { if (!promote.isPending) setOpen(value) }}>
        {chosen && (
          <DialogContent title={p.dialogTitle(chosen.ordinal)} dismissible={!promote.isPending}
            footer={<>
              <Button disabled={promote.isPending} onClick={() => setOpen(false)}>{p.cancel}</Button>
              <Button variant="danger" disabled={confirm.trim() !== chosen.confirm} loading={promote.isPending} onClick={() => promote.mutate(chosen)}>{p.confirm}</Button>
            </>}>
            <div className="space-y-3">
              <p>{p.consequence}</p>
              {chosen.behind > 0 && <Callout tone="danger">{p.lossWarning(chosen.behind, unit)}</Callout>}
              <p className="font-desc text-sm text-description">{p.reseedNote}</p>
              <Field
                label={p.typed(chosen.confirm ?? '')}
                htmlFor="promote-confirm"
                error={promote.isError ? errorText(t, promote.error) : undefined}
              >
                <Input
                  id="promote-confirm"
                  value={confirm}
                  onChange={(e) => setConfirm(e.target.value)}
                  autoComplete="off"
                  spellCheck={false}
                  disabled={promote.isPending}
                  aria-invalid={promote.isError || undefined}
                />
              </Field>
            </div>
          </DialogContent>
        )}
      </Dialog>
    </div>
  )
}
