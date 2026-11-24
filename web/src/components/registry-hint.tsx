import { Link } from '@tanstack/react-router'
import { ExternalLink } from 'lucide-react'
import { useT } from '@/i18n'
import { Field, NativeSelect } from '@/components/ui/input'
import { Callout } from '@/components/ui/feedback'
import { GHCR_TOKEN_URL, isGhcr } from '@/lib/registry-check'
import type { RegistryCredential } from '@/lib/types'

const linkCls = 'inline-flex items-center gap-1 text-sm font-medium text-primary hover:underline'

/** How to get a credential ghcr.io accepts: one line and the GitHub page with the scope ticked. */
export function GhcrHowTo({ className }: { className?: string }) {
  const t = useT()
  return (
    <span className={className}>
      {t.registryHelp.ghcrHowTo}{' '}
      <a href={GHCR_TOKEN_URL} target="_blank" rel="noreferrer" className={linkCls}>
        {t.registryHelp.ghcrCreateToken}
        <ExternalLink className="size-3" />
      </a>
    </span>
  )
}

/** The wizard's warning under the image field: the registry asked for a login and the org has no
 * credential for it. It opens the credentials page in a new tab so the form keeps its state. */
export function PrivateImageHint({ org, host, owner, hasCredential }: { org: string; host: string; owner: boolean; hasCredential: boolean }) {
  const t = useT(); const h = t.registryHelp
  return (
    <Callout tone="warn" className="text-pretty">
      <span className="block">
        <span data-testid="registry-hint">{h.privateBody(host)}</span>
        {owner && !hasCredential && (
          <>
            {' '}
            <Link to="/o/$org/settings/registry-credentials" params={{ org }} target="_blank" rel="noreferrer" className={linkCls} data-testid="registry-hint-link">
              {h.addCredential}
              <ExternalLink className="size-3" />
            </Link>
          </>
        )}
      </span>
      {!owner && <span className="block">{hasCredential ? h.memberCredential : h.ownerOnly}</span>}
      {isGhcr(host) && !hasCredential && <GhcrHowTo className="block" />}
    </Callout>
  )
}

/** Owners choose which saved credential pulls the image; only credentials for its registry are offered. */
export function PullCredentialPicker({ credentials, value, onChange }: { credentials: RegistryCredential[]; value: string; onChange: (id: string) => void }) {
  const t = useT(); const h = t.registryHelp
  return (
    <Field label={h.credentialLabel} htmlFor="image-credential" hint={h.credentialHint}>
      <NativeSelect id="image-credential" value={value} onChange={(e) => onChange(e.target.value)} className="sm:w-96">
        <option value="">{h.credentialNone}</option>
        {credentials.map((c) => <option key={c.id} value={c.id}>{c.name} · {c.server}</option>)}
      </NativeSelect>
    </Field>
  )
}
