import { SectionHeader } from '@/components/ui/section-header'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { Network, RefreshCw } from 'lucide-react'
import { TaskTraceView } from '@/components/events/task-trace-view'
import { useTaskTrace } from '@/hooks/use-execution-events'
import { ApiError, isForbiddenError } from '@/lib/api-client'

export function TaskTracePanel({ taskId, taskUid }: { taskId: string; taskUid?: string }) {
  const { data: trace, isLoading, error, refetch, isFetching } = useTaskTrace(taskId, true, taskUid)

  if (isLoading) {
    return (
      <div className="space-y-3">
        <Skeleton className="h-6 w-40" />
        <Skeleton className="h-24 w-full" />
        <Skeleton className="h-24 w-full" />
      </div>
    )
  }

  if (error && (isForbiddenError(error) || !trace)) {
    const notImplemented = error instanceof ApiError && error.status === 501
    return (
      <EmptyState
        icon={Network}
        headline={
          notImplemented
            ? 'Execution event storage is not enabled on this server.'
            : 'Failed to load the task trace.'
        }
        hint={notImplemented ? undefined : 'The trace is derived from the task event stream.'}
        action={
          !notImplemented && (
            <Button variant="outline" size="sm" onClick={() => refetch()}>
              <RefreshCw className="mr-1 h-3 w-3" /> Retry
            </Button>
          )
        }
      />
    )
  }

  if (!trace) {
    return (
      <EmptyState icon={Network} headline="No trace available for this task yet." />
    )
  }

  return (
    <div className="space-y-5">
      <SectionHeader
        title="Execution trace"
        caption={
          <Button variant="ghost" size="sm" onClick={() => refetch()} disabled={isFetching}>
            <RefreshCw className={`mr-1 h-3 w-3 ${isFetching ? 'animate-spin' : ''}`} /> Refresh
          </Button>
        }
      />
      {error && (
        <p role="status" className="text-sm text-status-failed">Couldn't refresh the trace ({error.message}). Showing the last loaded one.</p>
      )}
      <TaskTraceView trace={trace} />
    </div>
  )
}
