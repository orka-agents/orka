import { useMemo, useState } from 'react'
import { Link, useNavigate } from '@tanstack/react-router'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import { ListAccessError } from '@/components/ui/list-access-error'
import { isForbiddenError } from '@/lib/api-client'
import { Skeleton } from '@/components/ui/skeleton'
import { useActiveTasks, useTaskCounts, useTaskPage } from '@/hooks/use-tasks'
import { loadProblem, loadProblemText } from '@/lib/load-problem'
import { maxTaskPageLimit } from '@/lib/task-list'
import { useAttentionAll } from '@/hooks/use-attention'
import { phaseStyle } from '@/lib/task-status'
import { attentionLanes, attentionSourceNotes, groupByAttention, incompleteText, needsYouEmptyText, type KanbanView } from '@/lib/attention-lanes'
import { cn } from '@/lib/utils'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { ViewSwitch } from './view-switch'
import { AttentionItemCard } from '@/components/attention/attention-item-card'
import { KanbanCard } from './kanban-card'
import type { Task, TaskPhase } from '@/schemas/task'

const viewOptions: { value: KanbanView; label: string }[] = [
  { value: 'attention', label: 'By who acts next' },
  { value: 'phase', label: 'By phase' },
]

function BoardViewSwitch({ view }: { view: KanbanView }) {
  const navigate = useNavigate()
  return (
    <ViewSwitch
      label="Board view"
      value={view}
      options={viewOptions}
      onChange={(next) => navigate({ to: '/kanban', search: { view: next } })}
    />
  )
}

const columns: { phase: TaskPhase; label: string }[] = [
  { phase: 'Pending', label: 'Pending' },
  { phase: 'Scheduled', label: 'Scheduled' },
  { phase: 'Running', label: 'Running' },
  { phase: 'Finalizing', label: 'Finalizing' },
  { phase: 'Succeeded', label: 'Succeeded' },
  { phase: 'Failed', label: 'Failed' },
  { phase: 'Cancelled', label: 'Cancelled' },
]

export const phaseColumnPageSize = 20
export const doneLanePageSize = 50

function ShowMore({ label, loaded, pending, onMore }: { label: string; loaded: number; pending: boolean; onMore: () => void }) {
  if (loaded >= maxTaskPageLimit) {
    return (
      <p className="px-1 text-center text-xs text-muted-foreground">
        Showing the newest {loaded.toLocaleString()}. <Link to="/tasks" className="text-primary underline">See all tasks</Link>
      </p>
    )
  }
  return (
    <Button variant="ghost" size="sm" disabled={pending} aria-label={`Show more ${label} tasks`} onClick={onMore}>
      Show more
    </Button>
  )
}

export function KanbanBoard({ view = 'attention' }: { view?: KanbanView }) {
  return (
    <Page>
      <PageHeader
        title="Board"
        description={view === 'attention' ? 'What needs a person, what agents are working on, and what is done' : 'Kanban view of task execution'}
        action={<BoardViewSwitch view={view} />}
      />
      {view === 'attention' ? <AttentionBoard /> : <PhaseBoard />}
    </Page>
  )
}

function PhaseBoard() {
  const counts = useTaskCounts()
  const error = counts.error && (isForbiddenError(counts.error) || !counts.data) ? counts.error : null
  if (error) {
    return <Card><CardContent><ListAccessError error={error} resource="tasks" /></CardContent></Card>
  }
  return (
    <div className="flex flex-col gap-4 min-[700px]:flex-row min-[700px]:overflow-x-auto pb-4">
      {columns.map(({ phase, label }) => (
        <PhaseColumn key={phase} phase={phase} label={label} total={counts.data?.phases[phase] ?? 0} totalLoading={counts.isLoading} />
      ))}
    </div>
  )
}

