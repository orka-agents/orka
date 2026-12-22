import { createFileRoute } from '@tanstack/react-router'
import { TaskCreateForm } from '@/components/tasks/task-create-form'
import { parseTaskTypeParam, type TaskTypeParam } from '@/lib/task-type-param'

export const Route = createFileRoute('/tasks/new')({
  validateSearch: (search: Record<string, unknown>): { type?: TaskTypeParam } => ({
    type: parseTaskTypeParam(search.type),
  }),
  component: NewTaskPage,
})

function NewTaskPage() {
  const { type } = Route.useSearch()
  return <TaskCreateForm initialType={type} />
}
