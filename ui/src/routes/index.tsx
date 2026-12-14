import { lazy, Suspense } from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { TideOverview } from '@/components/dashboard/tide'
import { OperationsOverview } from '@/components/dashboard/operations'
import { design } from '@/demo/design'

const FocusPreview = design === 'focus'
  ? lazy(() => import('@/components/dashboard/focus').then((m) => ({ default: m.FocusOverview })))
  : null

export const Route = createFileRoute('/')({
  component: FocusPreview
    ? () => <Suspense><FocusPreview /></Suspense>
    : design === 'operations' ? OperationsOverview : TideOverview,
})
