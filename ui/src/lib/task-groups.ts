import type { Task } from '@/schemas/task'
import { isTaskAwaitingApproval } from '@/lib/attention-lanes'
import { isTaskTerminal } from '@/lib/task-phase'
import { podWaitingMessage } from '@/components/tasks/task-state'

export type TaskGroup = 'needsYou' | 'inProgress' | 'finished'
export type TaskStatusFilter = 'all' | TaskGroup

export const finishedRevealLimit = 10

export function taskGroup(task: Task): TaskGroup {
  if (isTaskAwaitingApproval(task) || task.status?.phase === 'Failed' || podWaitingMessage(task) !== undefined) return 'needsYou'
  return isTaskTerminal(task.status?.phase) ? 'finished' : 'inProgress'
}

export function groupTasks(tasks: Task[]): Record<TaskGroup, Task[]> {
  const groups: Record<TaskGroup, Task[]> = { needsYou: [], inProgress: [], finished: [] }
  for (const task of tasks) groups[taskGroup(task)].push(task)
  return groups
}

export function taskReason(task: Task): string | undefined {
  const message = task.status?.message?.trim()
  return message ? message : undefined
}
