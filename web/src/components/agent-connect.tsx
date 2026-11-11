import * as React from 'react'
import { Bot } from 'lucide-react'
import { agentSnippet, mcpUrl, type AgentClient, type AgentMode } from '@/lib/cli-auth'
import { useCliAuthText } from '@/i18n/cli-auth'
import { CopyButton, Mono, Segmented } from './common'
import { CodeBlock } from './code-block'
import { Card, CardBody } from './ui/card'
import { SEC_BODY } from './project-settings'

const CLIENTS: { value: AgentClient; label: string }[] = [
  { value: 'claude', label: 'Claude Code' },
  { value: 'codex', label: 'Codex' },
  { value: 'cursor', label: 'Cursor' },
]

/** Where an AI agent connects: the panel's /mcp URL and copyable setup for common MCP clients. */
export function AgentConnectSection({ panel = window.location.origin }: { panel?: string }) {
  const c = useCliAuthText()
  const [client, setClient] = React.useState<AgentClient>('claude')
  const [mode, setMode] = React.useState<AgentMode>('remote')
  const url = mcpUrl(panel)
  const snippet = agentSnippet(client, mode, panel)
  const note = mode === 'local'
    ? withCode(c.localNote, 'berth auth login')
    : client === 'codex' ? withCode(c.codexNote, 'codex mcp login berth') : c.remoteNote
  return (
    <Card data-testid="agent-connect">
      <CardBody className={`${SEC_BODY} flex flex-col gap-4 pt-5 max-sm:pt-4`}>
        <div className="min-w-0">
          <h3 className="flex items-center gap-1.5 text-base font-medium text-title">
            <Bot className="size-4 text-description" aria-hidden />
            {c.agent}
          </h3>
          <p className="mt-0.5 font-desc text-xs text-description">{c.agentHint}</p>
        </div>
        <div className="min-w-0">
          <p className="mb-1 text-sm font-medium text-title">{c.mcpUrl}</p>
          <div className="flex min-w-0 items-center gap-1 rounded-md border border-border-light bg-fill-weak py-1 pl-3 pr-1">
            <span className="min-w-0 flex-1 truncate font-mono text-[0.92em] text-title" data-testid="mcp-url">{url}</span>
            <CopyButton value={url} ariaLabel={`${c.mcpUrl} ${url}`} className="shrink-0" />
          </div>
        </div>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <Segmented<AgentClient> size="sm" aria-label={c.agentTool} value={client} onChange={setClient} options={CLIENTS} />
          <Segmented<AgentMode> size="sm" aria-label={c.agentMode} value={mode} onChange={setMode} options={[{ value: 'remote', label: c.remote }, { value: 'local', label: c.local }]} />
        </div>
        <CodeBlock code={snippet.code} language={snippet.language} label={snippet.file ?? 'shell'} wrap={snippet.language === 'bash'} testId="agent-snippet" />
        <p className="font-desc text-sm text-description">{note}</p>
      </CardBody>
    </Card>
  )
}

/** A translated sentence with a command shown as code. */
function withCode(render: (cmd: string) => string, cmd: string) {
  const [before, after] = render('\0').split('\0')
  return <>{before}<Mono className="text-title">{cmd}</Mono>{after}</>
}
