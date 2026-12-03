import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { RoutePending } from '@/components/landing/skeleton'

// Public: benchmark overview never asks for a session and stays out of the console bundle.
const BenchmarkPage = React.lazy(() => import('@/components/benchmark/benchmark'))

export const Route = createFileRoute('/benchmark')({
  head: () => ({ meta: [{ title: 'Berth Benchmark' }] }),
  pendingComponent: RoutePending,
  component: Benchmark,
})

function Benchmark() {
  return (
    <React.Suspense fallback={<RoutePending />}>
      <BenchmarkPage />
    </React.Suspense>
  )
}
