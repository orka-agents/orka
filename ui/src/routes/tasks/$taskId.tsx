import { createFileRoute } from '@tanstack/react-router'
import { TaskDetail } from '@/components/tasks/task-detail'

export const Route = createFileRoute('/tasks/$taskId')({
  validateSearch: (search: Record<string, unknown>): { tab?: string; approvalId?: string; taskUid?: string } => ({
    tab: typeof search.tab === 'string' ? search.tab : undefined,
    approvalId: typeof search.approvalId === 'string' ? search.approvalId : undefined,
    taskUid: typeof search.taskUid === 'string' ? search.taskUid : undefined,
  }),
  component: TaskDetailPage,
})

function TaskDetailPage() {
  const { taskId } = Route.useParams()
  return <TaskDetail taskId={taskId} />
}
