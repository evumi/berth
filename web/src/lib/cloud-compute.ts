import type { BillingUnit, BootstrapMode, CloudProviderKind, MachineState, ReusePolicy, RunnerExecutionMode, RunnerJobStatus } from './types'
import type { StatusTone } from '@/components/ui/badge'

export interface CloudProviderMeta {
  kind: CloudProviderKind
  label: string
  defaultBilling: BillingUnit
  defaultRegion: string
  defaultInstanceType: string
  supportsSpot: boolean
  credentialsPlaceholder: string
  configPlaceholder: string
}

export const CLOUD_PROVIDER_META: Record<CloudProviderKind, CloudProviderMeta> = {
  gcp: {
    kind: 'gcp',
    label: 'Google Cloud (GCE)',
    defaultBilling: 'second',
    defaultRegion: 'us-central1',
    defaultInstanceType: 'e2-standard-4',
    supportsSpot: true,
    credentialsPlaceholder: '{"type":"service_account","project_id":"my-proj","client_email":"berth@my-proj.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\\n..."}',
    configPlaceholder: '{"project_id":"my-proj","default_zone":"us-central1-a","network":"global/networks/default","disk_size_gb":50,"service_account":""}',
  },
  vultr: {
    kind: 'vultr',
    label: 'Vultr',
    defaultBilling: 'hour',
    defaultRegion: 'ewr',
    defaultInstanceType: 'vc2-2c-4gb',
    supportsSpot: false,
    credentialsPlaceholder: '{"api_key":"VULTR_API_KEY"}',
    configPlaceholder: '{"attach_vpc":[],"sshkey_id":[],"firewall_group_id":"","enable_ipv6":false,"backups":"disabled"}',
  },
  aws: {
    kind: 'aws',
    label: 'AWS EC2',
    defaultBilling: 'second',
    defaultRegion: 'us-east-1',
    defaultInstanceType: 'c7g.large',
    supportsSpot: true,
    credentialsPlaceholder: '{"access_key_id":"AKIA...","secret_access_key":"..."}',
    configPlaceholder: '{"region":"us-east-1","default_ami":"ami-xxx","subnet_id":"subnet-xxx","security_group_ids":["sg-xxx"],"key_name":""}',
  },
  hetzner: {
    kind: 'hetzner',
    label: 'Hetzner Cloud',
    defaultBilling: 'hour',
    defaultRegion: 'fsn1',
    defaultInstanceType: 'cax21',
    supportsSpot: false,
    credentialsPlaceholder: '{"api_token":"HETZNER_API_TOKEN"}',
    configPlaceholder: '{"ssh_keys":[],"firewalls":[],"networks":[],"default_image":"ubuntu-24.04"}',
  },
  oci: {
    kind: 'oci',
    label: 'Oracle Cloud (OCI)',
    defaultBilling: 'second',
    defaultRegion: 'us-ashburn-1',
    defaultInstanceType: 'VM.Standard.A1.Flex',
    supportsSpot: true,
    credentialsPlaceholder: '{"tenancy_ocid":"ocid1.tenancy...","user_ocid":"ocid1.user...","fingerprint":"aa:bb:...","private_key":"-----BEGIN PRIVATE KEY-----\\n..."}',
    configPlaceholder: '{"region":"us-ashburn-1","compartment_ocid":"ocid1.compartment...","subnet_ocid":"ocid1.subnet...","availability_domain":"xxxx:US-ASHBURN-AD-1","default_image_ocid":"ocid1.image..."}',
  },
}

export const CLOUD_PROVIDER_KINDS: readonly CloudProviderKind[] = ['gcp', 'vultr', 'aws', 'hetzner', 'oci']

export function defaultBillingForProvider(kind: CloudProviderKind): BillingUnit {
  return CLOUD_PROVIDER_META[kind]?.defaultBilling ?? 'second'
}

export function defaultReuseForPool(mode: BootstrapMode, billing: BillingUnit): ReusePolicy {
  if (mode === 'standalone_runner' && billing === 'hour') return 'same_org_hourly'
  return 'ephemeral_vm'
}

export function formatHourlyCost(cents: number): string {
  if (!cents || cents <= 0) return '$0.00/h'
  return `$${(cents / 100).toFixed(cents % 100 === 0 ? 2 : 3)}/h`
}

export function parseLabelList(raw: string): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  for (const part of raw.split(/[\s,]+/)) {
    const s = part.trim()
    if (!s || seen.has(s)) continue
    seen.add(s)
    out.push(s)
  }
  return out
}

export function machineStatusTone(state: MachineState): StatusTone {
  switch (state) {
    case 'ready':
      return 'live'
    case 'intent':
    case 'creating':
    case 'booting':
      return 'building'
    case 'draining':
    case 'deleting':
      return 'pending'
    case 'failed':
      return 'failed'
    case 'deleted':
    default:
      return 'idle'
  }
}

export function runnerJobTone(status: RunnerJobStatus): StatusTone {
  switch (status) {
    case 'completed':
      return 'live'
    case 'running':
    case 'provisioning':
      return 'building'
    case 'queued':
      return 'pending'
    case 'failed':
    case 'rejected':
      return 'failed'
    case 'cancelled':
    default:
      return 'idle'
  }
}

export function formatDurationSeconds(seconds: number): string {
  if (!seconds || seconds <= 0) return '0s'
  const mins = Math.floor(seconds / 60)
  const secs = Math.floor(seconds % 60)
  if (mins === 0) return `${secs}s`
  const hrs = Math.floor(mins / 60)
  if (hrs === 0) return `${mins}m ${secs}s`
  return `${hrs}h ${mins % 60}m`
}

export function runnerWorkflowSnippet(labels: string[]): string {
  const list = labels.length > 0 ? labels : ['self-hosted', 'berth']
  const rendered = list.map((l) => JSON.stringify(l)).join(', ')
  return `name: CI
on: [push, pull_request]

jobs:
  build-and-test:
    runs-on: [${rendered}]
    steps:
      - uses: actions/checkout@v4
      - run: echo "Running on Berth self-hosted runner"`
}

export const EXECUTION_MODES: readonly RunnerExecutionMode[] = ['auto', 'sandbox', 'dedicated_ci', 'vm']
