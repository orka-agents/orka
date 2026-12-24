import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ListResponse } from '@/lib/list-api'
import type { Task } from '@/schemas/task'
import { queryTaskList } from './task-list-query'

afterEach(() => vi.useRealTimers())

describe('demo task list paging', () => {
  it('goes on after the cursor row even when that row has left the group', () => {
    vi.useFakeTimers({ now: new Date('2026-03-02T00:00:00Z') })
    const failed = (name: string, completionTime: string) =>
      ({ metadata: { name, uid: name }, spec: { type: 'container' }, status: { phase: 'Failed', completionTime } }) as Task
    const tasks = [failed('a', '2026-03-01T12:00:00Z'), failed('b', '2026-03-01T00:00:01Z'), failed('c', '2026-03-01T12:00:00Z')]
    const page = (cursor: string) => {
      const result = queryTaskList(tasks, new URLSearchParams({ group: 'needsYou', limit: '2', continue: cursor }))
      if (result.status !== 200) throw new Error(result.message)
      const { items, metadata } = result.body as ListResponse<Task>
      return { names: items.map((task) => task.metadata.name), next: metadata?.continue ?? '' }
    }
    const first = page('')
    expect(first.names).toEqual(['a', 'b'])
    vi.advanceTimersByTime(60_000)
    expect(page(first.next)).toEqual({ names: ['c'], next: '' })
  })
})
