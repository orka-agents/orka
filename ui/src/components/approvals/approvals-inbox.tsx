import { useEffect, useRef, useState, type KeyboardEvent } from 'react'
import { Link } from '@tanstack/react-router'
import { toast } from 'sonner'
import { ArrowRight, ChevronDown, ChevronLeft, ChevronRight, Clock3, Hand, Inbox } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { EmptyState } from '@/components/ui/empty-state'
import { ListAccessError } from '@/components/ui/list-access-error'
import { Skeleton } from '@/components/ui/skeleton'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { isTerminalInboxError, useInboxDecision, usePendingApprovals } from '@/hooks/use-attention'
import { useTaskApprovals } from '@/hooks/use-execution-events'
import { useTask } from '@/hooks/use-tasks'
import { RequestContext } from './request-context'
import { isNotFoundError, isNotImplementedError } from '@/lib/api-client'
import { approvalsPartialText, deadlineText, incompleteText } from '@/lib/attention-lanes'
import { timeAgo } from '@/lib/time'
import { cn } from '@/lib/utils'
import type { AttentionItem } from '@/schemas/attention'

const sourceLabel = { parked: 'Parked sign-off', brokered: 'Brokered tool', worker: 'Agent tool' } as const

type RequestItem = AttentionItem & Required<Pick<AttentionItem, 'task' | 'approval'>>

function RequestReview({ item }: { item: RequestItem }) {
  const decision = useInboxDecision()
  const [settled, setSettled] = useState<string | null>(null)
  const approval = item.approval
  const task = item.task
  const taskQuery = useTask(task.name, 15000)
  const details = useTaskApprovals(task.name, { pollIntervalMs: 15000, taskUid: task.uid })
  const current = taskQuery.error ? undefined : taskQuery.data
  const requests = details.error ? undefined : details.data
  const pending = requests?.approvals.find((entry) => entry.id === approval.id && entry.status === 'pending')
  const title = pending?.action || approval.action || item.summary
  const reason = pending?.riskSummary || item.reason
  const replaced = (current?.metadata.uid && current.metadata.uid !== task.uid) || (requests?.taskUID && requests.taskUID !== task.uid)
  const review = { tab: 'approvals', approvalId: approval.id, taskUid: task.uid }
  if (!settled && (replaced || isNotFoundError(taskQuery.error) || isNotFoundError(details.error) || (requests && !pending))) {
    return <MissingRequest />
  }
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
    <article aria-labelledby="approval-title" className="flex min-w-0 flex-col gap-5 p-5 @max-[365px]:p-4 @min-[760px]:px-8 @min-[760px]:py-7 @min-[1024px]:px-10">
      <div className="flex flex-wrap items-center justify-between gap-2 text-[13px]">
        <span className="inline-flex items-center gap-1.5 font-semibold text-status-pending">
          <Hand className="size-4" aria-hidden="true" />
          {sourceLabel[approval.source] ?? approval.source}
        </span>
        {approval.severity && <Badge variant="outline" className={cn(approval.severity === 'critical' && 'text-status-failed')}>{approval.severity}</Badge>}
        <span className={cn('ml-auto inline-flex items-center gap-1.5 font-medium text-muted-foreground tabular-nums', due === 'overdue' && 'text-status-failed')}>
          <Clock3 className="size-3.5" aria-hidden="true" />
          <span className="first-letter:uppercase">{due || timeAgo(item.since)}</span>
        </span>
      </div>
      <div className="space-y-3 [overflow-wrap:anywhere]">
        <h2 id="approval-title" aria-live="polite" className="max-w-[36ch] text-2xl leading-[1.16] font-bold tracking-[-0.035em] @min-[960px]:text-[30px]">
          {title}
        </h2>
        {reason && reason !== title && <p className="max-w-[60ch] text-[15px] leading-relaxed text-muted-foreground">{reason}</p>}
        {details.error && <p className="text-sm text-muted-foreground" role="status">Additional request details could not be loaded.</p>}
      </div>
      <RequestContext item={item} task={replaced ? undefined : current} approval={pending} />
      <div className="mt-auto flex flex-wrap items-center gap-2 @max-[365px]:[&>*]:flex-1">
        {settled ? (
          <span className="text-sm text-muted-foreground" role="status">{settled}</span>
        ) : (
          <>
            {approval.canApprove === true && (
              <Button asChild size="lg" className="h-11">
                <Link to="/tasks/$taskId" params={{ taskId: task.name }} search={review}>
                  Review and approve <ArrowRight aria-hidden="true" />
                </Link>
              </Button>
            )}
            {approval.canDecline === true && (
              <Button variant="ghost" size="lg" className="h-11" onClick={decline} disabled={busy}>
                {busy ? 'Declining…' : 'Decline'}
              </Button>
            )}
            {approval.canApprove !== true && (
              <Button asChild variant="outline" size="lg" className="h-11">
                <Link to="/tasks/$taskId" params={{ taskId: task.name }} search={review}>Open Task</Link>
              </Button>
            )}
          </>
        )}
      </div>
    </article>
  )
}

