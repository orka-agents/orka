import { useState } from 'react'
import { Link } from '@tanstack/react-router'
import { ArrowRight, ArrowUpRight, ChevronRight, CircleAlert, CircleX, Hand, MessageSquare, Plus, X } from 'lucide-react'
import orcaHero from '@/assets/orca-hero.webp'
import { ExecutionChart } from './execution-chart'
import { HandOff } from './home-hero'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Page } from '@/components/layout/page'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { StatusDot } from '@/components/ui/status-dot'
import { useAttention } from '@/hooks/use-attention'
import { useDocumentTitle } from '@/hooks/use-document-title'
import { useTaskApprovals } from '@/hooks/use-execution-events'
import { useChartedTasks, useNeedsYouTasks, useTaskCounts, useTaskPage } from '@/hooks/use-tasks'
import { attentionKindLabels, attentionSourceNotes, deadlineText, incompleteText, isTaskAwaitingApproval } from '@/lib/attention-lanes'
import { loadProblem, loadProblemText } from '@/lib/load-problem'
import { taskReason } from '@/lib/task-groups'
import { maxTaskPageLimit, type TaskCounts } from '@/lib/task-list'
import { phaseStyle, taskTypeLabel, typeStyle } from '@/lib/task-status'
import { timeAgo } from '@/lib/time'
import { cn } from '@/lib/utils'
import type { AttentionItem, AttentionResponse } from '@/schemas/attention'
import type { Task, TaskPhase } from '@/schemas/task'
import { useUIStore } from '@/stores/ui'

const words = ['', 'One', 'Two', 'Three', 'Four', 'Five', 'Six', 'Seven', 'Eight', 'Nine', 'Ten', 'Eleven', 'Twelve']

function isQueueClear(data?: AttentionResponse) {
  return data?.total === 0 && !data.incomplete && data.sources?.approvals === 'included' && data.sources.monitors === 'included'
}

function headline(data?: AttentionResponse) {
  if (isQueueClear(data)) return 'All caught up.'
  if (!data || !data.total) return 'Your workspace.'
  if (data.incomplete) return `At least ${data.total.toLocaleString()} ${data.total === 1 ? 'item needs' : 'items need'} you.`
  if (data.total === 1) return 'One thing needs you.'
  return `${words[data.total] ?? data.total.toLocaleString()} things need you.`
}

