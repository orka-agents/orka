import { useState } from 'react'
import { Link } from '@tanstack/react-router'
import {
  ArrowRight, ArrowUpRight, CheckCheck, ChevronDown, ChevronLeft, ChevronRight,
  CircleHelp, CircleX, Clock3, Hand, MessageSquare, PackageX, Plus, Radar,
} from 'lucide-react'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { Button } from '@/components/ui/button'
import { RequestContext } from '@/components/approvals/request-context'
import { EmptyState } from '@/components/ui/empty-state'
import { Skeleton } from '@/components/ui/skeleton'
import { StatusDot } from '@/components/ui/status-dot'
import { useAttentionAll } from '@/hooks/use-attention'
import { useTaskApprovals } from '@/hooks/use-execution-events'
import { useTaskListAll } from '@/hooks/use-tasks'
import { attentionKindLabels, attentionSourceNotes, deadlineText, groupByAttention, incompleteText } from '@/lib/attention-lanes'
import { loadProblem, loadProblemText } from '@/lib/load-problem'
import { compareTasksNewestFirst } from '@/lib/task-filter'
import { taskReason } from '@/lib/task-groups'
import { taskTypeLabel } from '@/lib/task-status'
import { timeAgo } from '@/lib/time'
import { cn } from '@/lib/utils'
import type { AttentionItem } from '@/schemas/attention'
import type { Task } from '@/schemas/task'

const signals = {
  approval: { icon: Hand, color: 'text-status-pending' },
  outcomeUnknown: { icon: CircleHelp, color: 'text-status-pending' },
  failed: { icon: CircleX, color: 'text-status-failed' },
  podWaiting: { icon: PackageX, color: 'text-status-pending' },
  monitorBlocked: { icon: Radar, color: 'text-status-failed' },
}

function Signal({ item, detail = false }: { item: AttentionItem; detail?: boolean }) {
  const { icon: Icon, color } = signals[item.kind]
  return (
    <span className={cn('inline-flex items-center gap-1.5 text-[13px] font-semibold', color)}>
      <Icon className="size-4" aria-hidden="true" />
      {detail && item.kind === 'approval' ? 'Approval requested' : attentionKindLabels[item.kind]}
    </span>
  )
}

function itemName(item: AttentionItem) {
  return item.task?.name || item.monitor?.name || item.summary
}

function Actions({ item }: { item: AttentionItem }) {
  if (item.task) {
    const tab = item.kind === 'approval' ? 'approvals' : item.kind === 'failed' || item.kind === 'podWaiting' ? 'logs' : 'activity'
    return (
      <div className="flex flex-wrap items-center gap-2 @max-[365px]:[&>a]:flex-1">
        <Button asChild size="lg" className="h-11">
          <Link to="/tasks/$taskId" params={{ taskId: item.task.name }} search={{ tab }}>
            {tab === 'approvals' ? 'Review request' : tab === 'logs' ? 'Inspect logs' : 'Inspect activity'}
            <ArrowRight aria-hidden="true" />
          </Link>
        </Button>
        <Button asChild size="lg" className="h-11" variant="ghost">
          <Link to="/tasks/$taskId" params={{ taskId: item.task.name }}>Open task <ArrowUpRight aria-hidden="true" /></Link>
        </Button>
      </div>
    )
  }
  if (item.monitor) {
    return (
      <Button asChild size="lg" className="h-11 self-start">
        <Link to="/monitors/$monitorId" params={{ monitorId: item.monitor.name }}>Open monitor <ArrowRight aria-hidden="true" /></Link>
      </Button>
    )
  }
  return null
}

