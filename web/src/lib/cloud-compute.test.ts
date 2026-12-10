import { describe, expect, it } from 'vitest'
import {
  CLOUD_PROVIDER_KINDS,
  CLOUD_PROVIDER_META,
  defaultBillingForProvider,
  defaultReuseForPool,
  formatDurationSeconds,
  formatHourlyCost,
  machineStatusTone,
  parseLabelList,
  runnerJobTone,
  runnerWorkflowSnippet,
} from './cloud-compute'
import { isPlatformSection, PLATFORM_SECTIONS } from '@/components/platform-settings-nav'
import { CLOUD_SECTIONS, currentCloudSection, isCloudSection } from '@/components/cloud-settings-nav'
import { currentGitSection, GIT_SECTIONS, isGitSection } from '@/components/git-settings-nav'

describe('cloud compute helpers', () => {
  it('registers all 5 cloud providers with billing defaults', () => {
    expect(CLOUD_PROVIDER_KINDS).toEqual(['gcp', 'vultr', 'aws', 'hetzner', 'oci'])
    expect(defaultBillingForProvider('gcp')).toBe('second')
    expect(defaultBillingForProvider('aws')).toBe('second')
    expect(defaultBillingForProvider('oci')).toBe('second')
    expect(defaultBillingForProvider('vultr')).toBe('hour')
    expect(defaultBillingForProvider('hetzner')).toBe('hour')
    for (const kind of CLOUD_PROVIDER_KINDS) {
      expect(CLOUD_PROVIDER_META[kind].label).toBeTruthy()
      expect(CLOUD_PROVIDER_META[kind].credentialsPlaceholder).toContain('{')
    }
  })

  it('defaults reuse policy to same_org_hourly only for hourly standalone runners', () => {
    expect(defaultReuseForPool('standalone_runner', 'hour')).toBe('same_org_hourly')
    expect(defaultReuseForPool('standalone_runner', 'second')).toBe('ephemeral_vm')
    expect(defaultReuseForPool('berth_node', 'hour')).toBe('ephemeral_vm')
    expect(defaultReuseForPool('berth_node', 'second')).toBe('ephemeral_vm')
  })

  it('parses comma/space separated labels and deduplicates', () => {
    expect(parseLabelList('self-hosted, berth, linux berth  arm64')).toEqual([
      'self-hosted',
      'berth',
      'linux',
      'arm64',
    ])
    expect(parseLabelList(' ,  ')).toEqual([])
  })

  it('formats hourly cost and durations cleanly', () => {
    expect(formatHourlyCost(0)).toBe('$0.00/h')
    expect(formatHourlyCost(5)).toBe('$0.050/h')
    expect(formatHourlyCost(100)).toBe('$1.00/h')
    expect(formatDurationSeconds(0)).toBe('0s')
    expect(formatDurationSeconds(42)).toBe('42s')
    expect(formatDurationSeconds(125)).toBe('2m 5s')
    expect(formatDurationSeconds(3665)).toBe('1h 1m')
  })

  it('maps machine and job states to status tones', () => {
    expect(machineStatusTone('ready')).toBe('live')
    expect(machineStatusTone('booting')).toBe('building')
    expect(machineStatusTone('draining')).toBe('pending')
    expect(machineStatusTone('failed')).toBe('failed')
    expect(machineStatusTone('deleted')).toBe('idle')

    expect(runnerJobTone('completed')).toBe('live')
    expect(runnerJobTone('running')).toBe('building')
    expect(runnerJobTone('queued')).toBe('pending')
    expect(runnerJobTone('rejected')).toBe('failed')
    expect(runnerJobTone('cancelled')).toBe('idle')
  })

  it('renders a valid GitHub Actions workflow YAML snippet', () => {
    const yaml = runnerWorkflowSnippet(['self-hosted', 'berth', 'docker'])
    expect(yaml).toContain('runs-on: ["self-hosted", "berth", "docker"]')
    expect(runnerWorkflowSnippet([])).toContain('runs-on: ["self-hosted", "berth"]')
  })

  it('moves cloud compute out of platform settings into dedicated tabbed cloud settings', () => {
    expect(PLATFORM_SECTIONS).not.toContain('cloudCompute')
    expect(isPlatformSection('cloudCompute')).toBe(false)
    expect(CLOUD_SECTIONS).toEqual(['providers', 'pools', 'machines', 'killSwitch'])
    expect(isCloudSection('providers')).toBe(true)
    expect(isCloudSection('pools')).toBe(true)
    expect(isCloudSection('machines')).toBe(true)
    expect(isCloudSection('killSwitch')).toBe(true)
    expect(isCloudSection('unknown')).toBe(false)
    expect(currentCloudSection({})).toBe('providers')
    expect(currentCloudSection({ section: 'machines' })).toBe('machines')
    expect(currentCloudSection({ section: 'invalid' })).toBe('providers')
  })

  it('splits git settings into tabs and gates the platform GitHub App tab to admins', () => {
    expect(GIT_SECTIONS).toEqual(['github', 'app', 'runners', 'gitlab', 'gitea'])
    expect(isGitSection('runners')).toBe(true)
    expect(isGitSection('unknown')).toBe(false)
    expect(currentGitSection({}, true)).toBe('github')
    expect(currentGitSection({ section: 'runners' }, false)).toBe('runners')
    expect(currentGitSection({ section: 'app' }, true)).toBe('app')
    expect(currentGitSection({ section: 'app' }, false)).toBe('github')
  })
})
