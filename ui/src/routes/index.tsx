import { createFileRoute } from '@tanstack/react-router'
import { TideOverview } from '@/components/dashboard/tide'

export const Route = createFileRoute('/')({
  component: TideOverview,
})
