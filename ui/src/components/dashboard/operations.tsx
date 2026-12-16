import { useState } from 'react'
import { Link } from '@tanstack/react-router'
import { ArrowRight, CircleAlert, CircleX, Clock3, Hand, MessageSquare, Plus, RefreshCw } from 'lucide-react'
import { ExecutionChart, TaskRuntime } from './execution-chart'
import { Page } from '@/components/layout/page'
import { Button } from '@/components/ui/button'
import { SectionHeader } from '@/components/ui/section-header'
import { Segmented } from '@/components/ui/segmented'
import { Skeleton } from '@/components/ui/skeleton'
import { StatusDot } from '@/components/ui/status-dot'
import { useAttention } from '@/hooks/use-attention'
import { useDocumentTitle } from '@/hooks/use-document-title'
import { useTaskListAll } from '@/hooks/use-tasks'
import { attentionKindLabels, attentionSourceNotes, deadlineText, incompleteText, isTaskAwaitingApproval } from '@/lib/attention-lanes'
import { loadProblem, loadProblemText } from '@/lib/load-problem'
import { isTaskTerminal } from '@/lib/task-phase'
import { taskTypeLabel } from '@/lib/task-status'
import { timeAgo } from '@/lib/time'
import { cn } from '@/lib/utils'
import type { AttentionItem } from '@/schemas/attention'
import type { Task, TaskPhase } from '@/schemas/task'
import { useUIStore } from '@/stores/ui'

function Workload({ tasks, now, truncated }: { tasks: Task[]; now: number; truncated: boolean }) {
  const count = (phase: TaskPhase) => tasks.filter((task) => (task.status?.phase ?? 'Pending') === phase).length
  const waiting = tasks.filter(isTaskAwaitingApproval).length
  const failed = count('Failed')
  const succeeded = count('Succeeded')
  const results = succeeded + failed
  const metrics = [
    { label: truncated ? 'Loaded' : 'Total tasks', value: tasks.length.toLocaleString() },
    { label: 'Succeeded', value: succeeded.toLocaleString(), tone: 'text-status-succeeded' },
    { label: 'Failed', value: failed.toLocaleString(), tone: failed ? 'text-status-failed' : undefined },
    { label: 'Success rate', value: results ? `${Math.round(succeeded / results * 100)}%` : '—', title: 'Succeeded as a share of successful and failed tasks' },
  ]
  return (
    <section className="@container dark overflow-hidden rounded-xl border bg-code text-code-foreground" aria-label="Task activity">
      <div className="flex min-w-0 flex-col gap-5 p-4 min-[700px]:p-6 lg:flex-row lg:items-center lg:gap-8">
        <div className="flex flex-wrap items-center gap-x-5 gap-y-1 lg:w-1/4 lg:flex-col lg:items-start lg:gap-2">
          <div className="flex items-baseline gap-3">
            <span className="text-5xl font-extrabold tracking-[-0.05em] tabular-nums lg:text-7xl">{count('Running')}</span>
            <h2 className="text-xl font-semibold">Running</h2>
          </div>
          <div className="text-[13px] leading-relaxed text-muted-foreground">
            {waiting > 0 && <Link className="block text-status-pending hover:underline" to="/approvals">{waiting} {waiting === 1 ? 'task' : 'tasks'} awaiting approval</Link>}
            <span>{count('Pending')} pending · {count('Scheduled')} scheduled</span>
          </div>
        </div>
        <ExecutionChart tasks={tasks} now={now} />
      </div>
      <dl className="grid grid-cols-2 gap-y-3 border-t bg-well/60 py-4 @min-[660px]:grid-cols-4">
        {metrics.map(({ label, value, tone, title }) => (
          <div key={label} title={title} className="flex flex-row-reverse flex-wrap items-baseline justify-end gap-x-2 gap-y-1 px-3 even:border-l @max-[340px]:flex-col-reverse @min-[660px]:border-l @min-[880px]:px-6 @min-[660px]:first:border-l-0">
            <dt className="label-mono text-muted-foreground">{label}</dt>
            <dd className={cn('text-xl leading-none font-bold xl:text-[22px] tracking-tight tabular-nums', tone)}>{value}</dd>
          </div>
        ))}
      </dl>
    </section>
  )
}