function Request({ item, task }: { item: AttentionItem; task?: Task }) {
  const approvals = useTaskApprovals(item.task?.name ?? '', { enabled: !!item.approval, pollIntervalMs: 15000, taskUid: item.task?.uid })
  const approval = item.approval && !approvals.error
    ? approvals.data?.approvals.find((entry) => entry.id === item.approval?.id && entry.status === 'pending')
    : undefined
  const waiting = task?.status?.conditions?.find((entry) => entry.type === 'WaitingForApproval' && entry.status === 'True')
  const title = approval?.action || item.approval?.action || (item.kind === 'approval' && !item.approval && waiting?.message) || item.summary
  const reason = approval?.riskSummary || item.monitor?.blockedReason || item.reason || (task && item.kind !== 'approval' && taskReason(task))
  const due = deadlineText(item.deadline)
  return (
    <article aria-labelledby="request-title" className="flex min-w-0 flex-col gap-5 p-5 @max-[365px]:p-4 @min-[760px]:px-8 @min-[760px]:py-7 @min-[1024px]:px-10">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Signal item={item} detail />
        <span className={cn('inline-flex items-center gap-1.5 text-[13px] font-medium tabular-nums text-muted-foreground', due === 'overdue' && 'text-status-failed')}>
          <Clock3 className="size-3.5" aria-hidden="true" />
          {due ? <span className="first-letter:uppercase">{due}</span> : timeAgo(item.since)}
        </span>
      </div>
      <div className="space-y-3 [overflow-wrap:anywhere]">
        <h2 id="request-title" className="max-w-[36ch] text-2xl leading-[1.16] font-bold tracking-[-0.035em] @min-[960px]:text-[30px]">
          {title}
        </h2>
        {reason && reason !== title && <p className="max-w-[60ch] text-[15px] leading-relaxed text-muted-foreground">{reason}</p>}
        {approvals.error && item.approval && <p className="text-sm text-muted-foreground" role="status">Request details could not be loaded.</p>}
      </div>
      <RequestContext item={item} task={task} approval={approval} />
      <div className="mt-auto"><Actions item={item} /></div>
    </article>
  )
}

function Queue({ items, tasks }: { items: AttentionItem[]; tasks: Task[] }) {
  const [selectedId, setSelectedId] = useState<string>()
  const [expanded, setExpanded] = useState(false)
  const index = Math.max(0, items.findIndex((item) => item.id === selectedId))
  const current = items[index]
  const task = tasks.find((entry) => (entry.metadata.uid || entry.metadata.name) === (current.task?.uid || current.task?.name))
  function select(id: string) {
    setSelectedId(id)
    setExpanded(false)
  }
  return (
    <section className="grid min-w-0 rounded-xl border @min-[760px]:grid-cols-[minmax(280px,34%)_minmax(0,1fr)]" aria-label="Needs you">
      <div className="min-w-0 rounded-t-xl border-b bg-bar @min-[760px]:rounded-l-xl @min-[760px]:rounded-tr-none @min-[760px]:border-r @min-[760px]:border-b-0">
        <div className="flex items-center gap-2 px-4 py-3 @min-[760px]:pl-5">
          <h2 className="hidden text-base font-bold @min-[760px]:block">Needs you</h2>
          <button type="button" className="flex min-h-11 cursor-pointer items-center gap-1 text-sm font-semibold @min-[760px]:hidden" aria-expanded={expanded} aria-controls="focus-queue" onClick={() => setExpanded(!expanded)}>
            Needs you <ChevronDown aria-hidden="true" className={cn('size-4', expanded && 'rotate-180')} />
          </button>
          <div className="ml-auto inline-flex items-center gap-1">
            <span className="mr-1 font-mono text-xs text-muted-foreground">{index + 1} / {items.length}</span>
            <Button aria-label="Previous item" variant="ghost" size="icon" className="size-11 @min-[760px]:size-8" disabled={index === 0} onClick={() => select(items[index - 1].id)}>
              <ChevronLeft />
            </Button>
            <Button aria-label="Next item" variant="ghost" size="icon" className="size-11 @min-[760px]:size-8" disabled={index === items.length - 1} onClick={() => select(items[index + 1].id)}>
              <ChevronRight />
            </Button>
          </div>
        </div>
        <ul id="focus-queue" className={cn('max-h-96 divide-y overflow-y-auto border-y @min-[760px]:block', !expanded && 'hidden')}>
          {items.map((item) => (
            <li key={item.id}>
              <button
                type="button"
                aria-pressed={item.id === current.id}
                onClick={() => select(item.id)}
                className="flex w-full cursor-pointer flex-col gap-2 border-l-[3px] border-l-transparent py-5 pr-5 pl-[17px] text-left transition-colors outline-none hover:bg-well focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-inset aria-pressed:border-l-foreground aria-pressed:bg-well"
              >
                <span className="flex w-full items-center justify-between gap-2">
                  <Signal item={item} />
                  <span className="text-xs tabular-nums text-muted-foreground">{timeAgo(item.since)}</span>
                </span>
                <span className="line-clamp-2 text-[15px] leading-snug font-semibold tracking-[-0.01em] [overflow-wrap:anywhere]">{itemName(item)}</span>
              </button>
            </li>
          ))}
        </ul>
        <Link to="/kanban" search={{ view: 'attention' }} className="hidden items-center gap-1.5 px-5 py-4 text-[13px] font-medium text-muted-foreground hover:text-foreground @min-[760px]:inline-flex">
          Open attention board <ArrowUpRight className="size-3.5" aria-hidden="true" />
        </Link>
      </div>
      <Request key={current.id} item={current} task={task} />
    </section>
  )
}

