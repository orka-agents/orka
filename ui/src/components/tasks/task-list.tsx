import { useAppNavigate } from '@/hooks/use-app-navigate'
import { useMemo, useRef, useState, type ReactNode } from 'react'
import { Link } from '@tanstack/react-router'
import { toast } from 'sonner'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Button } from '@/components/ui/button'
import { Segmented } from '@/components/ui/segmented'
import { SectionHeader } from '@/components/ui/section-header'
import { Input } from '@/components/ui/input'
import { Skeleton } from '@/components/ui/skeleton'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { ListAccessError } from '@/components/ui/list-access-error'
import { isForbiddenError } from '@/lib/api-client'
import { Plus, Search, Trash2 } from 'lucide-react'
import { Page } from '@/components/layout/page'
import { EmptyState } from '@/components/ui/empty-state'
import { PageHeader } from '@/components/layout/page-header'
import { TaskStatusBadge } from './task-status-badge'
import { useTaskListAll, useDeleteTask } from '@/hooks/use-tasks'
import type { Task } from '@/schemas/task'
import { taskTypeLabel } from '@/lib/task-status'
import { compareTasksNewestFirst, matchesTaskFilter } from '@/lib/task-filter'
import { timeAgo } from '@/lib/time'
import { actionErrorMessage } from './action-error'
import { isTaskDeleting } from './task-state'
import { groupTasks, taskGroup, taskReason, finishedRevealLimit, type TaskGroup, type TaskStatusFilter } from '@/lib/task-groups'
import { TaskStateBadges } from './task-state-badges'
import { canRunAgain, taskRunAgainRef } from '@/lib/run-again'
import { useRunAgain } from '@/hooks/use-run-again'

const rowsPerReveal = 25

function RunAgainButton({ task }: { task: Task }) {
  const { runAgainFromRef, isPending } = useRunAgain()
  return (
    <Button
      variant="outline"
      size="sm"
      className="@max-3xl:h-11"
      disabled={isPending}
      aria-label={`Run again ${task.metadata.name}`}
      onClick={(e) => {
        e.preventDefault()
        e.stopPropagation()
        void runAgainFromRef(taskRunAgainRef(task))
      }}
    >
      {isPending ? 'Starting…' : 'Run again'}
    </Button>
  )
}

const groupOrder: TaskGroup[] = ['needsYou', 'inProgress', 'finished']
const groupTitles: Record<TaskGroup, string> = { needsYou: 'Needs you', inProgress: 'In progress', finished: 'Finished' }
const statusOptions: { value: TaskStatusFilter; label: string }[] = [
  { value: 'all', label: 'All' },
  { value: 'needsYou', label: 'Needs you' },
  { value: 'inProgress', label: 'In progress' },
  { value: 'finished', label: 'Finished' },
]
const statusOptionLabels: Record<TaskStatusFilter, string> = {
  all: 'All',
  needsYou: 'Needs you',
  inProgress: 'In progress',
  finished: 'Finished',
}

function TasksTable({ children, label }: { children: ReactNode; label: string }) {
  return (
    <Table aria-label={label} className="table-fixed @max-3xl:block">
      <TableHeader className="@max-3xl:sr-only @max-3xl:block!">
        <TableRow>
          <TableHead className="pl-0">Task</TableHead>
          <TableHead className="w-[16%]">Agent</TableHead>
          <TableHead className="w-22">Type</TableHead>
          <TableHead className="w-44">Status</TableHead>
          <TableHead className="w-16">Age</TableHead>
          <TableHead className="w-38"><span className="sr-only">Actions</span></TableHead>
        </TableRow>
      </TableHeader>
      <TableBody className="@max-3xl:block">{children}</TableBody>
    </Table>
  )
}

