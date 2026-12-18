import { describe, it, expect } from 'vitest'
import type { Task } from '@/schemas/task'
import { taskGroup, taskReason } from './task-groups'

function task(name: string, status?: Task['status']): Task {
  return { metadata: { name }, spec: { type: 'container' }, status } as Task
}

describe('task groups', () => {
  it('puts failed, approval-waiting and pod-stuck tasks in needsYou', () => {
    expect(taskGroup(task('a', { phase: 'Failed' }))).toBe('needsYou')
    expect(taskGroup(task('b', { phase: 'Running', conditions: [{ type: 'WaitingForApproval', status: 'True' }] } as Task['status']))).toBe('needsYou')
    expect(taskGroup(task('c', { phase: 'Running', message: 'pod waiting: ImagePullBackOff' }))).toBe('needsYou')
  })

  it('splits the rest by terminal phase and treats a missing status as in progress', () => {
    expect(['Pending', undefined].map((phase) => taskGroup(task('a', phase ? { phase } as Task['status'] : undefined)))).toEqual(['inProgress', 'inProgress'])
    expect(['Succeeded', 'Cancelled'].map((phase) => taskGroup(task('b', { phase } as Task['status'])))).toEqual(['finished', 'finished'])
  })

  it('returns a reason only when the status has a message', () => {
    expect(taskReason(task('a', { phase: 'Failed', message: ' boom ' }))).toBe('boom')
    expect(taskReason(task('b', { phase: 'Failed', message: '  ' }))).toBeUndefined()
    expect(taskReason(task('c'))).toBeUndefined()
  })
})
