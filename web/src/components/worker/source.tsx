import * as React from 'react'
import { useT, errorText } from '@/i18n'
import type { WorkerGitSource } from '@/lib/worker'
import { GitHubGate, RepoPicker, RepoPickerFooter, useGitHub } from '../github'
import { Button } from '../ui/button'
import { Field, Input, NativeSelect } from '../ui/input'
import { useWorkerText } from './text'

export function WorkerSourcePicker({ org, source, onChange, disabled, returnTo }: { org: string; source?: WorkerGitSource; onChange: (source?: WorkerGitSource) => void; disabled?: boolean; returnTo: string }) {
  const w = useWorkerText()
  const t = useT()
  const gh = useGitHub(org)
  const [github, setGithub] = React.useState(true)
  return <fieldset disabled={disabled} className="flex min-w-0 flex-col gap-4">
    <Field label={w.source}><NativeSelect aria-label={w.source} value={source ? 'git' : 'inline'} onChange={(event) => onChange(event.target.value === 'git' ? { repo_url: '', branch: 'main' } : undefined)}><option value="inline">{w.inline}</option><option value="git">{w.git}</option></NativeSelect></Field>
    {source && <>
      {github ? <GitHubGate org={org} canConnect={!disabled} returnTo={returnTo}>
        {gh.repos.isError ? <p role="alert" className="text-xs text-danger-fg">{errorText(t, gh.repos.error)} <Button type="button" onClick={() => gh.repos.refetch()}>{w.retry}</Button></p> : <RepoPicker repos={gh.repos.data?.items ?? []} value={source.github_repo_id ?? 0} onSelect={(repo) => onChange({ ...source, repo_url: repo.clone_url, github_repo_id: repo.id, branch: repo.default_branch || 'main' })} footer={<RepoPickerFooter org={org} returnTo={returnTo} canConnect={!disabled} />} />}
      </GitHubGate> : <Field label={t.wizard.repoUrl}><Input aria-label={t.wizard.repoUrl} placeholder={t.wizard.repoUrlPlaceholder} value={source.repo_url} onChange={(event) => onChange({ ...source, repo_url: event.target.value, github_repo_id: undefined })} /></Field>}
      <Button type="button" variant="ghost" size="sm" className="self-start" onClick={() => { setGithub(!github); onChange({ ...source, repo_url: '', github_repo_id: undefined }) }}>{github ? t.wizard.usePublicUrl : t.wizard.githubRepo}</Button>
      <Field label={t.wizard.branch}><Input aria-label={t.wizard.branch} value={source.branch ?? ''} placeholder="main" onChange={(event) => onChange({ ...source, branch: event.target.value })} /></Field>
      <Field label={t.wizard.subdir} hint={t.wizard.subdirHint}><Input aria-label={t.wizard.subdir} value={source.subdir ?? ''} placeholder="." onChange={(event) => onChange({ ...source, subdir: event.target.value })} /></Field>
    </>}
  </fieldset>
}
