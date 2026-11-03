type DNSCandidate = { host: string; type: string; value: string }

// Group only direct children of an explicitly suggested wildcard. Do not invent
// broader wildcards for custom domains or assume coverage across DNS delegations.
export function groupIngressDNS<T extends DNSCandidate>(records: T[]) {
  const groups = records.map((record) => ({ record, covered: [] as T[] }))
  const wildcards = new Map(
    groups
      .filter(({ record }) => record.host.startsWith('*.'))
      .map((group) => [key(group.record), group]),
  )
  return groups.filter((group) => {
    const { record } = group
    if (record.host.startsWith('*.')) return true
    const dot = record.host.indexOf('.')
    if (dot < 0) return true
    const parent = wildcards.get(
      key({ ...record, host: `*${record.host.slice(dot)}` }),
    )
    if (!parent) return true
    parent.covered.push(record)
    return false
  })
}

function key(record: DNSCandidate) {
  return `${record.host.toLowerCase().replace(/\.$/, '')}|${record.type}|${record.value}`
}
