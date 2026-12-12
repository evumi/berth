import { gunzipSync } from 'node:zlib'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { droppedFiles, packStaticFiles, pickedFiles, selectSiteFiles } from './static-pack'

const item = (path: string, content = 'abc') => ({ path, file: new File([content], path.split('/').at(-1)!) })
const sized = (path: string, size: number) => ({ path, file: { size } as File })
const MiB = 1024 * 1024

describe('browser static upload', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('walks every directory batch before stripping exactly one wrapper', async () => {
    const leaf = (name: string) => ({ name, isFile: true, file: (resolve: (file: File) => void) => resolve(item(name).file) })
    const batches = [[leaf('index.html')], [leaf('other.html')], []]
    const dir = {
      name: 'dist',
      isDirectory: true,
      createReader: () => ({ readEntries: (resolve: (batch: unknown) => void) => resolve(batches.shift()) }),
    }
    const raw = await droppedFiles({ items: [{ kind: 'file', webkitGetAsEntry: () => dir }] } as unknown as DataTransfer)
    expect(raw.map((x) => x.path)).toEqual(['dist/index.html', 'dist/other.html'])
    expect((await selectSiteFiles(raw)).files.map((x) => x.path)).toEqual(['index.html', 'other.html'])
  })

  it('respects .berthignore, including negation, directory patterns and ignored metadata', async () => {
    const selected = await selectSiteFiles([
      item('dist/.berthignore', '# source maps\n*.map\ndrafts/\n!keep.map\nassets/**/*.txt'),
      ...[
        '.git/config',
        '.berth/site.json',
        'Thumbs.db',
        'drafts/file',
        'keep.map',
        '.DS_Store',
        'source.map',
        'assets/a/b.txt',
        'assets/index.html',
      ].map((path) => item('dist/' + path)),
    ])
    expect(selected.files.map((x) => x.path)).toEqual(['assets/index.html', 'keep.map'])
    expect(selected.bytes).toBe(6)
  })

  it.each([
    {
      name: 'class on a directory and an unreachable negated child',
      rules: '[Dd]rafts/\n!Drafts/publish.html',
      excluded: ['Drafts/publish.html', 'posts/drafts/secret.html'],
      included: ['index.html', 'posts/DRAFTS/notes.txt', 'notes/drafts'],
    },
    {
      name: 'basename and root-relative patterns after removing a leading slash',
      rules: '/note.txt\n/assets/tmp/\npublic/icons/*.png',
      excluded: ['note.txt', 'nested/note.txt', 'assets/tmp/file', 'public/icons/show.png'],
      included: ['nested/assets/tmp/file', 'other/public/icons/show.png', 'public/icons/in/show.png'],
    },
    {
      name: 'whole recursive components with zero or more directories',
      rules: 'assets/**/*.txt\n**/tmp/**/x.js\nnotes/a**b/*.map',
      excluded: ['assets/x.txt', 'assets/a/b/x.txt', 'tmp/x.js', 'src/tmp/path/sub/x.js', 'notes/ab/1.map'],
      included: ['other/assets/x.txt', 'notes/a/b/1.map', 'assets/x.js'],
    },
    {
      name: 'ordered negation and directory exclusions',
      rules: '# notes\r\n*.map\r\n!keep.map\r\ndrafts\r\n!drafts/file\r\n!public/\r\npublic/sub/hidden.map',
      excluded: ['a.map', 'drafts/file', 'src/drafts/file', 'public/sub/hidden.map'],
      included: ['a/keep.map', 'public/inside.map', 'public/sub/inside.map', 'visible.txt'],
    },
    {
      name: 're-including the directory itself permits the walk',
      rules: 'drafts/\n!drafts/\ndrafts/*.md\n!drafts/keep.md',
      excluded: ['drafts/hidden.md'],
      included: ['drafts/keep.md', 'drafts/sub/inside.md'],
    },
    {
      name: 'Unicode ranges and one code point per question mark',
      rules: '图?.txt\n[α-γ][0-9].md\nteam/[^0-9]/*\n[𐀀-𐀅].tmp',
      excluded: ['图𐀀.txt', 'γ2.md', 'team/字/a', '𐀂.tmp'],
      included: ['图ab.txt', 'βd.md', 'team/4/a', '𐀆.tmp'],
    },
    {
      name: 'Go escapes and invalid character classes',
      rules: '\\#hidden\n\\!important\n\\[note\\].txt\nliteral\\*.txt\n[\\-\\]]\n[bad\n[x-]\n[]\ntrailing\\',
      excluded: ['#hidden', '!important', '[note].txt', 'literal*.txt', '-', ']'],
      included: ['[bad', '[x-]', '[]', 'literal_.txt', 'trailing'],
    },
  ])('matches the CLI for $name', async ({ rules, included, excluded }) => {
    const result = await selectSiteFiles([
      item('dist/.berthignore', rules),
      ...[...included, ...excluded].map((path) => item('dist/' + path)),
    ])
    expect(result.files.map((f) => f.path)).toEqual([...included].sort())
  })

  it('limits ignore lines like the CLI scanner and does not recurse through wildcard runs', async () => {
    const paths = [item('dist/index.html'), item('dist/a/b/c/x.map')]
    await expect(selectSiteFiles([item('dist/.berthignore', 'a'.repeat(65536)), ...paths])).rejects.toMatchObject({
      code: 'read',
    })
    const selected = await selectSiteFiles([item('dist/.berthignore', '**/'.repeat(4000) + '*.map'), ...paths])
    expect(selected.files.map((f) => f.path)).toEqual(['index.html'])
  })

  it('writes POSIX USTAR headers with checksums, UTF-8 paths, padding and gzip progress', async () => {
    const folder = 'a'.repeat(98)
    const selected = await selectSiteFiles([item('dist/首页.html', '一'), item('dist/' + folder + '/data.bin', 'second')])
    const progress = vi.fn()
    const packed = await packStaticFiles(selected, progress)
    expect(packed.name).toBe('site.tar.gz')
    const data = gunzipSync(await packed.arrayBuffer())
    expect(data.length).toBe(3072)
    expect(progress).toHaveBeenLastCalledWith(data.length, data.length)
    expect(data.toString('utf8', 1024, 1035)).toBe('首页.html')
    expect(data.toString('utf8', 1536, 1539)).toBe('一')
    expect(data.toString('utf8', 0, 8)).toBe('data.bin')
    expect(data.toString('utf8', 345, 345 + folder.length)).toBe(folder)
    expect(data.subarray(-1024).every((b) => b === 0)).toBe(true)
    for (const start of [0, 1024]) {
      const header = data.subarray(start, start + 512)
      expect(header.toString('ascii', 257, 265)).toBe('ustar\0' + '00')
      const checksum = Number.parseInt(header.toString('ascii', 148, 154), 8)
      header.fill(32, 148, 156)
      expect(header.reduce((n, b) => n + b, 0)).toBe(checksum)
    }
  })

  it('produces identical archives for the same files in any input order', async () => {
    const files = [item('static/index.html'), item('static/app.css')]
    const one = await packStaticFiles(await selectSiteFiles(files))
    const two = await packStaticFiles(await selectSiteFiles(files.reverse()))
    expect(await one.arrayBuffer()).toEqual(await two.arrayBuffer())
  })

  it('falls back to tar without CompressionStream for a loose HTML file', async () => {
    vi.stubGlobal('CompressionStream', undefined)
    const selected = await selectSiteFiles(pickedFiles([item('report.html').file]))
    expect(selected.archive).toBe(false)
    const packed = await packStaticFiles(selected)
    expect(packed.name).toBe('site.tar')
    expect(await packed.slice(0, 11).text()).toBe('report.html')
  })

  it.each(['site.zip', 'site.tar.gz', 'site.tgz', 'site.tar'])('does not repack %s', async (name) => {
    const entry = item(name)
    const selected = await selectSiteFiles([entry])
    expect(await packStaticFiles(selected)).toBe(entry.file)
  })

  it.each([
    '../x',
    '/x',
    './bad',
    'dist/../x',
    'dist/.\\x',
    'dist/a\u0001',
    'dist/._berth_gz/x',
    'dist/.__berth_br/x',
    '_berth/x',
    'dist/_berth_manifest.json',
    'C:/x',
  ])('rejects %s', async (path) => {
    await expect(selectSiteFiles([item(path)])).rejects.toMatchObject({ code: 'path' })
  })

  it('rejects duplicates, empty selections, excessive counts, large files and total bytes', async () => {
    await expect(selectSiteFiles([item('a'), item('a')])).rejects.toMatchObject({ code: 'path' })
    await expect(selectSiteFiles([item('.git/config')])).rejects.toMatchObject({ code: 'empty' })
    await expect(selectSiteFiles(Array.from({ length: 20001 }, (_, i) => sized(String(i), 0)))).rejects.toMatchObject({
      code: 'count',
    })
    await expect(selectSiteFiles([sized('x', 32 * MiB + 1)])).rejects.toMatchObject({ code: 'size' })
    await expect(selectSiteFiles(Array.from({ length: 9 }, (_, i) => sized(String(i), 32 * MiB)))).rejects.toMatchObject({
      code: 'total',
    })
    await expect(selectSiteFiles([sized('site.zip', 256 * MiB + 1)])).rejects.toMatchObject({ code: 'total' })
  })
})
