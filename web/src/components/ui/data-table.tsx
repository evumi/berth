import { createColumnHelper, tableFeatures, useTable, type ColumnDef, type RowData } from '@tanstack/react-table'
import { cn } from '@/lib/utils'

export { TableSkeleton } from '../loading-skeleton'

// One feature set for every list in the app: plain rendering, no client sorting/paging
// (the API pages with cursors).
export const features = tableFeatures({})
export type Features = typeof features
export function columnHelper<T extends RowData>() {
  return createColumnHelper<Features, T>()
}

export interface ColumnMeta {
  className?: string
  /** Hidden below the sm breakpoint. */
  hideOnMobile?: boolean
}

// The portal's table: a pill-shaped header on the ground color, 52 px rows with hairlines, and a
// rounded hover band on clickable rows. It fills the width it is given: the header pill and the
// rows line up with whatever sits above (a search field, tabs, the page title). The scroller
// reaches 4px further on each side (negative margin, same padding) only so focus rings at the
// edges are not clipped.
export function DataTable<T extends RowData>({
  columns,
  data,
  getRowId,
  rowClassName,
  onRowClick,
  className,
  meta,
}: {
  columns: ColumnDef<Features, T, any>[]
  data: T[]
  getRowId?: (row: T) => string
  rowClassName?: (row: T) => string | undefined
  onRowClick?: (row: T) => void
  className?: string
  /** Column id → layout hints. */
  meta?: Record<string, ColumnMeta>
}) {
  const table = useTable({ features, columns, data, getRowId: getRowId ? (r) => getRowId(r) : undefined })
  const m = (id: string) => meta?.[id]
  // With columns hidden on phones, the last one still shown there closes the header pill.
  const ids = table.getAllLeafColumns().map((c) => c.id)
  const shownOnPhone = ids.filter((id) => !m(id)?.hideOnMobile)
  const phoneLast = shownOnPhone.length < ids.length ? shownOnPhone[shownOnPhone.length - 1] : undefined
  return (
    <div className={cn('relative -mx-1 min-w-0 overflow-x-auto p-1 scrollbar-thin', className)}>
      <table className="w-full border-separate border-spacing-0 font-desc text-base text-title">
        <thead>
          {table.getHeaderGroups().map((g) => (
            <tr key={g.id}>
              {g.headers.map((h) => (
                <th
                  key={h.id}
                  className={cn(
                    'h-9 whitespace-nowrap bg-bg px-2 text-left text-xs font-bold text-description first:rounded-l-full first:pl-3 last:rounded-r-full last:pr-3 sm:px-2.5 sm:first:pl-4 sm:last:pr-4',
                    m(h.column.id)?.hideOnMobile && 'hidden sm:table-cell',
                    h.column.id === phoneLast && 'max-sm:rounded-r-full max-sm:pr-3',
                    m(h.column.id)?.className,
                  )}
                >
                  {h.isPlaceholder ? null : <table.FlexRender header={h} />}
                </th>
              ))}
            </tr>
          ))}
        </thead>
        <tbody>
          {table.getRowModel().rows.map((row) => (
            <tr
              key={row.id}
              onClick={onRowClick ? () => onRowClick(row.original) : undefined}
              className={cn(
                'group/row [&:last-child>td]:border-b-0',
                onRowClick &&
                  'cursor-pointer [&:hover>td]:bg-fill-weak [&:hover>td:first-child]:rounded-l-md [&:hover>td:last-child]:rounded-r-md',
                rowClassName?.(row.original),
              )}
            >
              {row.getAllCells().map((cell) => (
                <td
                  key={cell.id}
                  className={cn(
                    'h-[52px] border-b border-border-light px-2 py-2 align-middle transition-colors first:pl-3 last:pr-3 sm:px-2.5 sm:first:pl-4 sm:last:pr-4',
                    m(cell.column.id)?.hideOnMobile && 'hidden sm:table-cell',
                    cell.column.id === phoneLast && 'max-sm:pr-3',
                    cell.column.id === phoneLast && onRowClick && 'max-sm:group-hover/row:rounded-r-md',
                    m(cell.column.id)?.className,
                  )}
                >
                  <table.FlexRender cell={cell} />
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}