function MissingRequest({ more = false }: { more?: boolean }) {
  return (
    <div role="status" className="flex min-w-0 flex-col items-start justify-center gap-2 p-6 @min-[760px]:p-10">
      <h2 className="text-xl font-bold">Request unavailable</h2>
      <p className="max-w-[50ch] text-sm leading-relaxed text-muted-foreground">
        {more ? 'This request is not in the loaded approvals. Load more to check later requests.' : 'This request is no longer pending or is unavailable in this namespace.'}
      </p>
    </div>
  )
}

function DecisionWindow({ item, updated }: { item: RequestItem; updated: number }) {
  const start = Date.parse(item.since)
  const end = Date.parse(item.deadline ?? '')
  if (!Number.isFinite(start) || !Number.isFinite(end) || end <= start) return null
  const remaining = Math.min(100, Math.max(0, 100 * (end - updated) / (end - start)))
  const options: Intl.DateTimeFormatOptions = {
    month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit',
  }
  return (
    <div className="space-y-3 p-5">
      <p className="label-mono text-muted-foreground">Decision window</p>
      <div className="h-1 overflow-hidden rounded-full bg-border" aria-hidden="true">
        <div className="h-full bg-status-pending" style={{ width: `${remaining}%` }} />
      </div>
      <dl className="grid grid-cols-[auto_1fr] gap-2 text-[13px]">
        <dt className="text-muted-foreground">Requested</dt>
        <dd className="text-right tabular-nums">{new Date(start).toLocaleString(undefined, options)}</dd>
        <dt className="text-muted-foreground">Expires</dt>
        <dd className="text-right tabular-nums">{new Date(end).toLocaleString(undefined, options)}</dd>
      </dl>
    </div>
  )
}

