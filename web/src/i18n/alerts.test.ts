import { describe, expect, it } from 'vitest'
import { incidentValue } from '@/components/alerts'
import { ALERT_KINDS } from '@/lib/alerts'
import { NOTIFY_EVENTS } from '@/lib/types'
import { localeFor } from './index'
import { zh } from './zh'
import { en } from './en'
import { ja } from './ja'
import { es } from './es'

describe.each([['zh', zh], ['en', en], ['ja', ja], ['es', es]] as const)('%s alert text', (lang, t) => {
  it('names, describes and summarizes every rule kind', () => {
    const fmt = (n: number) => new Intl.NumberFormat(localeFor(lang), { maximumFractionDigits: 2 }).format(n)
    for (const kind of ALERT_KINDS) {
      expect(t.alerts.kinds[kind]?.name, kind).toBeTruthy()
      expect(t.alerts.kinds[kind]?.desc, kind).toBeTruthy()
      expect(t.alerts.summary[kind]?.('3', '5 min', '100'), kind).toBeTruthy()
    }
    expect(t.alerts.dialog.msUnit).toBeTruthy()
    expect(incidentValue(t, lang, { kind: 'otel_p95_latency', value: 1500, threshold: 1000 })).toContain(`${fmt(1500)} ms`)
    expect(incidentValue(t, lang, { kind: 'otel_dropped', value: 42, threshold: 10 })).toContain('42')
    expect(incidentValue(t, lang, { kind: 'otel_error_rate', value: 8.5, threshold: 5 })).toContain(`${fmt(8.5)}%`)
    expect(incidentValue(t, lang, { kind: 'error_new', value: 3, threshold: 0 })).toContain('3')
    expect(incidentValue(t, lang, { kind: 'error_spike', value: 120, threshold: 50 })).toContain('120')
    expect(incidentValue(t, lang, { kind: 'waf_ban', value: 3, threshold: 1 })).toMatch(/3\D+1/)
    // An ingress outage names the ingress nodes when the incident kept them.
    expect(incidentValue(t, lang, { kind: 'edge_no_backend', value: 55, threshold: 0 })).not.toContain('seoul-1')
    expect(incidentValue(t, lang, { kind: 'edge_no_backend', value: 55, threshold: 0, detail: { ingress_nodes: [{ id: 'node_a', name: 'seoul-1' }, { id: 'node_b' }] } })).toContain('seoul-1, node_b')
  })
  it('labels every notification event, including the alert events', () => {
    for (const e of NOTIFY_EVENTS) expect(t.notify.events[e], e).toBeTruthy()
  })
  it('words the last value of every storage incident', () => {
    const v = t.alerts.incidents.value
    expect(v.storage_member_offline).toBeTruthy()
    expect(v.storage_no_leader).toBeTruthy()
    expect(v.storage_no_quorum(1, 2)).toContain('2')
    expect(v.storage_repair(4)).toContain('4')
    expect(v.storage_disk('6.2', '10')).toContain('6.2')
    expect(v.storage_amplification('5.8')).toContain('5.8')
  })
  it('words mesh expiries in days and the days unit', () => {
    expect(t.alerts.dialog.daysUnit).toBeTruthy()
    for (const kind of ['mesh_cert_expiring', 'mesh_api_key_expiring']) {
      expect(incidentValue(t, lang, { kind, value: 13.9, threshold: 14 })).toMatch(/13\D+14/)
      expect(incidentValue(t, lang, { kind, value: -0.5, threshold: 14 })).toBe(t.alerts.incidents.value.mesh_expired)
    }
    expect(incidentValue(t, lang, { kind: 'mesh_control_down', value: 180, threshold: 0 })).toContain('3')
    for (const kind of ['mesh_version_conflict', 'mesh_upgrade_failed']) expect(incidentValue(t, lang, { kind, value: 0, threshold: 0 })).not.toContain('%')
  })
  it('labels the alert and monitor audit actions', () => {
    for (const a of ['alerts.rule_create', 'alerts.rule_update', 'alerts.rule_delete', 'alerts.incident_acknowledge', 'uptime.monitor_create', 'uptime.monitor_update', 'uptime.monitor_delete'])
      expect((t.audit.actions as Record<string, string>)[a], a).toBeTruthy()
  })
  it('names every monitor status, check error and offered interval', () => {
    for (const s of ['pending', 'up', 'degraded', 'down', 'paused']) expect(t.uptime.status[s], s).toBeTruthy()
    for (const c of ['timeout', 'dns', 'connect', 'tls', 'blocked', 'redirect', 'status', 'keyword', 'error']) expect(t.uptime.errorClass[c], c).toBeTruthy()
    for (const i of [30, 60, 300]) expect(t.uptime.intervals[i]).toBeTruthy()
    for (const r of [0, 3600, 14400, 86400]) expect(t.alerts.repeatOptions[r]).toBeTruthy()
  })
})
