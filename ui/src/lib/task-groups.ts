import type { Task } from '@/schemas/task'
import { isTaskAwaitingApproval } from '@/lib/attention-lanes'
import { isTaskTerminal } from '@/lib/task-phase'
import { podWaitingMessage } from '@/components/tasks/task-state'

export type TaskGroup = 'needsYou' | 'inProgress' | 'finished'
export type TaskStatusFilter = 'all' | TaskGroup

const failedNeedsYouMs = 24 * 60 * 60 * 1000

function taskEndedAt(task: Task): number {
  const { completionTime, conditions = [], execution } = task.status ?? {}
  const outcomeUnknown = execution?.state === 'OutcomeUnknown' || execution?.outcome === 'OutcomeUnknown'
  const times = [
    ...(completionTime ? [completionTime] : [task.metadata.creationTimestamp, ...conditions.map((c) => c.lastTransitionTime)]),
    ...(outcomeUnknown ? [execution.lastTransitionTime] : []),
  ]
  return Math.max(0, ...times.map((time) => Date.parse(time ?? '')).filter((time) => !Number.isNaN(time)))
}

export function taskGroup(task: Task): TaskGroup {
  const recentlyFailed = task.status?.phase === 'Failed' && taskEndedAt(task) >= Date.now() - failedNeedsYouMs
  if (isTaskAwaitingApproval(task) || recentlyFailed || podWaitingMessage(task) !== undefined) return 'needsYou'
  return isTaskTerminal(task.status?.phase) ? 'finished' : 'inProgress'
}

export function taskReason(task: Task): string | undefined {
  const message = task.status?.message?.trim()
  return message ? message : undefined
}
