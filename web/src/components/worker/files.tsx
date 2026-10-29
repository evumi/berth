import * as React from 'react'
import { ChevronDown, ChevronRight, FileCode2, Folder } from 'lucide-react'
import type { WorkerFile } from '@/lib/worker'
import { cn } from '@/lib/utils'
import { useWorkerText } from './text'

type Node = { path: string; name: string; file?: WorkerFile; children: Map<string, Node> }
function tree(files: WorkerFile[]): Node {
  const root: Node = { path: '', name: '', children: new Map() }
  for (const file of files) {
    let parent = root
    const parts = file.path.split('/')
    parts.forEach((name, index) => {
      const path = parts.slice(0, index + 1).join('/')
      let node = parent.children.get(name)
      if (!node) { node = { path, name, children: new Map() }; parent.children.set(name, node) }
      if (index === parts.length - 1) node.file = file
      parent = node
    })
  }
  return root
}

export function WorkerFiles({ files, saved, selected, search, onSelect }: { files: WorkerFile[]; saved: WorkerFile[]; selected: string; search: string; onSelect: (path: string) => void }) {
  const w = useWorkerText()
  const root = React.useMemo(() => tree(files.filter((file) => file.path.toLowerCase().includes(search.toLowerCase()))), [files, search])
  return <div className="min-h-20 flex-1 overflow-auto px-1.5 py-1">{root.children.size ? <Nodes node={root} saved={saved} selected={selected} onSelect={onSelect} depth={0} searching={!!search} /> : <p className="px-3 py-5 text-xs text-helper">{w.noFiles}</p>}</div>
}
function Nodes({ node, saved, selected, onSelect, depth, searching }: { node: Node; saved: WorkerFile[]; selected: string; onSelect: (path: string) => void; depth: number; searching: boolean }) {
  const w = useWorkerText()
  return <>{[...node.children.values()].sort((a, b) => Number(!!a.file) - Number(!!b.file) || a.name.localeCompare(b.name)).map((child) => child.file ? <button key={child.path} type="button" title={child.path} aria-label={child.path} aria-current={child.path === selected ? 'true' : undefined} onClick={() => onSelect(child.path)} style={{ paddingLeft: 12 + depth * 12 }} className={cn('flex w-full items-center gap-2 py-1.5 pr-3 text-left text-xs text-subtitle hover:bg-fill-weak', child.path === selected && 'bg-fill-weak text-title')}><FileCode2 className="size-3.5 shrink-0 text-helper" /><span className="min-w-0 truncate font-mono">{child.name}</span>{saved.find((file) => file.path === child.path)?.content !== child.file.content && <span className="ml-auto size-1.5 shrink-0 rounded-full bg-warning" aria-label={w.unsaved} />}</button> : <Directory key={child.path} node={child} saved={saved} selected={selected} onSelect={onSelect} depth={depth} searching={searching} />)}</>
}
function Directory(props: React.ComponentProps<typeof Nodes>) {
  // A whole app has deep trees: open the top level and the way to the selected file.
  const [expanded, setExpanded] = React.useState(props.depth === 0 || props.selected.startsWith(props.node.path + '/'))
  const open = expanded || props.searching
  return <div><button type="button" onClick={() => setExpanded(!expanded)} aria-expanded={open} style={{ paddingLeft: 10 + props.depth * 12 }} className="flex w-full items-center gap-1.5 py-1.5 pr-3 text-left text-[11px] text-description hover:bg-fill-weak">{open ? <ChevronDown className="size-3" /> : <ChevronRight className="size-3" />}<Folder className="size-3.5" /><span className="truncate font-mono">{props.node.name}</span></button>{open && <Nodes {...props} depth={props.depth + 1} />}</div>
}