function PhaseColumn({ phase, label, total, totalLoading }: { phase: TaskPhase; label: string; total: number; totalLoading: boolean }) {
  const [limit, setLimit] = useState(phaseColumnPageSize)
  const { data, isLoading, isPlaceholderData, error } = useTaskPage({ filters: { phases: [phase] }, limit })
  const problem = loadProblem(error, data !== undefined)
  const tasks = problem ? [] : data?.items ?? []
  const style = phaseStyle(phase)
  return (
    <div className="flex min-w-0 flex-col rounded-[10px] border border-border bg-bar p-2 min-[700px]:min-w-[280px] min-[700px]:flex-1">
      <div className="flex items-center gap-2 mb-3 px-1">
        {style.live && (
          <span
            data-testid="live-indicator"
            className="inline-block size-2 rounded-full bg-live motion-safe:animate-pulse-live"
            aria-hidden="true"
          />
        )}
        <h2 className="label-mono text-foreground">{label}</h2>
        <span
          className={cn(
            'inline-flex items-center justify-center rounded-full border bg-card px-2 py-0.5 font-mono text-xs font-medium tabular-nums',
            style.textClass,
          )}
        >
          {totalLoading ? '…' : Math.max(total, tasks.length).toLocaleString()}
        </span>
      </div>
      <div className="flex flex-col gap-2 min-h-[120px] pb-2">
        {isLoading ? (
          Array.from({ length: 2 }).map((_, i) => (
            <Skeleton key={i} className="h-20 w-full rounded-xl" />
          ))
        ) : problem ? (
          <p className="text-xs text-muted-foreground text-center py-8" role="alert">{loadProblemText('tasks', problem)}</p>
        ) : tasks.length === 0 ? (
          <p className="text-xs text-muted-foreground text-center py-8">No {label.toLowerCase()} tasks</p>
        ) : (
          tasks.map((task) => (
            <KanbanCard key={task.metadata.uid || task.metadata.name} task={task} />
          ))
        )}
        {!problem && data?.metadata?.continue && (
          <ShowMore
            label={label.toLowerCase()}
            loaded={tasks.length}
            pending={isPlaceholderData}
            onMore={() => setLimit((current) => Math.min(current + phaseColumnPageSize, maxTaskPageLimit))}
          />
        )}
      </div>
    </div>
  )
}

function LaneHeader({ label, count, loading }: { label: string; count: number | string | undefined; loading: boolean }) {
  return (
    <div className="flex items-center gap-2 mb-3 px-1">
      <h2 className="label-mono text-foreground">{label}</h2>
      <span className="inline-flex items-center justify-center rounded-full border bg-card px-2 py-0.5 font-mono text-xs font-medium tabular-nums">
        {loading ? '…' : count ?? '–'}
      </span>
    </div>
  )
}