function ApprovalQueue({ items, review, more, updated }: { items: RequestItem[]; review?: string; more: boolean; updated: number }) {
  const [selected, setSelected] = useState(review ?? items[0]?.id)
  const [expanded, setExpanded] = useState(false)
  const list = useRef<HTMLUListElement>(null)
  const index = items.findIndex((item) => item.id === selected)
  const current = items[index]
  const single = items.length === 1 && !!current && !more

  useEffect(() => {
    list.current?.children[index]?.scrollIntoView?.({ block: 'nearest' })
  }, [index, expanded])

  function choose(next: number, focus = false) {
    const item = items[next]
    if (!item) return
    setSelected(item.id)
    const button = list.current?.children[next]?.querySelector('button')
    if (focus) button?.focus()
    else setExpanded(false)
  }

  function move(event: KeyboardEvent, from: number) {
    const next = { ArrowUp: from - 1, ArrowDown: from + 1, Home: 0, End: items.length - 1 }[event.key]
    if (next === undefined) return
    event.preventDefault()
    choose(next, true)
  }

  return (
    <section className="grid min-w-0 rounded-xl border @min-[760px]:grid-cols-[minmax(280px,34%)_minmax(0,1fr)]" aria-label="Review queue">
      <div className={cn('min-w-0 rounded-t-xl border-b bg-bar @min-[760px]:rounded-l-xl @min-[760px]:rounded-tr-none @min-[760px]:border-r @min-[760px]:border-b-0', single && 'hidden @min-[760px]:block')}>
        <div className="flex items-center gap-2 px-4 py-3 @min-[760px]:pl-5">
          <h2 className="hidden text-base font-bold @min-[760px]:block">Pending</h2>
          <button type="button" className="flex min-h-11 cursor-pointer items-center gap-1 text-sm font-semibold @min-[760px]:hidden" aria-expanded={expanded} aria-controls="approval-queue" onClick={() => setExpanded(!expanded)}>
            Pending <ChevronDown aria-hidden="true" className={cn('size-4', expanded && 'rotate-180')} />
          </button>
          <div className="ml-auto inline-flex items-center gap-1">
            <span className="mr-1 font-mono text-xs text-muted-foreground">{current && !single && `${index + 1} / `}{items.length}{more && '+'}</span>
            {!single && current && (
              <>
                <Button aria-label="Previous approval" variant="ghost" size="icon" className="size-11 @min-[760px]:size-8" disabled={index === 0} onClick={() => choose(index - 1)}>
                  <ChevronLeft />
                </Button>
                <Button aria-label="Next approval" variant="ghost" size="icon" className="size-11 @min-[760px]:size-8" disabled={index === items.length - 1} onClick={() => choose(index + 1)}>
                  <ChevronRight />
                </Button>
              </>
            )}
          </div>
        </div>
        <ul ref={list} id="approval-queue" aria-label="Pending approvals" className={cn('max-h-96 divide-y overflow-y-auto border-y @min-[760px]:block', !expanded && 'hidden')}>
          {items.map((item, i) => (
            <li key={item.id}>
              <button
                type="button"
                aria-pressed={i === index}
                tabIndex={i === Math.max(index, 0) ? 0 : -1}
                onClick={() => choose(i)}
                onKeyDown={(event) => move(event, i)}
                className="flex w-full cursor-pointer flex-col gap-1.5 border-l-[3px] border-l-transparent py-5 pr-5 pl-[17px] text-left transition-colors outline-none hover:bg-well focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-inset aria-pressed:border-l-foreground aria-pressed:bg-well"
              >
                <span className="flex w-full items-center justify-between gap-2 text-xs text-muted-foreground">
                  <span className="inline-flex items-center gap-1.5 font-medium text-status-pending"><Clock3 className="size-3.5" aria-hidden="true" />{deadlineText(item.deadline) ?? 'Pending'}</span>
                  <span className="tabular-nums">{timeAgo(item.since)}</span>
                </span>
                <span className="line-clamp-2 text-[15px] leading-snug font-semibold tracking-[-0.01em] [overflow-wrap:anywhere]">{item.task.name}</span>
                <span className="line-clamp-2 text-[13px] leading-5 text-muted-foreground [overflow-wrap:anywhere]">{item.summary}</span>
              </button>
            </li>
          ))}
        </ul>
        {single && <DecisionWindow item={current} updated={updated} />}
      </div>
      {current ? <RequestReview key={current.id} item={current} /> : <MissingRequest more={more} />}
    </section>
  )
}

export function ApprovalsInbox({ review }: { review?: string } = {}) {
  const { data, dataUpdatedAt, isLoading, error, hasNextPage, fetchNextPage, isFetchingNextPage } = usePendingApprovals()
  const terminal = isTerminalInboxError(error)
  const shownError = error && (terminal || !data) ? error : null
  const staleError = error && !shownError ? error : null
  const pages = shownError ? [] : (data?.pages ?? [])
  const first = pages[0]
  const items = [...new Map(pages.flatMap((page) => page.items).map((item) => [item.id, item])).values()]
    .filter((item): item is RequestItem => !!item.approval && !!item.task)
  const incomplete = pages.some((page) => page.incomplete)
  const incompleteReasons = [...new Set(pages.flatMap((page) => page.incompleteReasons ?? []))]
  const partial = pages.some((page) => page.sources?.approvals === 'partial')

  return (
    <Page className="@container max-w-[1240px] gap-6 px-0 pt-1 min-[700px]:px-3 min-[700px]:pt-2">
      <PageHeader title="Approvals" description="Review what agents want to do, starting with the nearest deadline." />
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
      ) : items.length === 0 && review === undefined && !hasNextPage ? (
        <EmptyState
          icon={Inbox}
          headline={partial ? 'No pending approvals you can read' : 'No pending approvals'}
          hint={partial ? 'Requests on Tasks your token cannot read are not listed.' : 'Requests that need a decision appear here.'}
        />
      ) : (
        <>
          {items.length > 0 ? (
            <ApprovalQueue key={JSON.stringify([first?.namespace, review])} items={items} review={review} more={hasNextPage} updated={dataUpdatedAt} />
          ) : (
            <MissingRequest more={hasNextPage} />
          )}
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
