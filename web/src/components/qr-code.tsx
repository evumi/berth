import * as React from 'react'
import { encodeQr, qrPath } from '@/lib/qr'

/**
 * A QR code as one SVG path, drawn locally: the text never leaves the browser. Scanners need dark
 * modules on a light ground whatever the theme, so the tile is white with black modules on
 * purpose (the one place the app uses raw colors). Renders nothing when the text is too long.
 */
export function QrCode({ value, label, size = 176, className }: { value: string; label: string; size?: number; className?: string }) {
  const qr = React.useMemo(() => encodeQr(value), [value])
  if (!qr) return null
  const quiet = 4
  const n = qr.size + quiet * 2
  return (
    <svg
      role="img"
      aria-label={label}
      viewBox={`0 0 ${n} ${n}`}
      width={size}
      height={size}
      shapeRendering="crispEdges"
      className={className}
    >
      <rect width={n} height={n} fill="#fff" />
      <path d={qrPath(qr, quiet)} fill="#000" />
    </svg>
  )
}
