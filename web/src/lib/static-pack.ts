// Keep browser uploads deterministic. The panel validates every path again before staging.
const MiB = 1024 * 1024
const maxBytes = 256 * MiB
const maxCount = 20_000
const utf8 = new TextEncoder()
const skip = new Set(['.git', '.berth', '.DS_Store', 'Thumbs.db'])
const reserved = new Set(['_berth', '_berth_manifest.json', '.__berth_br', '.__berth_gz', '._berth_br', '._berth_gz'])

export interface SiteFile {
  path: string
  file: File
}
export type PackErrorCode = 'empty' | 'path' | 'size' | 'count' | 'total' | 'read'
export class StaticPackError extends Error {
  constructor(readonly code: PackErrorCode) {
    super(code)
  }
}
export type PackProgress = (bytes: number, total: number) => void

export function pickedFiles(files: FileList | readonly File[]): SiteFile[] {
  return Array.from(files, (file) => ({ path: file.webkitRelativePath || file.name, file }))
}

// Drag stores are readable only during the drop event. Capture ALL entries before awaiting,
// and exhaust readEntries (Chromium returns directories in batches of 100).
export async function droppedFiles(data: DataTransfer): Promise<SiteFile[]> {
  const entries = Array.from(data.items ?? [])
    .filter((i) => i.kind === 'file')
    .map((i) => i.webkitGetAsEntry?.())
  if (!entries.some(Boolean)) return pickedFiles(data.files)
  const files: SiteFile[] = []
  async function visit(entry: FileSystemEntry, prefix: string) {
    if (skip.has(entry.name)) return
    const path = prefix + entry.name
    if (entry.isDirectory) {
      const reader = (entry as FileSystemDirectoryEntry).createReader()
      for (;;) {
        const batch = await new Promise<FileSystemEntry[]>((resolve, reject) => reader.readEntries(resolve, reject))
        if (!batch.length) return
        for (const child of batch) await visit(child, path + '/')
      }
    }
    if (!entry.isFile) throw new StaticPackError('read')
    const file = await new Promise<File>((resolve, reject) => (entry as FileSystemFileEntry).file(resolve, reject))
    files.push({ path, file })
  }
  for (const entry of entries) {
    if (!entry) throw new StaticPackError('read')
    await visit(entry, '')
  }
  return files
}

// Match the CLI's path.Match grammar within each path component. Store code
// points so '?' and ranges count one Unicode character, including astral ones.
type Atom = number | '?' | { negated: boolean; ranges: [number, number][] }
type Segment = (Atom | null)[]
type IgnoreRule = { include: boolean; directory: boolean; parts: (Segment | null)[] }

function parseSegment(part: string): Segment | undefined {
  const chars = Array.from(part)
  const tokens: Segment = []
  let i = 0
  const rangeChar = () => {
    let c = chars[i++]
    if (c === '-' || c === ']') return
    if (c === '\\') c = chars[i++]
    return c?.codePointAt(0)
  }
  while (i < chars.length) {
    let c = chars[i++]!
    if (c === '*') {
      if (tokens.at(-1) !== null) tokens.push(null)
    } else if (c === '?') tokens.push('?')
    else if (c === '[') {
      const negated = chars[i] === '^'
      if (negated) i++
      const ranges: [number, number][] = []
      while (i < chars.length && chars[i] !== ']') {
        const lo = rangeChar()
        if (lo === undefined) return
        let hi = lo
        if (chars[i] === '-') {
          i++
          const end = rangeChar()
          if (end === undefined) return
          hi = end
        }
        ranges.push([lo, hi])
      }
      if (!ranges.length || chars[i++] !== ']') return
      tokens.push({ negated, ranges })
    } else {
      if (c === '\\') {
        if (i === chars.length) return
        c = chars[i++]!
      }
      tokens.push(c.codePointAt(0)!)
    }
  }
  return tokens
}

// null denotes '*' between code points, or a whole '**' between path segments.
// Retry only the last wildcard, never a recursive search or a user-supplied regexp.
function matchSequence<T, V>(pattern: (T | null)[], values: V[], matches: (token: T, value: V) => boolean, end = values.length) {
  let i = 0,
    j = 0,
    star = -1,
    retry = 0
  while (j < end) {
    const token = pattern[i]
    if (token === null) {
      star = i++
      retry = j
    } else if (token !== undefined && matches(token, values[j]!)) {
      i++
      j++
    } else if (star >= 0) {
      i = star + 1
      j = ++retry
    } else return false
  }
  while (pattern[i] === null) i++
  return i === pattern.length
}

function matchAtom(atom: Atom, code: number) {
  if (typeof atom === 'number') return atom === code
  if (atom === '?') return true
  return atom.ranges.some(([lo, hi]) => lo <= code && code <= hi) !== atom.negated
}

function matchSegment(segment: Segment, codes: number[]) {
  return matchSequence(segment, codes, matchAtom)
}

