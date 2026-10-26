import { validVarKey } from './form'

/** Parses .env text: KEY=VALUE, optional `export `, quotes, # comments. */
export function parseDotenv(text: string): { items: { key: string; value: string }[]; bad: number[] } {
  const items: { key: string; value: string }[] = []
  const bad: number[] = []
  text.split(/\r?\n/).forEach((raw, i) => {
    const line = raw.trim()
    if (!line || line.startsWith('#')) return
    const m = line.replace(/^export\s+/, '').match(/^([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$/)
    if (!m) return bad.push(i + 1)
    let value = m[2]!
    const quoted = value.match(/^(['"])([\s\S]*)\1$/)
    if (quoted) value = quoted[1] === '"' ? quoted[2]!.replace(/\\n/g, '\n') : quoted[2]!
    else value = value.replace(/\s+#.*$/, '')
    const key = m[1]!
    if (!validVarKey(key) || !value) return bad.push(i + 1)
    const ex = items.findIndex((x) => x.key === key)
    if (ex >= 0) items.splice(ex, 1)
    items.push({ key, value })
  })
  return { items, bad }
}