function Banner({ data }: { data?: AttentionResponse }) {
  const namespace = useUIStore((s) => s.namespace)
  const [compose, setCompose] = useState(false)
  const request = data?.items.find((item) => item.kind === 'approval' && item.task && item.approval)
  const { approval = 0, failed = 0 } = data?.counts ?? {}
  const other = (data?.total ?? 0) - approval - failed
  const details = [
    isQueueClear(data) && 'No approvals or alerts need your attention.',
    approval > 0 && `${approval} pending approval${approval === 1 ? '' : 's'}`,
    failed > 0 && `${failed} failed task${failed === 1 ? '' : 's'}`,
    other > 0 && `${other} other alert${other === 1 ? '' : 's'}`,
  ].filter(Boolean)
  return (
    <section aria-labelledby="workspace-title" className="dark relative isolate overflow-hidden rounded-xl bg-code px-5 py-7 text-code-foreground sm:px-9 sm:py-8 lg:px-10 lg:py-8">
      <img src={orcaHero} alt="" className="pointer-events-none absolute inset-y-0 right-0 -z-10 h-full w-3/4 object-cover object-[48%_42%] opacity-50 mix-blend-screen [mask-image:linear-gradient(to_right,transparent,black_88%)] sm:w-[64%] sm:max-w-[760px] sm:opacity-100 sm:[mask-image:linear-gradient(to_right,transparent,black_34%)]" />
      <div className="label-mono flex max-w-[70%] items-center gap-2.5 text-code-foreground/75">
        <span>Home</span><span aria-hidden="true" className="opacity-50">/</span><span className="truncate">{namespace}</span>
      </div>
      <h1 id="workspace-title" className="mt-4 max-w-[9em] text-[clamp(2.125rem,3.8vw,3.625rem)] leading-[1.02] font-semibold tracking-[-0.055em] text-balance">
        {headline(data)}
      </h1>
      <p className="mt-3 text-sm font-medium text-code-foreground/80 sm:text-[15px]">{details.join('  ·  ') || 'Start a task or ask Orka in chat.'}</p>
      <div className="mt-6 flex flex-wrap gap-2.5 max-[440px]:gap-1.5 max-[440px]:[&_a]:px-2 max-[440px]:[&_a]:text-[13px] max-[440px]:[&_a_svg]:hidden">
        {request?.task ? (
          <Button asChild size="lg" className="max-sm:px-3">
            <Link to="/approvals" search={{ review: request.id }}>Review approval <ArrowRight aria-hidden="true" /></Link>
          </Button>
        ) : data?.total ? (
          <Button asChild size="lg"><Link to="/kanban" search={{ view: 'attention' }}>Review items <ArrowRight aria-hidden="true" /></Link></Button>
        ) : null}
        <Button asChild variant={data?.total ? 'outline' : 'default'} size="lg" className={cn('max-sm:px-3', !!data?.total && 'border border-code-foreground/35 bg-code/60 text-code-foreground')}>
          <Link to="/tasks/new"><Plus aria-hidden="true" />New task</Link>
        </Button>
        {data?.total ? (
          <Button variant="ghost" size="lg" aria-label="Ask Orka" title="Ask Orka" className="gap-2 px-3 max-xl:size-10 max-xl:bg-code/70 max-xl:px-0" onClick={() => setCompose(true)}>
            <MessageSquare aria-hidden="true" /><span className="hidden xl:inline">Ask Orka</span>
          </Button>
        ) : (
          <Button variant="outline" size="lg" className="border border-code-foreground/35 bg-code/60 text-code-foreground max-sm:px-3" onClick={() => setCompose(true)}>
            <MessageSquare aria-hidden="true" />Ask Orka
          </Button>
        )}
      </div>
      <Dialog open={compose} onOpenChange={setCompose}>
        <DialogContent className="dark border border-border bg-code text-code-foreground sm:max-w-xl">
          <DialogHeader>
            <DialogTitle>Ask Orka</DialogTitle>
            <DialogDescription>Describe a task to start a draft in chat. You can edit it before sending.</DialogDescription>
          </DialogHeader>
          <HandOff />
        </DialogContent>
      </Dialog>
    </section>
  )
}

function AttentionRow({ item, task }: { item: AttentionItem; task?: Task }) {
  const query = useTaskApprovals(item.task?.name ?? '', { enabled: !!item.approval, pollIntervalMs: 30000, taskUid: item.task?.uid })
  const action = !query.error && query.data?.approvals.find((a) => a.id === item.approval?.id && a.status === 'pending')?.action
  const approval = item.kind === 'approval'
  const failure = item.kind === 'failed'
  const Icon = approval ? Hand : failure ? CircleX : CircleAlert
  const name = item.task?.name || item.monitor?.name || item.summary
  const detail = approval
    ? action || item.approval?.action || (query.isLoading ? 'Loading request…' : item.summary)
    : (task && taskReason(task)) || item.reason || item.summary
  const due = deadlineText(item.deadline)
  const content = (
    <>
      <span className={cn('flex size-9 shrink-0 items-center justify-center rounded-full', failure || item.kind === 'monitorBlocked' ? 'bg-status-failed-bg text-status-failed' : 'bg-status-pending-bg text-status-pending')}>
        <Icon className="size-[18px]" aria-hidden="true" />
      </span>
      <span className="min-w-0 flex-1">
        <span className="flex items-center justify-between gap-2">
          <span className="truncate text-[15px] font-semibold tracking-[-0.02em]" title={name}>{name}</span>
          <span className={cn('shrink-0 text-xs tabular-nums', due ? 'font-medium text-status-pending' : 'text-muted-foreground')}>
            {due || timeAgo(item.since)}
          </span>
        </span>
        <span className="mt-0.5 line-clamp-2 text-[13px] leading-5 text-muted-foreground [overflow-wrap:anywhere]" title={detail}>
          {detail === name ? attentionKindLabels[item.kind] : detail}
        </span>
      </span>
      <ChevronRight className="size-4 shrink-0 text-muted-foreground group-hover:text-foreground max-sm:hidden" aria-hidden="true" />
    </>
  )
  const className = 'group flex items-center gap-3 rounded-md py-3.5 hover:bg-bar sm:-mx-2 sm:gap-4 sm:px-2'
  if (approval && item.approval) {
    return <Link className={className} to="/approvals" search={{ review: item.id }}><span className="sr-only">Approval</span>{content}</Link>
  }
  if (item.task) {
    const tab = approval ? 'approvals' : failure || item.kind === 'podWaiting' ? 'logs' : 'activity'
    return (
      <Link className={className} to="/tasks/$taskId" params={{ taskId: item.task.name }} search={{ tab }}>
        <span className="sr-only">{attentionKindLabels[item.kind]}</span>{content}
      </Link>
    )
  }
  if (item.monitor) return <Link className={className} to="/monitors/$monitorId" params={{ monitorId: item.monitor.name }}>{content}</Link>
  return <Link className={className} to="/kanban" search={{ view: 'attention' }}>{content}</Link>
}

