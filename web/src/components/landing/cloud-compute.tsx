import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { ArrowRight, Cloud, Cpu } from 'lucide-react'
import { Dot } from '@/components/common'
import { useLandingText } from '@/i18n/landing'
import { cn } from '@/lib/utils'
import { CopyBtn, Section, SectionTitle, Seg, linkCls } from './parts'

type CloudView = 'runner' | 'cloud'

const RUNNER_SNIPPET = `jobs:
  unit-tests:
    # Tier 0a: $0 free static gVisor sandbox
    runs-on: [self-hosted, berth]
    steps:
      - uses: actions/checkout@v4
      - run: go test ./...

  docker-e2e:
    # Tier 0b -> Tier 1 warm VM -> Tier 2 burst VM
    runs-on: [self-hosted, berth, docker]
    steps:
      - uses: actions/checkout@v4
      - run: docker compose up --abort-on-container-exit`

const CLOUD_SNIPPET = `# 1. Register sealed credentials from file
berth cloud provider-create --name vultr-nrt \\
  --kind vultr --credentials-file ./vultr.json
berth cloud provider-validate --provider cpr_example

# 2. Provision on demand or engage kill switch
berth cloud machine-provision --pool-id mpl_example
berth cloud kill-switch-set --paused true`

export function CloudCompute() {
  const t = useLandingText()
  const [mode, setMode] = React.useState<CloudView>('runner')
  const snippet = mode === 'runner' ? RUNNER_SNIPPET : CLOUD_SNIPPET

  return (
    <Section id="cloud-compute">
      <div className="mb-2 font-mono text-xs tracking-[0.04em] text-description">
        {t.cloudEyebrow}
      </div>
      <SectionTitle className="mb-2">{t.cloudTitle}</SectionTitle>

      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-3 pb-5">
        <p className="m-0 max-w-[700px] font-desc text-lg leading-[26px] text-description">
          {t.cloudLead}
        </p>
        <Seg<CloudView>
          aria-label={t.cloudModesAria}
          value={mode}
          onChange={setMode}
          options={[
            { value: 'runner', label: t.cloudModes.runner },
            { value: 'cloud', label: t.cloudModes.cloud },
          ]}
        />
      </div>

      <div className="grid gap-5 border-t border-border pt-6 lg:grid-cols-[minmax(0,1.15fr)_minmax(0,0.85fr)]">
        {/* Left card: 4-tier cost-first dispatch or unified multi-cloud pool overview */}
        <div className="flex min-w-0 flex-col gap-4 rounded-lg border border-border-light bg-surface px-6 py-5 shadow-xs">
          <div>
            <div className="flex items-center gap-2 text-sm font-medium text-title">
              {mode === 'runner' ? <Cpu className="size-4 text-subtitle" strokeWidth={1.75} /> : <Cloud className="size-4 text-subtitle" strokeWidth={1.75} />}
              <span>{mode === 'runner' ? t.cloudRunnerHeading : t.cloudPoolHeading}</span>
            </div>
            <p className="mt-1 font-desc text-sm text-description">
              {mode === 'runner' ? t.cloudRunnerSub : t.cloudPoolSub}
            </p>
          </div>

          {mode === 'runner' ? (
            <div className="grid gap-2.5 sm:grid-cols-2">
              {t.cloudRunnerTiers.map((item, idx) => (
                <div
                  key={item.tier}
                  className="flex flex-col gap-1.5 rounded-md border border-border-light bg-bg p-3.5"
                >
                  <div className="flex items-center justify-between gap-2">
                    <span className="font-mono text-xs font-medium text-title">
                      {idx + 1}. {item.tier}
                    </span>
                    <span
                      className={cn(
                        'rounded-full px-2 py-0.5 font-mono text-[11px] font-medium',
                        idx < 2
                          ? 'bg-success-bg text-success-fg'
                          : idx === 2
                            ? 'bg-fill text-title'
                            : 'bg-fill-weak text-subtitle',
                      )}
                    >
                      {item.cost}
                    </span>
                  </div>
                  <div className="text-sm font-medium text-title">{item.label}</div>
                  <div className="font-desc text-xs leading-5 text-description">{item.detail}</div>
                </div>
              ))}
            </div>
          ) : (
            <div className="flex flex-col gap-2.5">
              {t.cloudPoolItems.map((item) => (
                <div
                  key={item.badge}
                  className="rounded-md border border-border-light bg-bg px-4 py-3"
                >
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="rounded bg-fill px-2 py-0.5 font-mono text-[11px] font-medium text-title">
                      {item.badge}
                    </span>
                    <span className="text-sm font-medium text-title">{item.title}</span>
                  </div>
                  <p className="m-0 mt-1.5 font-desc text-xs leading-5 text-description">
                    {item.meta}
                  </p>
                </div>
              ))}
            </div>
          )}
        </div>

        {/* Right card: copyable workflow/CLI snippet + direct entry CTAs */}
        <div className="flex min-w-0 flex-col justify-between gap-4 rounded-lg border border-border-light bg-surface px-5 py-5 shadow-xs">
          <div className="min-w-0">
            <div className="flex items-center justify-between gap-3 border-b border-border-light pb-3">
              <span className="font-mono text-xs font-medium text-title">
                {mode === 'runner' ? t.cloudSnippetRunnerTitle : t.cloudSnippetCloudTitle}
              </span>
              <CopyBtn text={snippet} className="shrink-0" />
            </div>
            <pre className="m-0 mt-3 overflow-x-auto rounded-md bg-bg p-3.5 font-mono text-xs leading-[1.6] text-title">
              <code>{snippet}</code>
            </pre>
          </div>

          <div className="flex flex-wrap items-center gap-x-5 gap-y-2 border-t border-border-light pt-3.5">
            <a
              href="/docs/platform/cloud-compute"
              className={cn(linkCls, 'inline-flex min-h-10 items-center gap-1.5 text-sm')}
            >
              <span>{t.cloudDocsLink}</span>
              <ArrowRight className="size-3.5" strokeWidth={1.8} aria-hidden />
            </a>
            <a
              href="/docs/platform/github-runners"
              className={cn(linkCls, 'inline-flex min-h-10 items-center gap-1.5 text-sm')}
            >
              <span>{t.runnerDocsLink}</span>
              <ArrowRight className="size-3.5" strokeWidth={1.8} aria-hidden />
            </a>
            <Link
              to="/console"
              className={cn(linkCls, 'inline-flex min-h-10 items-center gap-1.5 text-sm text-subtitle hover:text-title')}
            >
              <span>{t.cloudConsoleLink}</span>
              <ArrowRight className="size-3.5" strokeWidth={1.8} aria-hidden />
            </Link>
          </div>
        </div>
      </div>

      {/* Bottom hairline spec bar */}
      <div className="mt-6 flex flex-wrap items-center justify-between gap-x-6 gap-y-3 border-y border-y-border-light border-t-border py-3.5">
        <div className="flex flex-wrap items-center gap-x-5 gap-y-2 font-mono text-xs text-subtitle">
          {t.cloudSpecs.map((spec) => (
            <span key={spec} className="inline-flex items-center gap-2">
              <Dot tone="ok" />
              {spec}
            </span>
          ))}
        </div>
        <Link to="/console" className={cn(linkCls, 'inline-flex min-h-11 items-center gap-1.5')}>
          <span>{t.cloudConsoleLink}</span>
          <ArrowRight className="size-3.5" strokeWidth={1.8} aria-hidden />
        </Link>
      </div>
    </Section>
  )
}