function ignoreRules(text: string) {
  const rules: IgnoreRule[] = []
  lines: for (const raw of text.split('\n')) {
    // Go's bufio.Scanner rejects oversized lines instead of silently dropping rules.
    if (utf8.encode(raw).length >= 64 * 1024) throw new StaticPackError('read')
    let line = raw.trim()
    if (!line || line.startsWith('#')) continue
    const include = line.startsWith('!')
    if (include) line = line.slice(1)
    const directory = line.endsWith('/')
    if (directory) line = line.slice(0, -1)
    if (line.startsWith('/')) line = line.slice(1)
    if (!line) continue
    const parts: IgnoreRule['parts'] = []
    for (const part of line.split('/')) {
      if (part === '**' && line.includes('/')) parts.push(null)
      else {
        const segment = parseSegment(part)
        if (!segment) continue lines // Go path.Match treats malformed rules as non-matches.
        parts.push(segment)
      }
    }
    rules.push({ include, directory, parts })
  }
  return (names: string[]) => {
    if (!rules.length) return false
    const path = names.map((name) => Array.from(name, (c) => c.codePointAt(0)!))
    // FileList is flat. Mirror WalkDir: evaluate every directory before its
    // children, so a later file-level negation cannot revive a skipped tree.
    const parentRules = new Set<IgnoreRule>()
    for (let depth = 1; depth <= path.length; depth++) {
      const file = depth === path.length
      let ignored = false
      for (const rule of rules) {
        if (file && rule.directory) {
          if (parentRules.has(rule)) ignored = !rule.include
          continue
        }
        // The CLI drops one leading '/' before deciding whether to match the
        // basename at every depth or the full path from the selected root.
        const match =
          rule.parts.length === 1
            ? matchSegment(rule.parts[0]!, path[depth - 1]!)
            : matchSequence(rule.parts, path, matchSegment, depth)
        if (!match) continue
        if (rule.directory) parentRules.add(rule)
        ignored = !rule.include
      }
      if (ignored) return true
    }
    return false
  }
}

export interface StaticSelection {
  files: SiteFile[]
  bytes: number
  archive: boolean
}

export function validStaticPath(path: string) {
  return path.split('/').every(n => n && n !== '.' && n !== '..' && !reserved.has(n) && !/^[a-z]:|[\\\p{Cc}]/iu.test(n))
}

export async function selectSiteFiles(raw: SiteFile[]): Promise<StaticSelection> {
  const single = raw.length === 1 && !raw[0]!.path.includes('/')
  const archive = single && /\.(zip|tar|tar\.gz|tgz)$/i.test(raw[0]!.path)
  const root = raw[0]?.path.split('/')[0] + '/'
  const strip = !skip.has(root.slice(0, -1)) && raw.every((f) => f.path.startsWith(root))
  // Check original components before stripping the directory chosen by the user.
  if (raw.some(item => !validStaticPath(item.path))) throw new StaticPackError('path')
  const entries = raw.map(({ path, file }) => ({ path: strip ? path.slice(root.length) : path, file }))
  const ignore = entries.find((f) => f.path === '.berthignore')?.file
  if (ignore && ignore.size > MiB) throw new StaticPackError('size')
  const ignored = ignoreRules(ignore ? await ignore.text() : '')
  const seen = new Set<string>()
  const files: SiteFile[] = []
  let bytes = 0
  for (const item of entries) {
    const names = item.path.split('/')
    if (item.path === '.berthignore' || names.some((n) => skip.has(n)) || ignored(names)) continue
    if (seen.has(item.path)) throw new StaticPackError('path')
    seen.add(item.path)
    if (files.length >= maxCount) throw new StaticPackError('count')
    if (!archive && item.file.size > 32 * MiB) throw new StaticPackError('size')
    bytes += item.file.size
    if (bytes > maxBytes) throw new StaticPackError('total')
    files.push(item)
  }
  if (!files.length) throw new StaticPackError('empty')
  // FileList and readEntries can enumerate the same directory in different orders.
  files.sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0))
  return { files, bytes, archive }
}

function tarHeader({ path, file }: SiteFile) {
  const bytes = new Uint8Array(512)
  const write = (offset: number, text: string) => bytes.set(utf8.encode(text), offset)
  if (utf8.encode(path).length <= 100) write(0, path)
  else {
    const slash = [...path.matchAll(/\//g)].find(
      ({ index }) => utf8.encode(path.slice(0, index)).length <= 155 && utf8.encode(path.slice(index + 1)).length <= 100,
    )
    if (!slash) throw new StaticPackError('path')
    write(345, path.slice(0, slash.index))
    write(0, path.slice(slash.index + 1))
  }
  write(100, '0000644')
  write(108, '0000000')
  write(116, '0000000')
  write(124, file.size.toString(8).padStart(11, '0'))
  write(136, '00000000000')
  bytes.fill(32, 148, 156)
  write(156, '0')
  write(257, 'ustar\0' + '00')
  write(
    148,
    bytes
      .reduce((sum, b) => sum + b, 0)
      .toString(8)
      .padStart(6, '0') + '\0 ',
  )
  return bytes
}

export async function packStaticFiles(selection: StaticSelection, progress?: PackProgress) {
  const { files, bytes, archive } = selection
  if (archive) return files[0]!.file
  const parts: BlobPart[] = []
  for (const entry of files) {
    parts.push(tarHeader(entry), entry.file)
    const padding = (512 - (entry.file.size % 512)) % 512
    if (padding) parts.push(new Uint8Array(padding))
  }
  parts.push(new Uint8Array(1024))
  const tar = new Blob(parts, { type: 'application/x-tar' })
  if (typeof CompressionStream === 'undefined') {
    progress?.(bytes, bytes)
    if (tar.size > maxBytes) throw new StaticPackError('total')
    return new File([tar], 'site.tar', { type: tar.type })
  }
  let packed = 0
  const gz = tar
    .stream()
    .pipeThrough(
      new TransformStream<Uint8Array<ArrayBuffer>, Uint8Array<ArrayBuffer>>({
        transform(chunk, controller) {
          packed += chunk.length
          progress?.(packed, tar.size)
          controller.enqueue(chunk)
        },
      }),
    )
    .pipeThrough(new CompressionStream('gzip'))
  const compressed = await new Response(gz).blob()
  if (compressed.size > maxBytes) throw new StaticPackError('total')
  return new File([compressed], 'site.tar.gz', { type: 'application/gzip' })
}