function Queue({ attention, tasks }: { attention: ReturnType<typeof useAttention>; tasks: Task[] }) {
  const problem = loadProblem(attention.error, !!attention.data)
  const data = problem ? undefined : attention.data
  const notes = data && attentionSourceNotes(data.sources)
  return (
    <section aria-labelledby="queue-title" className="min-w-0">
      <div className="flex items-center justify-between gap-2 border-b pb-3">
        <h2 id="queue-title" className="text-xl font-semibold tracking-tight">Needs attention</h2>
        <Link to="/kanban" search={{ view: 'attention' }} className="inline-flex items-center gap-1.5 text-[13px] font-medium text-muted-foreground hover:text-foreground">{data && data.total > data.items.length ? `View all ${data.total}` : 'View board'} <ArrowUpRight aria-hidden="true" className="size-4" /></Link>
      </div>
      {attention.isLoading && <Skeleton className="mt-4 h-40" />}
      {!!attention.error && <p role="alert" className="mt-4 text-sm text-status-failed">{problem ? loadProblemText('attention items', problem) : 'Showing the last available queue.'}</p>}
      <ul className="divide-y divide-border/70">
        {data?.items.map((item) => (
          <li key={item.id}>
            <AttentionRow item={item} task={item.task ? tasks.find((t) => t.metadata.uid === item.task?.uid && t.metadata.name === item.task?.name) : undefined} />
          </li>
        ))}
      </ul>
      {data && !data.total && !attention.error && <p className="py-6 text-sm text-muted-foreground">No items in the available sources.</p>}
      <div className="space-y-1 text-xs text-muted-foreground" role="status">
        {data?.incomplete && <p>{incompleteText(data.incompleteReasons)}</p>}
        {notes?.approvalsNote && <p>{notes.approvalsNote}</p>}
        {notes?.monitorsNote && <details><summary className="w-fit cursor-pointer py-1">Monitor alerts unavailable</summary>{notes.monitorsNote}</details>}
      </div>
    </section>
  )
}

const phases: TaskPhase[] = ['Succeeded', 'Running', 'Finalizing', 'Pending', 'Scheduled', 'Failed', 'Cancelled']

