import { Link } from '@tanstack/react-router'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { ListTodo } from 'lucide-react'
import type { Task } from '@/schemas/task'
import { timeAgo } from '@/lib/time'
import { TaskStatusBadge } from '@/components/tasks/task-status-badge'
import { TaskStateBadges } from '@/components/tasks/task-state-badges'
import { loadProblemText, type LoadProblem } from '@/lib/load-problem'

function Heading({ children }: { children: React.ReactNode }) {
  return <h3 className="label-mono text-muted-foreground">{children}</h3>
}

export function RecentTasks({
  tasks,
  isLoading,
  problem,
  isTruncated,
}: {
  tasks?: Task[]
  isLoading?: boolean
  problem?: LoadProblem
  isTruncated?: boolean
}) {
  if (problem) {
    return (
      <div className="flex flex-col gap-3">
        <Heading>Recent Tasks</Heading>
        <p className="text-sm text-muted-foreground" role="alert">
          {loadProblemText('tasks', problem)}
        </p>
      </div>
    )
  }
  if (isLoading) {
    return (
      <div className="flex flex-col gap-3">
        <Heading>Recent Tasks</Heading>
        <div className="space-y-3">
          {Array.from({ length: 5 }).map((_, i) => (
            <div key={i} className="flex items-center justify-between">
              <Skeleton className="h-4 w-48" />
              <Skeleton className="h-5 w-20" />
            </div>
          ))}
        </div>
      </div>
    )
  }

  const recent = [...(tasks ?? [])]
    .sort((a, b) => {
      const aTime = a.metadata.creationTimestamp ? Date.parse(a.metadata.creationTimestamp) : 0
      const bTime = b.metadata.creationTimestamp ? Date.parse(b.metadata.creationTimestamp) : 0
      return bTime - aTime
    })
    .slice(0, 10)

  return (
    <div className="flex min-w-0 flex-col gap-3">
      <div className="space-y-1">
        <Heading>{isTruncated ? 'Task sample' : 'Recent Tasks'}</Heading>
        {isTruncated && (
          <p className="text-xs text-muted-foreground">
            Sorted by timestamp within the loaded sample. Newer tasks may exist outside it.
          </p>
        )}
      </div>
      {recent.length === 0 ? (
        <EmptyState
          icon={ListTodo}
          headline="No tasks yet"
          hint="Tasks you create will show up here."
        />
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Name</TableHead>
              <TableHead>Type</TableHead>
              <TableHead>Namespace</TableHead>
              <TableHead>Phase</TableHead>
              <TableHead>Age</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {recent.map((task) => (
              <TableRow key={task.metadata.uid || task.metadata.name}>
                <TableCell className="w-full max-w-0">
                  <Link
                    to="/tasks/$taskId"
                    params={{ taskId: task.metadata.name }}
                    title={task.metadata.name}
                    className="block truncate font-mono text-sm font-semibold hover:underline"
                  >
                    {task.metadata.name}
                  </Link>
                </TableCell>
                <TableCell label="Type" className="text-muted-foreground">{task.spec.type}</TableCell>
                <TableCell label="Namespace" className="text-muted-foreground">{task.metadata.namespace}</TableCell>
                <TableCell label="Phase">
                  <span className="flex flex-wrap items-center gap-1 lg:flex-nowrap">
                    <TaskStatusBadge phase={task.status?.phase} />
                    <TaskStateBadges task={task} />
                  </span>
                </TableCell>
                <TableCell label="Age" className="font-mono text-[13px] text-muted-foreground">
                  {timeAgo(task.metadata.creationTimestamp)}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
    </div>
  )
}
