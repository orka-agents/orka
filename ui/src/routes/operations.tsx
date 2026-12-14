import { createFileRoute } from '@tanstack/react-router'
import { OperationsOverview } from '@/components/dashboard/operations'

export const Route = createFileRoute('/operations')({
  component: OperationsOverview,
})