function Workload({ counts, selected, onSelect }: { counts: TaskCounts; selected?: TaskPhase; onSelect: (phase?: TaskPhase) => void }) {
  const groups = phases.map((phase) => ({
    phase,
    count: counts.phases[phase] ?? 0,
  })).filter((g) => g.count)
  const active = groups.find((g) => g.phase === selected)
  return (
    <section className="@container flex min-w-0 flex-col rounded-xl border border-border/80 bg-bar px-5 py-5 sm:px-6" aria-labelledby="workload-title">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 id="workload-title" className="text-lg font-semibold tracking-tight">Task overview</h2>
        <Link to="/operations" className="inline-flex items-center gap-1 text-[13px] font-medium text-muted-foreground hover:text-foreground">Operations <ArrowUpRight aria-hidden="true" className="size-4" /></Link>
      </div>
      <div className="flex flex-1 flex-wrap items-center justify-around gap-x-3 gap-y-3 pt-3">
        <div className="relative grid size-28 shrink-0 place-items-center @min-[315px]:size-36 @min-[400px]:size-40" aria-hidden="true">
          <svg viewBox="0 0 120 120" className="absolute inset-0 size-full -rotate-90" fill="none" stroke="currentColor" strokeWidth="10">
            {!counts.total && <circle cx="60" cy="60" r="53" className="text-border" />}
            {groups.map(({ phase, count }, index) => {
              const before = groups.slice(0, index).reduce((sum, g) => sum + g.count, 0)
              const length = count / counts.total * 100
              const gap = groups.length > 1 ? Math.min(length / 3, 0.8) : 0
              return (
                <circle key={phase} onClick={() => onSelect(phase === selected ? undefined : phase)} cx="60" cy="60" r="53" pathLength="100" strokeDasharray={`${length - gap} 100`} strokeDashoffset={-before / counts.total * 100 - gap / 2}
                  className={cn('cursor-pointer transition-opacity hover:opacity-80', phaseStyle(phase).textClass, active && active.phase !== phase && 'opacity-20')} />
              )
            })}
          </svg>
          <div className="text-center">
            <div className="text-[32px] leading-none font-semibold tracking-[-0.05em] tabular-nums">{(active?.count ?? counts.total).toLocaleString()}</div>
            <div className="mt-1 text-xs text-muted-foreground">{active?.phase || 'Total tasks'}</div>
          </div>
        </div>
        <ul className="min-w-[124px] flex-1 @min-[350px]:max-w-[55%]">
          {groups.map(({ phase, count }) => (
            <li key={phase}>
              <button type="button" title={phase === selected ? 'Show recent tasks' : `Show ${phase.toLowerCase()} tasks`} aria-label={`${phase}, ${count} ${count === 1 ? 'task' : 'tasks'}`} aria-pressed={phase === selected} aria-controls="task-activity" onClick={() => onSelect(phase === selected ? undefined : phase)}
                className="flex min-h-8 w-full cursor-pointer items-center gap-2 rounded-md px-2 text-[13px] hover:bg-well aria-pressed:bg-well">
                <span className={cn('size-2 rounded-full', phaseStyle(phase).dotClass)} />{phase}
                <span className="ml-auto font-mono text-xs font-semibold">{count.toLocaleString()}</span>
              </button>
            </li>
          ))}
          {!counts.total && <li className="text-sm text-muted-foreground">No tasks yet</li>}
        </ul>
      </div>
    </section>
  )
}

function TaskActivity({ total, selected, clear }: { total: number; selected?: TaskPhase; clear: () => void }) {
  const [limit, setLimit] = useState(5)
  const list = useTaskPage({ filters: selected ? { phases: [selected] } : {}, limit, refetchInterval: 30000 })
  const problem = loadProblem(list.error, !!list.data)
  const visible = problem ? [] : list.data?.items ?? []
  const remaining = total - visible.length
  return (
    <section id="task-activity" className="@container min-w-0" aria-label="Task activity" aria-live="polite">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b pb-3">
        <div className="flex items-center gap-3">
          <h2 className="text-xl font-semibold tracking-tight">{selected ? 'Tasks' : 'Recent tasks'}</h2>
          {selected && <Button type="button" variant="ghost" size="sm" className="bg-well" onClick={clear}>{selected} <X aria-hidden="true" /></Button>}
        </div>
        <Link to="/tasks" className="inline-flex items-center gap-1.5 text-[13px] font-medium text-muted-foreground hover:text-foreground">View all tasks <ArrowRight aria-hidden="true" className="size-4" /></Link>
      </div>
      {visible.map((task) => {
        const Icon = typeStyle(task.spec.type).icon
        const waiting = isTaskAwaitingApproval(task)
        return (
          <Link key={task.metadata.uid || task.metadata.name} to="/tasks/$taskId" params={{ taskId: task.metadata.name }}
            className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1 border-b border-border/70 py-3.5 text-sm hover:bg-bar @min-[430px]:grid-cols-[auto_minmax(0,1fr)_7rem_3.5rem] @min-[640px]:grid-cols-[auto_minmax(0,1.8fr)_minmax(0,1fr)_7rem_3.5rem_auto]">
            <Icon className="size-4 text-muted-foreground" aria-hidden="true" />
            <span className="truncate font-medium">{task.metadata.name}</span>
            <span className="hidden truncate text-muted-foreground @min-[640px]:block">{task.spec.agentRef?.name || taskTypeLabel(task.spec.type)}</span>
            <StatusDot phase={waiting ? 'Pending' : task.status?.phase} label={waiting ? 'Approval' : undefined} />
            <span className="hidden text-right text-xs text-muted-foreground @min-[430px]:block">{timeAgo(task.metadata.creationTimestamp)}</span>
            <ChevronRight className="hidden size-4 text-muted-foreground @min-[640px]:block" aria-hidden="true" />
          </Link>
        )
      })}
      {remaining > 0 && !!list.data?.metadata?.continue && limit < maxTaskPageLimit && (
        <Button variant="ghost" className="mt-2 text-[13px] text-muted-foreground" disabled={list.isPlaceholderData} onClick={() => setLimit(Math.min(limit + 10, maxTaskPageLimit))}>
          Show {Math.min(remaining, 10)} more
        </Button>
      )}
      {list.isLoading && <Skeleton className="mt-4 h-40" />}
      {problem && <p role="alert" className="mt-4 text-sm text-status-failed">{loadProblemText('tasks', problem)}</p>}
      {!visible.length && !list.isLoading && !problem && <p className="mt-4 text-sm text-muted-foreground">No tasks in this view.</p>}
    </section>
  )
}