function ActiveWork({ tasks }: { tasks: Task[] }) {
  const work = tasks.filter((task) => !task.metadata.deletionTimestamp).sort(compareTasksNewestFirst)
  if (!work.length) return null
  return (
    <section className="min-w-0" aria-label="In progress">
      <div className="flex items-center justify-between gap-3 border-b pb-3">
        <h2 className="text-[22px] font-bold">In progress <span className="ml-1 font-mono text-sm font-normal text-muted-foreground">{work.length}</span></h2>
        <Link className="inline-flex items-center gap-1.5 text-sm font-medium text-muted-foreground hover:text-foreground" to="/tasks">All tasks <ArrowRight aria-hidden="true" className="size-4" /></Link>
      </div>
      <ul className="divide-y">
        {work.slice(0, 6).map((task) => (
          <li key={task.metadata.uid || task.metadata.name}>
            <Link to="/tasks/$taskId" params={{ taskId: task.metadata.name }} className="group grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-4 gap-y-1 py-3 text-sm hover:bg-bar @min-[700px]:grid-cols-[minmax(0,2fr)_minmax(0,1fr)_8rem_5rem_auto]">
              <span className="truncate font-medium group-hover:underline" title={task.metadata.name}>{task.metadata.name}</span>
              <span className="truncate text-[13px] text-muted-foreground @max-[700px]:row-start-2">{task.spec.agentRef?.name ?? taskTypeLabel(task.spec.type)}</span>
              <StatusDot phase={task.status?.phase} className="col-start-2 row-start-1 @min-[700px]:col-start-auto @min-[700px]:row-start-auto" />
              <span className="text-right text-[13px] text-muted-foreground tabular-nums">{timeAgo(task.metadata.creationTimestamp)}</span>
              <ChevronRight aria-hidden="true" className="hidden size-4 text-muted-foreground @min-[700px]:block" />
            </Link>
          </li>
        ))}
      </ul>
    </section>
  )
}

export function FocusOverview() {
  const inbox = useAttentionAll()
  const taskList = useTaskListAll()
  const taskProblem = loadProblem(taskList.error, !!taskList.data)
  const inboxProblem = loadProblem(inbox.error, !!inbox.data)
  const tasks = taskProblem ? [] : taskList.data?.items ?? []
  const data = inboxProblem ? undefined : inbox.data
  const notes = data && attentionSourceNotes(data.sources)
  const { needsYou, working } = groupByAttention(tasks, data?.items ?? [])
  const warnings = [
    inboxProblem ? needsYou.length > 0 && loadProblemText('attention items', inboxProblem) : inbox.error && 'Showing the last available inbox.',
    taskProblem ? loadProblemText('tasks', taskProblem) : taskList.error && 'Showing the last available tasks.',
    data?.incomplete && incompleteText(data.incompleteReasons),
    (data?.truncated || taskList.data?.truncated) && 'Showing a subset of this namespace.',
    notes?.approvalsNote,
    notes?.monitorsNote,
  ].filter(Boolean)
  return (
    <Page className="@container max-w-[1240px] gap-7 px-0 pt-1 min-[700px]:px-3 min-[700px]:pt-2">
      <PageHeader
        title="Inbox"
        className="flex-row items-center gap-2 sm:items-center"
        action={
          <>
            <Button asChild variant="ghost" className="hidden @min-[480px]:inline-flex"><Link to="/chat"><MessageSquare /> Chat</Link></Button>
            <Button asChild variant="outline"><Link to="/tasks/new"><Plus /> New task</Link></Button>
          </>
        }
      />
      {inbox.isLoading || taskList.isLoading ? (
        <Skeleton className="h-96 rounded-xl" />
      ) : needsYou.length ? (
        <Queue key={data?.namespace} items={needsYou} tasks={tasks} />
      ) : (
        <EmptyState
          icon={inboxProblem ? CircleHelp : CheckCheck}
          headline={inboxProblem ? 'Inbox unavailable' : warnings.length ? 'No requests in the loaded items' : 'You’re all caught up'}
          hint={inboxProblem ? loadProblemText('attention items', inboxProblem) : 'Approvals and tasks that need attention will appear here.'}
          action={<Button variant="outline" onClick={() => { void inbox.refetch(); void taskList.refetch() }}>Refresh</Button>}
        />
      )}
      <ActiveWork tasks={working} />
      {warnings.length > 0 && <p role="status" className="text-xs leading-relaxed text-muted-foreground">{warnings.join(' ')}</p>}
    </Page>
  )
}
