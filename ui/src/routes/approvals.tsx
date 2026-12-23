import { createFileRoute } from '@tanstack/react-router'
import { ApprovalsInbox } from '@/components/approvals/approvals-inbox'

export const Route = createFileRoute('/approvals')({
  validateSearch: (search: Record<string, unknown>): { review?: string } =>
    typeof search.review === 'string' && search.review ? { review: search.review } : {},
  component: ApprovalsPage,
})

function ApprovalsPage() {
  const { review } = Route.useSearch()
  return <ApprovalsInbox key={review} review={review} />
}