function Workspace() {
  const list = useTaskCounts({ refetchInterval: 30000 })
  const charted = useChartedTasks(30000)
  const needsYou = useNeedsYouTasks(30000)
  const attention = useAttention(3, 30000)
  const [filter, setFilter] = useState<TaskPhase>()
  const problem = loadProblem(list.error, !!list.data)
  const counts = !problem ? list.data : undefined
  const chartProblem = loadProblem(charted.error, !!charted.data)
  const tasks = !chartProblem ? charted.data?.items : undefined
  const selected = filter && counts?.phases[filter] ? filter : undefined
  const summary = attention.error ? undefined : attention.data
  const clear = isQueueClear(summary)
  const activity = counts && <TaskActivity key={selected} total={selected ? counts.phases[selected] ?? 0 : counts.total} selected={selected} clear={() => setFilter(undefined)} />
  return (
    <Page className="max-w-[1440px] gap-7 pt-0 min-[700px]:pt-2 lg:gap-8">
      <Banner data={summary} />
      {!!list.error && <p role="alert" className="text-sm text-status-failed">{problem ? loadProblemText('tasks', problem) : 'Showing the last available tasks.'}</p>}
      <div className="grid gap-6 lg:grid-cols-[minmax(0,1.5fr)_minmax(304px,1fr)] xl:gap-x-9 xl:gap-y-8">
        {clear ? activity : <Queue tasks={[...(needsYou.data?.items ?? []), ...(tasks ?? [])]} attention={attention} />}
        {list.isLoading && <Skeleton className="h-48" />}
        {counts && (
          <>
            <Workload counts={counts} selected={selected} onSelect={setFilter} />
            {!clear && activity}
            <section className={cn('dark min-w-0 self-start rounded-xl border border-border bg-code px-5 py-5 text-code-foreground sm:px-6', clear && 'lg:col-span-2')} aria-label="Live activity">
              {tasks && <ExecutionChart compact={!clear} tasks={tasks} now={charted.dataUpdatedAt} />}
              {charted.isLoading && <Skeleton className="h-32" />}
              {chartProblem && <p role="alert" className="text-sm text-status-failed">{loadProblemText('tasks', chartProblem)}</p>}
              {tasks && charted.data?.truncated && <p role="status" className="mt-2 text-xs text-muted-foreground">The chart covers the newest {tasks.length.toLocaleString()} tasks active in the last 6 hours.</p>}
              <div className="mt-4 flex flex-wrap justify-between gap-2 border-t pt-4 text-[13px]">
                <Link to="/usage" className="font-medium text-muted-foreground hover:text-foreground">Usage and PR outcomes</Link>
                <Link to="/operations" className="inline-flex items-center gap-1.5 font-medium hover:underline">Open Operations <ArrowRight className="size-4" aria-hidden="true" /></Link>
              </div>
            </section>
          </>
        )}
      </div>
    </Page>
  )
}

export function TideOverview() {
  useDocumentTitle('Home')
  const namespace = useUIStore((s) => s.namespace)
  return <Workspace key={namespace} />
}
