import type { WorkerFile } from '@/lib/worker'

/** A slim copy of the blog template's layout, enough to exercise the app workbench. */
export const blogAppFiles: WorkerFile[] = [
  { path: 'berth.json', content: JSON.stringify({ worker: { framework: 'tanstack-start', build: ['bun', 'run', 'build'], entry: 'dist/server/server.js', assets: 'dist/client' }, capabilities: ['kv', 'storage'], buckets: [{ name: 'media', permission: 'write' }], predeploy: ['bun', 'run', 'db:migrate'] }, null, 2) + '\n' },
  { path: 'package.json', content: JSON.stringify({ name: 'berth-template-blog', private: true, type: 'module', scripts: { build: 'vite build', 'db:migrate': 'bun run scripts/migrate.ts', 'db:seed': 'bun run scripts/seed.ts' }, dependencies: { '@tanstack/react-router': '^1.130.0', '@tanstack/react-start': '^1.130.0', '@libsql/client': '^0.15.0', 'drizzle-orm': '^0.44.0', react: '^19.1.0', 'react-dom': '^19.1.0' }, devDependencies: { typescript: '^5.9.0', vite: '^7.0.0' } }, null, 2) + '\n' },
  { path: 'bun.lock', content: '{\n  "lockfileVersion": 1,\n  "workspaces": {}\n}\n' },
  { path: 'tsconfig.json', content: '{\n  "compilerOptions": {\n    "jsx": "react-jsx",\n    "strict": true,\n    "paths": { "@/*": ["./src/*"] }\n  }\n}\n' },
  { path: 'README.md', content: '# Blog\n\nA TanStack Start blog on D2. Edit anything here and publish.\n\n- `bun run db:migrate` runs before every deployment (berth.json predeploy).\n- `bun run db:seed` adds sample posts.\n' },
  { path: 'src/routes/__root.tsx', content: "import { Outlet, createRootRoute } from '@tanstack/react-router'\n\nexport const Route = createRootRoute({ component: () => <Outlet /> })\n" },
  { path: 'src/routes/index.tsx', content: "import { createFileRoute } from '@tanstack/react-router'\nimport { listPosts } from '@/db/posts'\n\nexport const Route = createFileRoute('/')({\n  loader: () => listPosts(),\n  component: Home,\n})\n\nfunction Home() {\n  const posts = Route.useLoaderData()\n  return (\n    <main>\n      <h1>Blog</h1>\n      {posts.map((post) => <article key={post.id}><h2>{post.title}</h2></article>)}\n    </main>\n  )\n}\n" },
  { path: 'src/db/posts.ts', content: "import { db } from './client'\nimport { posts } from './schema'\n\nexport const listPosts = () => db.select().from(posts)\n" },
  { path: 'src/db/schema.ts', content: "import { integer, sqliteTable, text } from 'drizzle-orm/sqlite-core'\n\nexport const posts = sqliteTable('posts', {\n  id: integer('id').primaryKey(),\n  title: text('title').notNull(),\n})\n" },
  { path: 'drizzle/0000_init.sql', content: 'CREATE TABLE `posts` (\n  `id` integer PRIMARY KEY NOT NULL,\n  `title` text NOT NULL\n);\n' },
  { path: 'src/styles.css', content: 'main {\n  max-width: 42rem;\n  margin: 0 auto;\n}\n' },
]

// Compact inputs exercise presentation formatting without replacing their saved source bytes.
export const compactAppFiles: WorkerFile[] = [
  ...blogAppFiles.filter(file => !['package.json', 'tsconfig.json', 'README.md', 'src/styles.css'].includes(file.path)),
  { path: 'package.json', content: '{"name":"format-fixture","scripts":{"build":"vite build"}}' },
  { path: 'numbers.json', content: '{"large":9007199254740993,"enabled":true}' },
  { path: 'tsconfig.json', content: '{/* keep config comment */"compilerOptions":{"strict":true,},}' },
  { path: 'settings.jsonc', content: '{// keep comment\n"enabled":true,}' },
  { path: 'src/styles.css', content: 'main{color:red;margin:0}' },
  { path: 'theme.scss', content: '$color:red;.box{color:$color;&:hover{color:blue}}' },
  { path: 'index.html', content: '<main><h1>Title</h1><p>Hello</p></main>' },
  { path: 'README.md', content: '#    Title\n\n-   first\n-   second\n' },
  { path: 'config.yaml', content: 'items: [first,second]\n' },
  { path: 'invalid.json', content: '{"broken":}' },
]
