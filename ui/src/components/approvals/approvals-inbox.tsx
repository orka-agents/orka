import { useState } from 'react'
import { Link } from '@tanstack/react-router'
import { toast } from 'sonner'
import { Inbox } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { EmptyState } from '@/components/ui/empty-state'
import { ListAccessError } from '@/components/ui/list-access-error'
import { Skeleton } from '@/components/ui/skeleton'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { isTerminalInboxError, useInboxDecision, usePendingApprovals } from '@/hooks/use-attention'
import { isNotImplementedError } from '@/lib/api-client'
import { approvalsPartialText, deadlineText, incompleteText } from '@/lib/attention-lanes'
import { timeAgo } from '@/lib/time'
import { cn } from '@/lib/utils'
import type { AttentionItem } from '@/schemas/attention'

const sourceLabel = { parked: 'Parked sign-off', brokered: 'Brokered tool', worker: 'Agent tool' } as const

function ApprovalRow({ item, first }: { item: AttentionItem; first: boolean }) {
  const decision = useInboxDecision()
  const [settled, setSettled] = useState<string | null>(null)
  const approval = item.approval
  const task = item.task
  if (!approval || !task) return null
  const due = deadlineText(item.deadline)
  const busy = decision.isPending

  const decline = () => {
    decision.mutate(
      { taskName: task.name, taskUID: task.uid, approvalId: approval.id, decision: 'decline' },
      {
        onSuccess: (result) => {
          if (result.outcome === 'alreadyDecided') {
            setSettled('Already decided')
            toast.info(`Approval on ${task.name} was already decided`)
          } else {
            setSettled('Declined')
            toast.success(`Declined the request on ${task.name}`)
          }
        },
        onError: (error) => toast.error(`Could not decline: ${error instanceof Error ? error.message : 'request failed'}`),
      },
    )
  }

  return (
    <li
      className={cn(
        'flex flex-col gap-4 rounded-xl border bg-background p-5 sm:flex-row sm:items-center sm:justify-between',
        first && 'border-2 border-foreground shadow-hard',
      )}
    >
      <div className="min-w-0 space-y-1">
        <p className="text-base font-semibold leading-snug">{item.summary}</p>
        <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
          <Link to="/tasks/$taskId" params={{ taskId: task.name }} className="font-mono text-foreground underline-offset-2 hover:underline">
            {task.name}
          </Link>
          <Badge variant="outline">{sourceLabel[approval.source] ?? approval.source}</Badge>
          {approval.severity && <Badge variant="outline" className={cn(approval.severity === 'critical' && 'text-status-failed')}>{approval.severity}</Badge>}
          <span>requested {timeAgo(item.since)}</span>
          {due && <span className={cn('tabular-nums', due === 'overdue' && 'text-status-failed')}>{due}</span>}
        </div>
      </div>
      <div className="flex shrink-0 flex-wrap items-center gap-2">
        {settled ? (
          <span className="text-sm text-muted-foreground" role="status">{settled}</span>
        ) : (
          <>
            {approval.canApprove === true && (
              <Button asChild size="sm">
                <Link to="/tasks/$taskId" params={{ taskId: task.name }} search={{ tab: 'approvals' }}>
                  Review and approve
                </Link>
              </Button>
            )}
            {approval.canDecline === true && (
              <Button size="sm" variant="outline" onClick={decline} disabled={busy}>
                {busy ? 'Declining…' : 'Decline'}
              </Button>
            )}
            {approval.canApprove !== true && approval.canDecline !== true && (
              <Link to="/tasks/$taskId" params={{ taskId: task.name }} search={{ tab: 'approvals' }} className="text-sm text-primary underline">
                Open Task
              </Link>
            )}
          </>
        )}
      </div>
    </li>
  )
}

export function ApprovalsInbox() {
  const { data, isLoading, error, hasNextPage, fetchNextPage, isFetchingNextPage } = usePendingApprovals()
  const terminal = isTerminalInboxError(error)
  const shownError = error && (terminal || !data) ? error : null
  const staleError = error && !shownError ? error : null
  const pages = shownError ? [] : (data?.pages ?? [])
  const first = pages[0]
  const items = [...new Map(pages.flatMap((page) => page.items).map((item) => [item.id, item])).values()]
  const incomplete = pages.some((page) => page.incomplete)
  const incompleteReasons = [...new Set(pages.flatMap((page) => page.incompleteReasons ?? []))]
  const partial = pages.some((page) => page.sources?.approvals === 'partial')

  return (
    <Page>
      <PageHeader title="Approvals" description="Agents stop here when an action needs a person. Soonest deadline first." />
      {staleError && (
        <p className="text-sm text-status-failed" role="status">
          Couldn't refresh approvals ({staleError instanceof Error ? staleError.message : 'request failed'}). Showing the last loaded list.
        </p>
      )}
      {incomplete && (
        <p className="text-sm text-status-failed" role="status">{incompleteText(incompleteReasons)}</p>
      )}
      {partial && (
        <p className="text-sm text-status-failed" role="status">{approvalsPartialText} Their approvals are not listed.</p>
      )}
      {first && first.total > items.length && (
        <p className="text-sm text-muted-foreground" role="status">
          Showing {items.length.toLocaleString()} of {first.total.toLocaleString()} pending approvals.
        </p>
      )}
      {isLoading ? (
        <div className="space-y-3">
          {Array.from({ length: 3 }).map((_, i) => <Skeleton key={i} className="h-24 w-full rounded-xl" />)}
        </div>
      ) : shownError ? (
        isNotImplementedError(shownError) ? (
          <EmptyState icon={Inbox} headline="Approvals are unavailable" hint="Execution event storage is not enabled on this controller." />
        ) : (
          <ListAccessError error={shownError} resource="approvals" />
        )
      ) : items.length === 0 ? (
        <EmptyState
          icon={Inbox}
          headline={partial ? 'No pending approvals you can read' : 'No pending approvals'}
          hint={partial ? 'Requests on Tasks your token cannot read are not listed.' : 'Requests that need a decision appear here.'}
        />
      ) : (
        <>
          <ul className="flex flex-col gap-4" aria-label="Pending approvals">
            {items.map((item, index) => <ApprovalRow key={item.id} item={item} first={index === 0} />)}
          </ul>
          {hasNextPage && (
            <div className="flex justify-center pt-3">
              <Button variant="outline" size="sm" onClick={() => fetchNextPage()} disabled={isFetchingNextPage}>
                {isFetchingNextPage ? 'Loading…' : 'Load more'}
              </Button>
            </div>
          )}
        </>
      )}
    </Page>
  )
}
