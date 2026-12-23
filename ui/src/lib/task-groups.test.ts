import { describe, it, expect } from 'vitest'
import type { Task } from '@/schemas/task'
import { taskGroup, taskReason } from './task-groups'

function task(name: string, status?: Task['status']): Task {
  return { metadata: { name }, spec: { type: 'container' }, status } as Task
}

describe('task groups', () => {
  it('puts failed, approval-waiting and pod-stuck tasks in needsYou', () => {
    expect(taskGroup(task('a', { phase: 'Failed', completionTime: new Date().toISOString() }))).toBe('needsYou')
    expect(taskGroup(task('b', { phase: 'Running', conditions: [{ type: 'WaitingForApproval', status: 'True' }] } as Task['status']))).toBe('needsYou')
    expect(taskGroup(task('c', { phase: 'Running', message: 'pod waiting: ImagePullBackOff' }))).toBe('needsYou')
  })

  it('splits the rest by terminal phase and treats a missing status as in progress', () => {
    expect(['Pending', undefined].map((phase) => taskGroup(task('a', phase ? { phase } as Task['status'] : undefined)))).toEqual(['inProgress', 'inProgress'])
    expect(['Succeeded', 'Cancelled'].map((phase) => taskGroup(task('b', { phase } as Task['status'])))).toEqual(['finished', 'finished'])
  })

  it('moves a failed task to finished 24 hours after it ended', () => {
    const ago = (hours: number) => new Date(Date.now() - hours * 3_600_000).toISOString()
    const failed = (created: number, status: Partial<NonNullable<Task['status']>>) =>
      taskGroup({ metadata: { name: 'a', creationTimestamp: ago(created) }, spec: { type: 'container' }, status: { phase: 'Failed', ...status } } as Task)
    const condition = (hours: number) => ({ conditions: [{ type: 'Ready', status: 'False', lastTransitionTime: ago(hours) }] })
    expect(failed(90, { completionTime: ago(23) })).toBe('needsYou')
    expect(failed(26, { completionTime: ago(25) })).toBe('finished')
    expect(failed(200, { completionTime: ago(1) })).toBe('needsYou')
    expect(failed(80, condition(1))).toBe('needsYou')
    expect(failed(80, condition(30))).toBe('finished')
    const unknown = (hours: number) => ({ completionTime: ago(48), execution: { state: 'OutcomeUnknown' as const, lastTransitionTime: ago(hours) } })
    expect(failed(90, unknown(1))).toBe('needsYou')
    expect(failed(90, unknown(47))).toBe('finished')
    expect(failed(90, { completionTime: ago(48), execution: { state: 'Failed', lastTransitionTime: ago(1) } })).toBe('finished')
    expect(failed(1, {})).toBe('needsYou')
    expect(failed(30, {})).toBe('finished')
  })

  it('keeps old approvals and stuck pods in needsYou', () => {
    const old = (status: unknown) =>
      taskGroup({ metadata: { name: 'a', creationTimestamp: '2026-01-01T00:00:00Z' }, spec: { type: 'container' }, status } as Task)
    expect(old({ phase: 'Running', message: 'waiting for approval a for b' })).toBe('needsYou')
    expect(old({ phase: 'Running', message: 'pod waiting: ImagePullBackOff' })).toBe('needsYou')
  })

  it('returns a reason only when the status has a message', () => {
    expect(taskReason(task('a', { phase: 'Failed', message: ' boom ' }))).toBe('boom')
    expect(taskReason(task('b', { phase: 'Failed', message: '  ' }))).toBeUndefined()
    expect(taskReason(task('c'))).toBeUndefined()
  })
})