export function TaskList() {
  const { data, isLoading, error: listError } = useTaskListAll('100', 10000)
  const error = listError && (isForbiddenError(listError) || !data) ? listError : null
  const deleteTask = useDeleteTask()
  const navigate = useAppNavigate()
  const [filter, setFilter] = useState('')
  const [statusFilter, setStatusFilter] = useState<TaskStatusFilter>('all')
  const [finishedExpanded, setFinishedExpanded] = useState(false)
  const [shownCount, setShownCount] = useState(rowsPerReveal)
  const [pendingDelete, setPendingDelete] = useState<Task | null>(null)
  const deletingRef = useRef(false)

  const tasks = useMemo(
    () => (error ? [] : [...(data?.items ?? [])].sort(compareTasksNewestFirst)),
    [data, error],
  )
  const counts = useMemo(() => {
    const groups = groupTasks(tasks)
    return { all: tasks.length, needsYou: groups.needsYou.length, inProgress: groups.inProgress.length, finished: groups.finished.length }
  }, [tasks])
  const matching = useMemo(
    () => tasks.filter((task) => matchesTaskFilter(task, filter) && (statusFilter === 'all' || taskGroup(task) === statusFilter)),
    [tasks, filter, statusFilter],
  )
  const grouped = statusFilter === 'all'
  const sections = useMemo(() => {
    const groups = groupTasks(matching)
    let budget = shownCount
    const result: { group: TaskGroup; title: string; total: number; rows: Task[]; older: number }[] = []
    for (const group of groupOrder) {
      const all = groups[group]
      if (all.length === 0) continue
      const allowed = Math.min(budget, all.length)
      const shown = group === 'finished' && !finishedExpanded ? Math.min(allowed, finishedRevealLimit) : allowed
      budget -= allowed
      result.push({ group, title: groupTitles[group], total: all.length, rows: all.slice(0, shown), older: allowed - shown })
    }
    return result
  }, [matching, shownCount, finishedExpanded])
  const shownTotal = sections.reduce((sum, section) => sum + section.rows.length, 0)
  const hiddenByLimit = matching.length - sections.reduce((sum, section) => sum + section.rows.length + section.older, 0)
  const truncated = !error && Boolean(data?.truncated)

  async function confirmDelete() {
    if (!pendingDelete || deletingRef.current) return
    deletingRef.current = true
    const name = pendingDelete.metadata.name
    try {
      await deleteTask.mutateAsync(name)
      toast.success(`Task ${name} deleted`)
    } catch (err) {
      toast.error(actionErrorMessage('Failed to delete task', err))
    } finally {
      deletingRef.current = false
      setPendingDelete(null)
    }
  }

  function renderRow(task: Task, showReason: boolean) {
    const reason = showReason ? taskReason(task) : undefined
    const agent = task.spec.agentRef?.name
    return (
      <TableRow
        key={task.metadata.uid || task.metadata.name}
        className="cursor-pointer focus-within:bg-bar @max-3xl:grid! @max-3xl:grid-cols-[auto_minmax(0,1fr)_auto_auto] @max-3xl:items-center @max-3xl:gap-x-2 @max-3xl:gap-y-1 @max-3xl:py-3 @max-3xl:[&>td]:min-w-0 @max-3xl:[&>td]:p-0! @max-3xl:[&>td]:before:hidden!"
        onClick={(e) => {
          if ((e.target as HTMLElement).closest('a, button')) return
          void navigate({ to: '/tasks/$taskId', params: { taskId: task.metadata.name } })
        }}
      >
        <TableCell className="w-full max-w-0 pl-0 @max-3xl:col-span-3 @max-3xl:max-w-full">
          <Link
            to="/tasks/$taskId"
            params={{ taskId: task.metadata.name }}
            title={task.metadata.name}
            className="block truncate rounded-sm font-mono text-sm font-semibold underline-offset-4 hover:underline focus-visible:underline focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring"
          >
            {task.metadata.name}
          </Link>
          {reason && (
            <span className="mt-0.5 line-clamp-2 text-[13px] whitespace-normal text-muted-foreground [overflow-wrap:anywhere]" title={reason}>
              {reason}
            </span>
          )}
        </TableCell>
        <TableCell label="Agent" className="text-muted-foreground @max-3xl:col-start-2 @max-3xl:row-start-2">
          <span className="block truncate" title={agent}>{agent ?? '–'}</span>
        </TableCell>
        <TableCell label="Type" className="text-muted-foreground @max-3xl:col-start-1 @max-3xl:row-start-2">{taskTypeLabel(task.spec.type)}</TableCell>
        <TableCell label="Status" className="@max-3xl:col-span-2 @max-3xl:row-start-3">
          <span className="flex flex-wrap items-center gap-x-3 gap-y-1 lg:flex-nowrap @3xl:flex-col @3xl:items-start">
            <TaskStatusBadge phase={task.status?.phase} />
            <TaskStateBadges task={task} />
          </span>
        </TableCell>
        <TableCell label="Age" className="font-mono text-[13px] text-muted-foreground @max-3xl:col-start-4 @max-3xl:row-start-1 @max-3xl:justify-self-end @max-3xl:self-start">
          {timeAgo(task.metadata.creationTimestamp, { compact: true })}
        </TableCell>
        <TableCell className="pr-0 @max-3xl:col-span-2 @max-3xl:col-start-3 @max-3xl:row-span-2 @max-3xl:row-start-2">
          <span className="flex items-center justify-end gap-1">
            {showReason && task.status?.phase === 'Failed' && canRunAgain(task) && <RunAgainButton task={task} />}
            <Button
              variant="ghost"
              size="icon"
              className="text-muted-foreground hover:text-destructive focus-visible:text-destructive @max-3xl:size-11"
              aria-label={`Delete task ${task.metadata.name}`}
              title={isTaskDeleting(task) ? 'Deletion in progress' : 'Delete task'}
              disabled={isTaskDeleting(task)}
              onClick={(e) => {
                e.preventDefault()
                e.stopPropagation()
                setPendingDelete(task)
              }}
            >
              <Trash2 className="size-4" />
            </Button>
          </span>
        </TableCell>
      </TableRow>
    )
  }

  const showTable = isLoading || (!error && shownTotal > 0)

  return (
    <Page className="@container">
      <PageHeader
        title="Tasks"
        description="Everything handed to an agent, a model or a container in this namespace."
        action={
          <Button asChild className="h-10 @max-lg:h-11">
            <Link to="/tasks/new">
              <Plus className="size-4" aria-hidden="true" />
              New task
            </Link>
          </Button>
        }
      />
      <div className="flex flex-col gap-6">
        <div className="flex flex-wrap items-center gap-x-4 gap-y-3">
          {tasks.length > 0 && (
            <Segmented
              label="Filter tasks by status"
              value={statusFilter}
              options={statusOptions.map((option) => ({ value: option.value, label: `${option.label} ${counts[option.value]}` }))}
              className="tabular-nums *:px-3 @max-4xl:w-full @max-4xl:*:flex-auto @max-lg:grid @max-lg:grid-cols-2 @max-lg:*:h-11 @max-lg:*:px-2"
              onChange={(value) => {
                setStatusFilter(value)
                setShownCount(rowsPerReveal)
              }}
            />
          )}
          <div className="relative min-w-0 flex-[1_1_260px] @max-lg:basis-full">
            <Search aria-hidden="true" className="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-muted-foreground" />
            <Input
              type="search"
              aria-label="Filter tasks"
              placeholder="Filter by name, agent or type"
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
              className="h-10 pl-9 @max-lg:h-11"
            />
          </div>
          {tasks.length > 0 && (
            <span className="text-[13px] whitespace-nowrap text-muted-foreground tabular-nums" aria-live="polite">
              {filter || statusFilter !== 'all' ? `${matching.length} of ${tasks.length} loaded` : `${tasks.length} loaded`}
              {truncated ? ' · more available' : ''}
            </span>
          )}
        </div>
        {truncated && (
          <p className="text-sm text-muted-foreground" role="status">
            Only the first {tasks.length.toLocaleString()} tasks in resource-key order were loaded, so newer tasks may be missing. More tasks exist.
          </p>
        )}
        {error && !isLoading && <ListAccessError error={error} resource="tasks" />}
        {!isLoading && !error && tasks.length === 0 && (
          <EmptyState headline="No tasks found. Create one to get started." />
        )}
        {!isLoading && !error && tasks.length > 0 && matching.length === 0 && (
          <EmptyState headline={filter.trim() ? `No loaded tasks match "${filter.trim()}".` : `No loaded tasks are in "${statusOptionLabels[statusFilter]}".`} />
        )}
        {showTable && isLoading && (
          <TasksTable label="Loading tasks">
            {Array.from({ length: 5 }).map((_, i) => (
              <TableRow key={i} className="@max-3xl:block">
                <TableCell colSpan={6} className="px-0 @max-3xl:block">
                  <div className="flex flex-col gap-2 @3xl:flex-row @3xl:items-center @3xl:gap-6">
                    <Skeleton className="h-4 w-2/3 @3xl:w-1/3" />
                    <Skeleton className="h-4 w-1/3 @3xl:w-1/4" />
                    <Skeleton className="h-4 w-24" />
                  </div>
                </TableCell>
              </TableRow>
            ))}
          </TasksTable>
        )}
        {showTable && !isLoading && (
          <>
            {sections.map((section) => (
              <section key={section.group} aria-label={section.title}>
                {grouped && <SectionHeader title={section.title} count={section.total} />}
                <TasksTable label={section.title}>{section.rows.map((task) => renderRow(task, section.group === 'needsYou'))}</TasksTable>
                {section.group === 'finished' && section.older > 0 && (
                  <div className="mt-3 flex justify-center">
                    <Button variant="outline" onClick={() => setFinishedExpanded(true)}>
                      Show {section.older} older tasks
                    </Button>
                  </div>
                )}
              </section>
            ))}
          </>
        )}
      </div>
      {hiddenByLimit > 0 && (
        <div className="flex justify-center">
          <Button variant="outline" onClick={() => setShownCount((count) => count + rowsPerReveal)}>
            Show more ({hiddenByLimit} remaining)
          </Button>
        </div>
      )}
      <Dialog open={pendingDelete !== null} onOpenChange={(open) => { if (!open && !deleteTask.isPending) setPendingDelete(null) }}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete task?</DialogTitle>
            <DialogDescription>
              <span className="font-mono">{pendingDelete?.metadata.name}</span> will be deleted. A running task is cancelled.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setPendingDelete(null)} disabled={deleteTask.isPending}>
              Cancel
            </Button>
            <Button variant="destructive" onClick={confirmDelete} disabled={deleteTask.isPending}>
              {deleteTask.isPending ? 'Deleting…' : 'Delete'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </Page>
  )
}
