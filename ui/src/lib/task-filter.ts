import type { Task } from '@/schemas/task'
import { taskTypeLabel } from '@/lib/task-status'

export function matchesTaskFilter(task: Task, filter: string): boolean {
  const needle = filter.trim().toLowerCase()
  if (!needle) return true
  const name = task.metadata.name.toLowerCase()
  const tokens = [task.spec.type, task.status?.phase ?? '', taskTypeLabel(task.spec.type)]
    .filter(Boolean)
    .map((token) => token.toLowerCase())
  const agent = (task.spec.agentRef?.name ?? '').toLowerCase()
  return needle.split(/\s+/).every((term) => name.includes(term) || agent.includes(term) || tokens.some((token) => token.startsWith(term)))
}
