import type { CertificateRecord } from '@/lib/types'

const time = (days: number) => new Date(Date.now() + days * 86_400_000).toISOString()
const validity = { issuer: "Let's Encrypt", not_before: time(-20), not_after: time(70), renew_after: time(40), updated_at: time(-1) }

// Public metadata only. Distinct HTTP-01, DNS-01 and pending/renewal-failure fixtures.
export const certificateRecords: CertificateRecord[] = [
  { id: 'record-panel', names: ['berth.example.com'], scope: 'platform', usages: ['platform'], status: 'issued', domains: ['berth.example.com'], ...validity },
  { id: 'record-preview', names: ['*.preview.harbor.example.com'], scope: 'platform', usages: ['preview', 'storage'], status: 'issued', provider_name: 'Platform DNS', domains: ['web.preview.harbor.example.com', 's3.preview.harbor.example.com'], ...validity },
  { id: 'record-shop-service', names: ['shop.example.com'], scope: 'project', org_id: 'org_harbor', org_name: '港湾科技', project_id: 'prj_shop', project_name: 'Online shop', usages: ['service'], status: 'issued', domains: ['shop.example.com'], ...validity },
  { id: 'record-shop-renewal', names: ['s3.shop.example.com'], scope: 'project', org_id: 'org_harbor', org_name: '港湾科技', project_id: 'prj_shop', project_name: 'Online shop', usages: ['storage'], status: 'failed', provider_name: 'Project DNS', attempts: 3, error: 'DNS provider rejected the renewal request.', retry_at: time(5 / 1440), domains: ['s3.shop.example.com'], ...validity },
  { id: 'record-blog-pending', names: ['blog.example.com'], scope: 'project', org_id: 'org_harbor', org_name: '港湾科技', project_id: 'prj_blog', project_name: 'Engineering blog', usages: ['service'], status: 'pending', attempts: 1, updated_at: time(0), domains: ['blog.example.com'] },
  { id: 'record-unbound', names: ['*.unbound.example.com'], scope: 'project', org_id: 'org_harbor', org_name: '港湾科技', project_id: 'prj_blog', project_name: 'Engineering blog', usages: [], status: 'issued', provider_name: 'Project DNS', ...validity },
]
