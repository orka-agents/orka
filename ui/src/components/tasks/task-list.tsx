import { useAppNavigate } from '@/hooks/use-app-navigate'
import { useRef, useState, type ReactNode } from 'react'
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
import { useDebouncedValue } from '@/hooks/use-debounced-value'
import { useDeleteTask, useTaskCounts, useTaskPage } from '@/hooks/use-tasks'
import { useUIStore } from '@/stores/ui'
import type { Task } from '@/schemas/task'
import { taskTypeLabel } from '@/lib/task-status'
import { normalizeTaskSearch } from '@/lib/task-list'
import { timeAgo } from '@/lib/time'
import { actionErrorMessage } from './action-error'
import { isTaskDeleting } from './task-state'
import { taskReason, finishedRevealLimit, type TaskGroup, type TaskStatusFilter } from '@/lib/task-groups'
import { TaskStateBadges } from './task-state-badges'
import { canRunAgain, taskRunAgainRef } from '@/lib/run-again'
import { useRunAgain } from '@/hooks/use-run-again'

export const taskListPageSize = 50
const previewLimits: Record<TaskGroup, number> = { needsYou: 25, inProgress: 25, finished: finishedRevealLimit }
const searchDebounceMs = 250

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

function useGroupPage(group: TaskGroup, search: string, statusFilter: TaskStatusFilter, cursor: string | undefined) {
  const chosen = statusFilter === group
  return useTaskPage({
    filters: { group, search },
    limit: chosen ? taskListPageSize : previewLimits[group],
    cursor: chosen ? cursor : undefined,
    view: group === 'needsYou' ? 'full' : 'summary',
    enabled: chosen || statusFilter === 'all',
  })
}

export function TaskList() {
  const namespace = useUIStore((s) => s.namespace)
  const [filter, setFilter] = useState('')
  const [statusFilter, setStatusFilter] = useState<TaskStatusFilter>('all')
  const search = normalizeTaskSearch(useDebouncedValue(filter, searchDebounceMs))
  const scope = `${namespace}\n${statusFilter}\n${search}`
  const [paging, setPaging] = useState<{ scope: string; cursors: string[] }>({ scope, cursors: [] })
  const cursors = paging.scope === scope ? paging.cursors : []
  const cursor = cursors[cursors.length - 1]
  const pages = {
    needsYou: useGroupPage('needsYou', search, statusFilter, cursor),
    inProgress: useGroupPage('inProgress', search, statusFilter, cursor),
    finished: useGroupPage('finished', search, statusFilter, cursor),
  }
  const allCounts = useTaskCounts()
  const searchCounts = useTaskCounts({ filters: { search }, enabled: search !== '' })
  const matchingCounts = search ? searchCounts : allCounts
  const deleteTask = useDeleteTask()
  const navigate = useAppNavigate()
  const [pendingDelete, setPendingDelete] = useState<Task | null>(null)
  const deletingRef = useRef(false)

  const grouped = statusFilter === 'all'
  const shownGroups = groupOrder.filter((group) => grouped || group === statusFilter)
  const queries = [allCounts, matchingCounts, ...shownGroups.map((group) => pages[group])]
  const error = queries.find((query) => query.error && (isForbiddenError(query.error) || !query.data))?.error ?? null
  const isLoading = !error && queries.some((query) => query.isLoading)
  const total = error ? 0 : allCounts.data?.total ?? 0
  const matching = matchingCounts.data
  const matchingTotal = (grouped ? matching?.total : matching?.groups[statusFilter]) ?? 0
  const sections = error
    ? []
    : shownGroups
      .map((group) => {
        const rows = pages[group].data?.items ?? []
        return { group, title: groupTitles[group], rows, total: Math.max(matching?.groups[group] ?? 0, rows.length) }
      })
      .filter((section) => section.rows.length > 0)
  const shownTotal = sections.reduce((sum, section) => sum + section.rows.length, 0)
  const chosenPage = grouped ? undefined : pages[statusFilter]
  const older = error || chosenPage?.isPlaceholderData ? undefined : chosenPage?.data?.metadata?.continue || undefined
  const page = cursors.length + 1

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
          {total > 0 && (
            <Segmented
              label="Filter tasks by status"
              value={statusFilter}
              options={statusOptions.map((option) => ({ value: option.value, label: `${option.label} ${((option.value === 'all' ? allCounts.data?.total : allCounts.data?.groups[option.value]) ?? 0).toLocaleString()}` }))}
              className="tabular-nums *:px-3 @max-4xl:w-full @max-4xl:*:flex-auto @max-lg:grid @max-lg:grid-cols-2 @max-lg:*:h-11 @max-lg:*:px-2"
              onChange={setStatusFilter}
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
          {total > 0 && (
            <span className="text-[13px] whitespace-nowrap text-muted-foreground tabular-nums" aria-live="polite">
              {search || !grouped ? `${matchingTotal.toLocaleString()} of ${total.toLocaleString()} tasks` : `${total.toLocaleString()} ${total === 1 ? 'task' : 'tasks'}`}
            </span>
          )}
        </div>
        {error && !isLoading && <ListAccessError error={error} resource="tasks" />}
        {!isLoading && !error && total === 0 && shownTotal === 0 && (
          <EmptyState headline="No tasks found. Create one to get started." />
        )}
        {!isLoading && !error && total > 0 && shownTotal === 0 && (
          <EmptyState headline={page > 1 ? 'No older tasks.' : search ? `No tasks match "${search}".` : `No tasks are in "${statusOptionLabels[statusFilter]}".`} />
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
                {grouped && section.total > section.rows.length && (
                  <div className="mt-3 flex justify-center">
                    <Button variant="outline" aria-label={`See all ${section.total.toLocaleString()} ${section.title.toLowerCase()} tasks`} onClick={() => setStatusFilter(section.group)}>
                      See all {section.total.toLocaleString()}
                    </Button>
                  </div>
                )}
              </section>
            ))}
          </>
        )}
      </div>
      {!error && (page > 1 || older) && (
        <nav aria-label="Task pages" className="flex items-center justify-center gap-3">
          <Button variant="outline" disabled={page === 1} onClick={() => setPaging({ scope, cursors: cursors.slice(0, -1) })}>
            Newer
          </Button>
          <span className="text-[13px] text-muted-foreground tabular-nums">Page {page}</span>
          <Button variant="outline" disabled={!older} onClick={() => { if (older) setPaging({ scope, cursors: [...cursors, older] }) }}>
            Older
          </Button>
        </nav>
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
