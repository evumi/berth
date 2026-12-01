import { Link } from '@tanstack/react-router'
import { useGeoText } from '@/i18n/geo'
import { PlatformGeoSettings } from './geo-settings'
import { PlatformWAFSettings } from './waf-settings'
import { PlatformMoeSettings } from './moe-settings'
import { PlatformOTelSettings } from './otel-plugin-settings'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'
// The HTTP response cache is not a plugin: its settings live on the Edge page
// (routes/o.$org.edge.tsx, docs/EDGE-CACHE.md).
export function PluginSettings({
  plugin,
  org,
}: {
  plugin: 'geo' | 'waf' | 'scripts' | 'otel'
  org: string
}) {
  const t = useGeoText()
  const navRef = useActiveTabScroll(plugin)
  const plugins = [
    { value: 'waf', label: t.firewall },
    { value: 'scripts', label: t.javascript },
    { value: 'geo', label: t.title },
    { value: 'otel', label: t.otel },
  ] as const
  return (
    <div className="flex min-w-0 max-w-full flex-col gap-5">
      <nav ref={navRef} aria-label={t.plugins} className={tabListCls}>
        {plugins.map(({ value, label }) => (
          <Link
            key={value}
            to="/o/$org/plugins"
            params={{ org }}
            search={{ plugin: value }}
            activeOptions={{ includeSearch: true }}
            aria-current={plugin === value ? 'page' : undefined}
            className={tabCls(plugin === value)}
          >
            {label}
          </Link>
        ))}
      </nav>
      {plugin === 'waf' ? (
        <PlatformWAFSettings />
      ) : plugin === 'scripts' ? (
        <PlatformMoeSettings />
      ) : plugin === 'otel' ? (
        <PlatformOTelSettings />
      ) : (
        <PlatformGeoSettings />
      )}
    </div>
  )
}