function QueueEntry({ item, task }: { item: AttentionItem; task?: Task }) {
  const approval = item.kind === 'approval'
  const failed = item.kind === 'failed'
  const Icon = approval ? Hand : failed ? CircleX : CircleAlert
  const due = deadlineText(item.deadline)
  const request = task?.status?.conditions?.find((condition) => condition.type === 'WaitingForApproval' && condition.status === 'True')
  const title = (approval ? item.approval?.action || request?.message : failed ? task?.status?.message : item.reason) || item.summary
  const name = item.task?.name ?? item.monitor?.name
  return (
    <li className="flex min-w-0 flex-wrap items-center gap-x-4 gap-y-2 border-b py-3.5">
      <div className={cn('flex w-full shrink-0 items-center gap-2 text-[13px] font-semibold lg:w-32', failed ? 'text-status-failed' : 'text-status-pending')}>
        <Icon className="size-4 shrink-0" aria-hidden="true" />
        {attentionKindLabels[item.kind]}
        <span className="ml-auto font-mono text-xs font-normal lg:hidden">{due || timeAgo(item.since)}</span>
      </div>
      <div className="min-w-0 basis-full lg:flex-1">
        <p className="text-sm leading-snug font-medium [overflow-wrap:anywhere]">{title}</p>
        {name && (
          <div className="mt-1 truncate font-mono text-xs text-muted-foreground" title={name}>
            {item.task ? <Link to="/tasks/$taskId" params={{ taskId: item.task.name }} className="hover:underline">{name}</Link> : name}
          </div>
        )}
      </div>
      <span className={cn('hidden w-28 shrink-0 text-right font-mono text-xs text-muted-foreground lg:block', due && 'text-status-pending', due === 'overdue' && 'text-status-failed')}>{due || timeAgo(item.since)}</span>
      {approval && item.approval ? (
        <Button asChild size="sm" className="w-28 max-lg:h-10">
          <Link to="/approvals" search={{ review: item.id }}>Review <ArrowRight aria-hidden="true" /></Link>
        </Button>
      ) : item.task ? (
        <Button asChild size="sm" className="w-28 max-lg:h-10" variant={approval ? 'default' : 'outline'}>
          <Link to="/tasks/$taskId" params={{ taskId: item.task.name }} search={{ tab: approval ? 'approvals' : failed ? 'logs' : undefined }}>
            {approval ? 'Review' : failed ? 'View logs' : 'Open'}<ArrowRight className="size-3.5" aria-hidden="true" />
          </Link>
        </Button>
      ) : item.monitor && (
        <Button asChild size="sm" variant="outline">
          <Link to="/monitors/$monitorId" params={{ monitorId: item.monitor.name }}>Monitor<ArrowRight aria-hidden="true" /></Link>
        </Button>
      )}
    </li>
  )
}

