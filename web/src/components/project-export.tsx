import * as React from 'react'
import { useMutation } from '@tanstack/react-query'
import { Download } from 'lucide-react'
import { useT } from '@/i18n'
import { useTransferText } from '@/i18n/transfer'
import { MIN_PASSPHRASE, exportFileName, saveDocument, transferApi } from '@/lib/transfer'
import { toastError } from './toast-error'
import { can, useOrgRole } from './shell'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from './project-settings'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter, CardHeader } from './ui/card'
import { Checkbox, Field, Input } from './ui/input'
import { toast } from './ui/feedback'

/** Export of one project. The passphrase stays in this component's state only. */
export function ProjectExport({ org, project, slug }: { org: string; project: string; slug: string }) {
  const t = useT()
  const x = useTransferText()
  // Export is a member route; the settings page shows this card to members and owners only.
  const canValues = can(useOrgRole(org), 'member')
  const [values, setValues] = React.useState(false)
  const [passphrase, setPassphrase] = React.useState('')
  const short = values && passphrase.length < MIN_PASSPHRASE
  const run = useMutation({
    gcTime: 0,
    mutationFn: () =>
      transferApi.exportOrg(org, { project_ids: [project], ...(values ? { include_values: true, passphrase } : {}) }),
    onSuccess: (text) => {
      saveDocument(text, exportFileName(slug))
      setPassphrase('')
      toast(x.exported)
    },
    onError: (e) => {
      setPassphrase('')
      toastError(t, e)
    },
  })
  React.useEffect(() => () => run.reset(), [])
  return (
    <Card>
      <CardHeader className={SEC_HEAD} title={x.exportTitle} description={x.exportHint} />
      <CardBody className={SEC_BODY}>
        <div className="flex flex-col gap-3 sm:max-w-md">
          <label className="flex cursor-pointer items-start gap-2.5">
            <Checkbox
              id="export-values"
              className="mt-0.5"
              checked={values}
              disabled={!canValues}
              onChange={(e) => {
                setValues(e.target.checked)
                if (!e.target.checked) setPassphrase('')
              }}
            />
            <span className="flex flex-col gap-0.5">
              <span className="text-base font-medium text-title">{x.includeValues}</span>
              <span className="font-desc text-sm text-description">{canValues ? x.includeValuesHint : x.valuesMemberOnly}</span>
            </span>
          </label>
          {values && (
            <Field
              label={x.passphrase}
              htmlFor="export-passphrase"
              hint={x.passphraseHint(MIN_PASSPHRASE)}
              error={passphrase && short ? x.passphraseShort(MIN_PASSPHRASE) : undefined}
            >
              <Input
                id="export-passphrase"
                type="password"
                autoComplete="new-password"
                spellCheck={false}
                value={passphrase}
                onChange={(e) => setPassphrase(e.target.value)}
              />
            </Field>
          )}
        </div>
      </CardBody>
      <CardFooter className={SEC_FOOT}>
        <span />
        <Button size="sm" disabled={!canValues || short} loading={run.isPending} onClick={() => run.mutate()}>
          {!run.isPending && <Download />}
          {x.download}
        </Button>
      </CardFooter>
    </Card>
  )
}