function AttentionBoard() {
  const active = useActiveTasks(10000)
  const [doneLimit, setDoneLimit] = useState(doneLanePageSize)
  const settled = useTaskPage({ filters: { active: false }, limit: doneLimit })
  const attention = useAttentionAll(200, 10000)
  const listError = active.error ?? settled.error
  const loaded = active.data !== undefined && settled.data !== undefined
  const error = listError && (isForbiddenError(listError) || !loaded) ? listError : null
  const isLoading = active.isLoading || settled.isLoading
  const tasks = useMemo(() => {
    const byKey = new Map<string, Task>()
    for (const task of [...(settled.data?.items ?? []), ...(active.data?.items ?? [])]) {
      byKey.set(task.metadata.uid || task.metadata.name, task)
    }
    return [...byKey.values()]
  }, [active.data, settled.data])
  const moreDone = Boolean(settled.data?.metadata?.continue)
  const attentionError = attention.error && (isForbiddenError(attention.error) || !attention.data) ? attention.error : null
  const attentionStale = attention.error && !attentionError ? attention.error : null
  const unsorted = Boolean(attention.error)
  const ranking = attentionError ? undefined : attention.data
  const items = ranking?.items ?? []
  const grouped = groupByAttention(tasks, items)
  const notes = ranking ? attentionSourceNotes(ranking.sources) : undefined

  if (error) {
    return <Card><CardContent><ListAccessError error={error} resource="tasks" /></CardContent></Card>
  }
  return (
    <>
      {attentionStale && (
        <p className="text-sm text-status-failed" role="status">
          Couldn't refresh the attention ranking ({attentionStale instanceof Error ? attentionStale.message : 'request failed'}). Needs you shows the last loaded items; Agents working and Done are not sorted until it loads.
        </p>
      )}
      {ranking?.incomplete && (
        <p className="text-sm text-status-failed" role="status">{incompleteText(ranking.incompleteReasons)}</p>
      )}
      {notes?.approvalsNote && (
        <p className="text-sm text-status-failed" role="status">
          {notes.approvalsNote} Loaded Tasks whose own state shows an approval wait are in Needs you as Waiting for approval, without approval detail.
        </p>
      )}
      {ranking?.truncated && (
        <p className="text-sm text-status-failed" role="status">
          Needs you shows the first {items.length.toLocaleString()} of {ranking.total.toLocaleString()} items. Agents working and Done may include Tasks that need you.
        </p>
      )}
      {notes?.monitorsNote && <p className="text-sm text-muted-foreground">{notes.monitorsNote}</p>}
      {active.data?.truncated && (
        <p className="text-sm text-muted-foreground" role="status">
          Agents working uses the newest {active.data.items.length.toLocaleString()} active tasks. More exist.
        </p>
      )}
      <div className="grid grid-cols-1 gap-4 pb-4 min-[700px]:grid-cols-3">
        {attentionLanes.map(({ lane, label, description }) => {
          const needsYou = lane === 'needsYou'
          const blocked = needsYou ? Boolean(attentionError) : unsorted
          const laneCount = needsYou ? 0 : grouped[lane].length
          const count = blocked
            ? undefined
            : needsYou
              ? (ranking ? ranking.total + grouped.needsYou.length - items.length : undefined)
              : lane === 'done' && moreDone ? `${laneCount.toLocaleString()}+` : laneCount
          const loading = !blocked && (attention.isPending || (!needsYou && isLoading))
          return (
            <section
              key={lane}
              aria-label={label}
              aria-busy={loading || undefined}
              className="flex min-w-0 flex-col rounded-[10px] border border-border bg-bar p-2"
            >
              <LaneHeader label={label} count={count} loading={loading} />
              <p className="px-1 -mt-2 mb-3 text-xs text-muted-foreground">{description}</p>
              <div className="flex flex-col gap-2 min-h-[120px] pb-2">
                {loading ? (
                  Array.from({ length: 2 }).map((_, i) => <Skeleton key={i} className="h-20 w-full rounded-xl" />)
                ) : blocked ? (
                  needsYou ? (
                    <ListAccessError error={attentionError} resource="attention items" />
                  ) : (
                    <p className="text-xs text-muted-foreground text-center py-8">Not sorted: the attention ranking could not be loaded</p>
                  )
                ) : needsYou ? (
                  grouped.needsYou.length === 0 ? (
                    <p className="text-xs text-muted-foreground text-center py-8">{needsYouEmptyText(notes)}</p>
                  ) : (
                    grouped.needsYou.map((item) => <AttentionItemCard key={item.id} item={item} />)
                  )
                ) : grouped[lane].length === 0 ? (
                  <p className="text-xs text-muted-foreground text-center py-8">No {label.toLowerCase()} tasks</p>
                ) : (
                  grouped[lane].map((task: Task) => <KanbanCard key={task.metadata.uid || task.metadata.name} task={task} />)
                )}
                {lane === 'done' && !loading && !blocked && moreDone && (
                  <ShowMore
                    label="done"
                    loaded={settled.data?.items.length ?? 0}
                    pending={settled.isPlaceholderData}
                    onMore={() => setDoneLimit((current) => Math.min(current + doneLanePageSize, maxTaskPageLimit))}
                  />
                )}
              </div>
            </section>
          )
        })}
      </div>
    </>
  )
}