function AttentionQueue({ tasks, attention }: { tasks: Task[]; attention: ReturnType<typeof useAttention> }) {
  const { data: response, isLoading, error, refetch, isFetching } = attention
  const problem = loadProblem(error, Boolean(response))
  const data = !problem ? response : undefined
  const notes = data && attentionSourceNotes(data.sources)
  const taskByID = new Map(tasks.map((task) => [task.metadata.uid || task.metadata.name, task]))
  return (
    <section id="needs-you" aria-label="Needs you">
      <SectionHeader
        title="Needs you"
        className="max-sm:[&>span:last-child]:basis-auto"
        count={data && `${data.total.toLocaleString()}${data.incomplete ? '+' : ''}`}
        caption={
          <Link to="/kanban" search={{ view: 'attention' }} className="inline-flex items-center gap-1.5 font-medium text-primary hover:underline">
            {data && data.total > data.items.length ? 'View all on board' : 'Open board'}<ArrowRight className="size-3.5" aria-hidden="true" />
          </Link>
        }
      />
      {isLoading && <Skeleton className="mt-3 h-20" />}
      {Boolean(error) && (
        <div className="flex flex-wrap items-center gap-3 pt-3 text-sm text-status-failed" role="alert">
          {problem ? loadProblemText('attention items', problem) : 'Could not refresh. Showing the previous queue.'}
          {!problem?.forbidden && <Button size="sm" variant="outline" disabled={isFetching} onClick={() => void refetch()}>Retry</Button>}
        </div>
      )}
      {data && (
        <>
          <ul>
            {data.items.map((item) => <QueueEntry key={item.id} item={item} task={item.task && taskByID.get(item.task.uid || item.task.name)} />)}
          </ul>
          {data.items.length === 0 && !error && <p className="pt-3 text-sm">{data.incomplete || notes?.approvalsNote || notes?.monitorsNote ? 'No items found in the available sources.' : 'Nothing needs you right now.'}</p>}
          <div className="space-y-1 text-xs text-muted-foreground" role="status">
            {data.incomplete && <p className="pt-2">{incompleteText(data.incompleteReasons)}</p>}
            {notes?.approvalsNote && <p className="pt-2">{notes.approvalsNote}</p>}
            {notes?.monitorsNote && <p className="pt-2">{notes.monitorsNote}</p>}
          </div>
        </>
      )}
    </section>
  )
}

const filters = [
  { label: 'Open', value: 'active' },
  { label: 'Finished', value: 'finished' },
  { label: 'All', value: 'all' },
] as const

const pageSize = 8

function TaskLog({ tasks, now, truncated }: { tasks: Task[]; now: number; truncated: boolean }) {
  const columns = 'lg:grid-cols-[minmax(0,2fr)_minmax(0,1fr)_9rem_5rem_1rem]'
  const [filter, setFilter] = useState<typeof filters[number]['value']>('active')
  const [limit, setLimit] = useState(pageSize)
  const rows = tasks.filter((task) => {
    const finished = isTaskTerminal(task.status?.phase) && !isTaskAwaitingApproval(task)
    return filter === 'all' || finished === (filter === 'finished')
  })
    .sort((a, b) => (b.status?.completionTime ?? b.metadata.creationTimestamp ?? '').localeCompare(a.status?.completionTime ?? a.metadata.creationTimestamp ?? ''))
  return (
    <section className="min-w-0" aria-label="Task activity log">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b-2 border-foreground pb-2.5">
        <h2 className="text-[22px] font-extrabold">Tasks <span className="ml-1 font-mono text-[13px] font-normal text-muted-foreground">{rows.length}{truncated && '+'}</span></h2>
        <Segmented label="Show tasks" value={filter} options={filters} onChange={(next) => { setFilter(next); setLimit(pageSize) }} />
      </div>
      {rows.length === 0 && <p className="py-4 text-sm text-muted-foreground">{filter === 'all' ? 'No tasks in this view.' : filter === 'active' ? 'No open tasks.' : 'No finished tasks.'}</p>}
      {rows.length > 0 && (
        <div className={cn('label-mono hidden items-center gap-3 border-b py-2.5 text-muted-foreground lg:grid', columns)}>
          <span>Task</span><span>Agent or type</span><span>Status</span><span className="text-right">Runtime</span>
        </div>
      )}
      {rows.slice(0, limit).map((task) => {
        const waiting = isTaskAwaitingApproval(task)
        return (
          <Link
            key={task.metadata.uid || task.metadata.name}
            to="/tasks/$taskId"
            params={{ taskId: task.metadata.name }}
            className={cn('grid min-w-0 grid-cols-[1fr_auto] items-center gap-x-3 gap-y-1 border-b py-3 text-sm hover:bg-bar', columns)}
          >
            <span className="col-span-2 truncate font-mono text-[13px] font-medium lg:col-span-1">{task.metadata.name}</span>
            <span className="truncate text-muted-foreground">{task.spec.agentRef?.name || taskTypeLabel(task.spec.type)}</span>
            <StatusDot phase={waiting ? 'Pending' : task.status?.phase} label={waiting ? 'Approval' : undefined} />
            <span className="hidden text-right font-mono text-xs text-muted-foreground lg:block"><TaskRuntime task={task} now={now} /></span>
            <ArrowRight className="hidden size-4 text-muted-foreground lg:block" aria-hidden="true" />
          </Link>
        )
      })}
      <div className="mt-4 flex flex-wrap items-center justify-between gap-2">
        <Link to="/tasks" className="inline-flex items-center gap-2 text-sm font-medium hover:underline">View all tasks <ArrowRight className="size-4" aria-hidden="true" /></Link>
        {rows.length > limit && (
          <Button variant="ghost" size="sm" onClick={() => setLimit(limit + pageSize)}>
            Show {Math.min(rows.length - limit, pageSize)} more
          </Button>
        )}
      </div>
    </section>
  )
}

