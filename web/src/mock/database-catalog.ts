// Mirrors internal/panel/databases/catalog.go for the mock API (GET /database-catalog).
import type { DatabaseCatalog, DatabaseKind, DatabaseStorage, DatabaseVersion, Service } from '@/lib/types'

const v = (id: string, label: string, engine: string, image: string, mount_path: string, extra: Partial<DatabaseVersion> = {}): DatabaseVersion => ({
  id, label, engine, image, mount_path, default: false, max_members: 5, license: '', ...extra,
})

export const MOCK_DB_CATALOG: DatabaseCatalog = {
  engines: [
    { kind: 'postgres', port: 5432, url_variable: 'POSTGRES_URL', default_version: '17', memory_mb: 512, features: { replication: true, proxy: 'pgbouncer', probe: 'postgres', external_tls: true }, versions: [
      v('18', 'PostgreSQL 18', 'postgres', 'postgres:18.6-alpine', '/var/lib/postgresql', { eol: '2030-11', license: 'PostgreSQL' }),
      v('17', 'PostgreSQL 17', 'postgres', 'postgres:17.11-alpine', '/var/lib/postgresql/data', { default: true, eol: '2029-11', license: 'PostgreSQL' }),
      v('16', 'PostgreSQL 16', 'postgres', 'postgres:16.15-alpine', '/var/lib/postgresql/data', { eol: '2028-11', license: 'PostgreSQL' }),
      v('15', 'PostgreSQL 15', 'postgres', 'postgres:15.19-alpine', '/var/lib/postgresql/data', { eol: '2027-11', license: 'PostgreSQL' }),
    ] },
    { kind: 'mysql', port: 3306, url_variable: 'MYSQL_URL', default_version: '8.4', memory_mb: 1024, features: { replication: true, proxy: 'proxysql', probe: 'mysql', external_tls: true }, versions: [
      v('8.4', 'MySQL 8.4 LTS', 'mysql', 'mysql:8.4.13', '/var/lib/mysql', { default: true, eol: '2032-04', license: 'GPL-2.0' }),
      v('8.0', 'MySQL 8.0', 'mysql', 'mysql:8.0.46', '/var/lib/mysql', { eol: '2026-04', deprecated: true, license: 'GPL-2.0' }),
    ] },
    { kind: 'redis', port: 6379, url_variable: 'REDIS_URL', default_version: '7', memory_mb: 256, features: { replication: true, proxy: 'haproxy', probe: 'redis', external_tls: true }, versions: [
      v('8', 'Redis 8.4', 'redis', 'redis:8.4.8-alpine', '/data', { license: 'RSALv2/SSPLv1/AGPLv3' }),
      v('7', 'Redis 7.4', 'redis', 'redis:7.4.11-alpine', '/data', { default: true, license: 'RSALv2/SSPLv1' }),
      v('valkey-9', 'Valkey 9.0', 'valkey', 'valkey/valkey:9.0.7-alpine', '/data', { license: 'BSD-3-Clause' }),
      v('valkey-8', 'Valkey 8.1', 'valkey', 'valkey/valkey:8.1.11-alpine', '/data', { license: 'BSD-3-Clause' }),
    ] },
    { kind: 'mongodb', port: 27017, url_variable: 'MONGODB_URL', default_version: '8', memory_mb: 1024, features: { replication: true, probe: 'mongodb', external_tls: false }, versions: [
      v('8', 'MongoDB 8.0', 'mongodb', 'mongo:8.0.34', '/data/db', { default: true, eol: '2029-10', license: 'SSPLv1' }),
      v('7', 'MongoDB 7.0', 'mongodb', 'mongo:7.0.48', '/data/db', { eol: '2027-08', license: 'SSPLv1' }),
    ] },
    { kind: 'libsql', port: 8080, url_variable: 'LIBSQL_URL', default_version: '0.24', memory_mb: 256, features: { replication: false, external_tls: false }, versions: [
      v('0.24', 'libSQL server 0.24', 'libsql', 'ghcr.io/tursodatabase/libsql-server:v0.24.33', '/var/lib/sqld', { default: true, license: 'MIT' }),
    ] },
  ],
  storage: { driver: 'local', enforced: false, min_gb: 1, max_gb: 16384, warn_percent: 80 },
}

export function mockDbVersion(kind: DatabaseKind, id?: string): DatabaseVersion | undefined {
  const versions = MOCK_DB_CATALOG.engines.find((e) => e.kind === kind)?.versions ?? []
  return id ? versions.find((x) => x.id === id) : versions.find((x) => x.default)
}

/** A storage view: one deployed volume using 40% of a 10 GB threshold unless set otherwise. */
export function mockDbStorage(s: Service, environment: string): DatabaseStorage {
  const data = s.volumes?.find((x) => x.name === 'data')
  const size = data?.size_gb ?? 0
  const used = 4 * 1024 ** 3
  const limit = size * 1024 ** 3
  return {
    service_id: s.id, environment_id: environment, persistent: true, driver: 'local', enforced: false, size_gb: size, warn_percent: 80,
    mount_path: data?.mount_path ?? '/data',
    volumes: [{ member: 0, role: 'primary', node_id: 'nod_hk1', volume: `berth-${s.org_id}-${s.id}-${environment}-data`, used_bytes: used, measured_at: new Date().toISOString(),
      state: size === 0 ? 'ok' : used >= limit ? 'over' : used * 100 >= limit * 80 ? 'warning' : 'ok' }],
    backups: { schedule_hour: 3, target_configured: true, last_succeeded_at: new Date(Date.now() - 6 * 3600_000).toISOString(), last_succeeded_size_bytes: 12_345_678 },
  }
}