export function OperationsOverview() {
  useDocumentTitle('Operations')
  const namespace = useUIStore((s) => s.namespace)
  const { data, dataUpdatedAt, isLoading, isFetching, refetch, error } = useTaskListAll('100', 15000)
  const attention = useAttention(5, 15000)
  const refreshing = isFetching || attention.isFetching
  const refresh = () => {
    void refetch()
    void attention.refetch()
  }
  const problem = loadProblem(error, Boolean(data))
  const tasks = !problem ? data?.items : undefined
  const truncated = Boolean(data?.truncated || data?.metadata?.continue)
  return (
    <Page className="max-w-[1440px] gap-6 px-0 pt-1 min-[700px]:px-3 min-[700px]:pt-2">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex min-w-0 flex-wrap items-center gap-3">
          <h1 className="text-[32px] leading-none font-extrabold tracking-[-0.04em] min-[700px]:text-[40px]">Operations</h1>
          <span className="flex min-w-0 items-center gap-2 font-mono text-xs text-muted-foreground">
            {tasks && !error && <span className="size-2 shrink-0 rounded-full bg-live motion-safe:animate-pulse-live" role="img" aria-label="Live" />}
            <span className="truncate">{namespace}</span>
          </span>
        </div>
        <div className="flex items-center gap-2">
          <Button variant="ghost" size="icon" title="Refresh dashboard" aria-label="Refresh dashboard" disabled={refreshing} onClick={refresh}>
            <RefreshCw aria-hidden="true" className={refreshing ? 'motion-safe:animate-spin' : ''} />
          </Button>
          <Button asChild variant="outline"><Link to="/chat"><MessageSquare aria-hidden="true" />Chat</Link></Button>
          <Button asChild><Link to="/tasks/new"><Plus aria-hidden="true" />New task</Link></Button>
        </div>
      </div>
      {isLoading && <Skeleton className="h-60" />}
      {problem && <p role="alert" className="text-sm text-status-failed">{loadProblemText('tasks', problem)}</p>}
      {tasks && (
        <>
          {Boolean(error) && <p role="alert" className="flex items-center gap-2 text-sm text-status-failed"><Clock3 className="size-4" aria-hidden="true" />Showing the last available data from {new Date(dataUpdatedAt).toLocaleTimeString()}.</p>}
          {truncated && <p role="status" className="text-sm text-muted-foreground">Showing {tasks.length} loaded tasks. Counts and activity exclude tasks outside this sample.</p>}
          <Workload key={namespace} tasks={tasks} now={dataUpdatedAt} truncated={truncated} />
        </>
      )}
      <AttentionQueue tasks={tasks ?? []} attention={attention} />
      {tasks && <TaskLog key={namespace} tasks={tasks} now={dataUpdatedAt} truncated={truncated} />}
    </Page>
  )
}
