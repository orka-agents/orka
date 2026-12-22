import { renderHook, waitFor, act } from '@testing-library/react'
import { QueryClient, QueryClientProvider, focusManager } from '@tanstack/react-query'
import { http, HttpResponse } from 'msw'
import type { ReactNode } from 'react'
import { server } from '@/test/mocks/server'
import { serveTasks, type TaskListRequestLog } from '@/test/mocks/task-list'
import type { Task, TaskPhase } from '@/schemas/task'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import {
  maxChartedTaskPages,
  useActiveTasks,
  useChartedTasks,
  useTaskCounts,
  useTaskListAll,
  useTaskPage,
  useTask,
  useTaskResult,
  useCreateTask,
  useDeleteTask,
  useTaskEvents,
} from './use-tasks'
import { maxListWalkPages } from '@/lib/list-api'

function createWrapper() {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
  })
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  )
}

beforeEach(() => {
  useAuthStore.setState({ token: 'test-token' })
  useUIStore.setState({ namespace: 'default', sidebarCollapsed: false, theme: 'light' })
})

function listTask(name: string, phase: string, minute: number): Task {
  return {
    metadata: { name, namespace: 'default', uid: `uid-${name}`, creationTimestamp: new Date(Date.parse('2026-01-01T00:00:00Z') + minute * 60_000).toISOString() },
    spec: { type: 'agent' },
    status: { phase: phase as TaskPhase },
  }
}

describe('useTaskPage', () => {
  it('asks for one newest-first summary page with the filters and cursor it was given', async () => {
    const requests: TaskListRequestLog = []
    server.use(serveTasks(Array.from({ length: 7 }, (_, i) => listTask(`task-${i}`, i % 2 ? 'Running' : 'Succeeded', i)), requests))

    const first = renderHook(
      () => useTaskPage({ filters: { phases: ['Running', 'Pending'], search: '  TASK  ' }, limit: 2, refetchInterval: false }),
      { wrapper: createWrapper() },
    )
    await waitFor(() => expect(first.result.current.data?.items.map((task) => task.metadata.name)).toEqual(['task-5', 'task-3']))
    const cursor = first.result.current.data?.metadata?.continue
    expect(cursor).toBeTruthy()
    expect(Object.fromEntries(requests[0])).toEqual({
      namespace: 'default', limit: '2', view: 'summary', sort: 'newest', phase: 'Running,Pending', search: 'task',
    })

    const second = renderHook(
      () => useTaskPage({ filters: { phases: ['Running', 'Pending'], search: 'task' }, limit: 2, cursor, refetchInterval: false }),
      { wrapper: createWrapper() },
    )
    await waitFor(() => expect(second.result.current.data?.items.map((task) => task.metadata.name)).toEqual(['task-1']))
    expect(second.result.current.data?.metadata?.continue).toBeUndefined()
    expect(requests).toHaveLength(2)
    expect(requests[1].get('continue')).toBe(cursor)
  })

  it('caps the page size at the server maximum', async () => {
    const requests: TaskListRequestLog = []
    server.use(serveTasks([], requests))
    const { result } = renderHook(() => useTaskPage({ limit: 5000, refetchInterval: false }), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))
    expect(requests[0].get('limit')).toBe('500')
  })

  it('polls one request per interval and pauses while the tab is hidden', async () => {
    const requests: TaskListRequestLog = []
    server.use(serveTasks([listTask('only', 'Running', 0)], requests))
    try {
      renderHook(() => useTaskPage({ limit: 50, refetchInterval: 20 }), { wrapper: createWrapper() })
      await waitFor(() => expect(requests.length).toBeGreaterThan(2))

      act(() => focusManager.setFocused(false))
      await new Promise((resolve) => setTimeout(resolve, 60))
      const whileHidden = requests.length
      await new Promise((resolve) => setTimeout(resolve, 150))
      expect(requests.length).toBe(whileHidden)

      act(() => focusManager.setFocused(true))
      await waitFor(() => expect(requests.length).toBeGreaterThan(whileHidden))
    } finally {
      focusManager.setFocused(undefined)
    }
  })
})

describe('useActiveTasks', () => {
  it('follows continue tokens through every active task', async () => {
    const seen: (string | null)[] = []
    server.use(http.get('/api/v1/tasks', ({ request }) => {
      const params = new URL(request.url).searchParams
      expect(params.get('active')).toBe('true')
      expect(params.get('view')).toBe('summary')
      expect(params.get('limit')).toBe('500')
      const token = params.get('continue')
      seen.push(token)
      if (!token) {
        return HttpResponse.json({ items: [], metadata: { continue: 'next-page' } })
      }
      return HttpResponse.json({
        items: [{ metadata: { name: 'late-running', namespace: 'default', uid: 'late' }, spec: { type: 'agent' }, status: { phase: 'Running' } }],
        metadata: {},
      })
    }))

    const { result } = renderHook(() => useActiveTasks(false), { wrapper: createWrapper() })

    await waitFor(() => expect(result.current.data?.items[0]?.metadata.name).toBe('late-running'))
    expect(seen).toEqual([null, 'next-page'])
  })

  it('rejects a repeated continuation cursor', async () => {
    server.use(http.get('/api/v1/tasks', () =>
      HttpResponse.json({ items: [], metadata: { continue: 'same-page' } }),
    ))

    const { result } = renderHook(() => useActiveTasks(false), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.isError).toBe(true))
    expect(result.current.error).toEqual(new Error('task list pagination repeated continuation cursor'))
  })

  it('reports when the bounded list walk stops before the collection ends', async () => {
    let calls = 0
    server.use(http.get('/api/v1/tasks', () => {
      calls += 1
      return HttpResponse.json({
        items: [{ metadata: { name: `task-${calls}`, namespace: 'default', uid: `uid-${calls}` }, spec: { type: 'agent' } }],
        metadata: { continue: `page-${calls}` },
      })
    }))

    const { result } = renderHook(() => useActiveTasks(false), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))
    expect(calls).toBe(maxListWalkPages)
    expect(result.current.data?.items).toHaveLength(maxListWalkPages)
    expect(result.current.data?.truncated).toBe(true)
    expect(result.current.data?.metadata.continue).toBe(`page-${maxListWalkPages}`)
  })
})

describe('useChartedTasks', () => {
  it('asks for tasks active in the charted window and stops at its page bound', async () => {
    const requests: URLSearchParams[] = []
    server.use(http.get('/api/v1/tasks', ({ request }) => {
      requests.push(new URL(request.url).searchParams)
      return HttpResponse.json({ items: [listTask(`task-${requests.length}`, 'Running', 0)], metadata: { continue: `page-${requests.length}` } })
    }))
    const { result } = renderHook(() => useChartedTasks(false), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.data?.truncated).toBe(true))
    expect(requests).toHaveLength(maxChartedTaskPages)
    expect(Object.fromEntries(requests[0])).toEqual({ namespace: 'default', limit: '500', view: 'summary', sort: 'newest', activeWithin: '6h' })
  })
})

describe('useTaskCounts', () => {
  it('reads totals by phase and group in one request', async () => {
    const requests: TaskListRequestLog = []
    server.use(serveTasks([
      listTask('a', 'Succeeded', 0), { ...listTask('b', 'Failed', 30), status: { phase: 'Failed', completionTime: new Date().toISOString() } }, listTask('c', 'Running', 60),
      { metadata: { name: 'd', namespace: 'default', uid: 'uid-d' }, spec: { type: 'agent' } },
    ], requests))
    const { result } = renderHook(() => useTaskCounts({ refetchInterval: false }), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))
    expect(result.current.data).toEqual({
      total: 4, active: 2, phases: { Succeeded: 1, Failed: 1, Running: 1, Pending: 1 }, groups: { finished: 1, needsYou: 1, inProgress: 2 },
    })
    expect(requests.map((params) => Object.fromEntries(params))).toEqual([{ namespace: 'default', view: 'counts' }])
  })
})

describe('useTaskListAll', () => {
  it('follows continue tokens and returns all task pages', async () => {
    const seen: (string | null)[] = []
    server.use(http.get('/api/v1/tasks', ({ request }) => {
      const token = new URL(request.url).searchParams.get('continue')
      seen.push(token)
      if (!token) {
        return HttpResponse.json({ items: [], metadata: { continue: 'next-page' } })
      }
      return HttpResponse.json({
        items: [{ metadata: { name: 'late-running', namespace: 'default', uid: 'late' }, spec: { type: 'agent' }, status: { phase: 'Running' } }],
        metadata: {},
      })
    }))

    const { result } = renderHook(() => useTaskListAll('100', false), { wrapper: createWrapper() })

    await waitFor(() => expect(result.current.data?.items[0]?.metadata.name).toBe('late-running'))
    expect(seen).toEqual([null, 'next-page'])
  })

  it('rejects a repeated continuation cursor', async () => {
    server.use(http.get('/api/v1/tasks', () =>
      HttpResponse.json({ items: [], metadata: { continue: 'same-page' } }),
    ))

    const { result } = renderHook(() => useTaskListAll('100', false), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.isError).toBe(true))
    expect(result.current.error).toEqual(new Error('task list pagination repeated continuation cursor'))
  })

  it('reports when the bounded list walk stops before the collection ends', async () => {
    let calls = 0
    server.use(http.get('/api/v1/tasks', () => {
      calls += 1
      return HttpResponse.json({
        items: [{ metadata: { name: `task-${calls}`, namespace: 'default', uid: `uid-${calls}` }, spec: { type: 'agent' } }],
        metadata: { continue: `page-${calls}` },
      })
    }))

    const { result } = renderHook(() => useTaskListAll('100', false), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))
    expect(calls).toBe(maxListWalkPages)
    expect(result.current.data?.items).toHaveLength(maxListWalkPages)
    expect(result.current.data?.truncated).toBe(true)
    expect(result.current.data?.metadata.continue).toBe(`page-${maxListWalkPages}`)
  })
})

describe('useTask', () => {
  it('returns a single task by id', async () => {
    const { result } = renderHook(() => useTask('my-task'), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))
    expect(result.current.data).toMatchObject({
      metadata: { name: 'my-task', namespace: 'default' },
      status: { phase: 'Succeeded' },
    })
  })

  it('uses the supplied refetch interval for task detail polling', async () => {
    let calls = 0
    server.use(http.get('/api/v1/tasks/poll-task', () => {
      calls += 1
      return HttpResponse.json({
        metadata: { name: 'poll-task', namespace: 'default', uid: 'uid-poll' },
        spec: { type: 'container', image: 'alpine' },
        status: { phase: 'Running' },
      })
    }))

    renderHook(() => useTask('poll-task', 20), { wrapper: createWrapper() })

    await waitFor(() => expect(calls).toBeGreaterThan(1))
  })
})

describe('useTask on 404', () => {
  it('keeps polling a task that has never been seen, without burst retries', async () => {
    let calls = 0
    server.use(http.get('/api/v1/tasks/gone-task', () => {
      calls += 1
      return HttpResponse.json({ error: { code: 404, message: 'task not found' } }, { status: 404 })
    }))

    const { result } = renderHook(() => useTask('gone-task', 20), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.isError).toBe(true))
    const seen = calls
    await waitFor(() => expect(calls).toBeGreaterThan(seen))
  })

  it('stops polling once a previously loaded task 404s', async () => {
    let calls = 0
    server.use(http.get('/api/v1/tasks/deleted-task', () => {
      calls += 1
      if (calls === 1) {
        return HttpResponse.json({ metadata: { name: 'deleted-task' }, status: { phase: 'Running' } })
      }
      return HttpResponse.json({ error: { code: 404, message: 'task not found' } }, { status: 404 })
    }))

    const { result } = renderHook(() => useTask('deleted-task', 20), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.data).toBeTruthy())
    await waitFor(() => expect(calls).toBeGreaterThanOrEqual(2))
    await new Promise((resolve) => setTimeout(resolve, 200))
    const seen = calls
    await new Promise((resolve) => setTimeout(resolve, 200))
    expect(calls).toBe(seen)
  })
})

describe('useTaskResult', () => {
  it('starts disabled and returns result on refetch', async () => {
    const { result } = renderHook(() => useTaskResult('my-task'), { wrapper: createWrapper() })
    expect(result.current.isFetching).toBe(false)
    expect(result.current.data).toBeUndefined()

    await act(async () => {
      await result.current.refetch()
    })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))
    expect(result.current.data).toEqual({ result: 'task output' })
  })

  it('fetches on its own once enabled', async () => {
    const { result } = renderHook(() => useTaskResult('my-task', true), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))
    expect(result.current.data).toEqual({ result: 'task output' })
  })
})



describe('useTaskEvents', () => {
  it('fetches pages until the initial latest sequence is covered', async () => {
    const requests: string[] = []
    server.use(
      http.get('/api/v1/tasks/:id/events', ({ request, params }) => {
        const url = new URL(request.url)
        requests.push(url.search)
        const after = url.searchParams.get('after')
        if (!after) {
          return HttpResponse.json({
            namespace: 'default',
            streamType: 'task',
            streamID: params.id,
            afterSeq: 0,
            latestSeq: 1001,
            events: [{
              id: 'default/task/my-task/1000',
              namespace: 'default',
              streamType: 'task',
              streamID: params.id,
              seq: 1000,
              type: 'ModelRequestCompleted',
              severity: 'info',
              inputTokens: 5,
              outputTokens: 7,
              createdAt: '2026-01-01T00:00:00Z',
            }],
          })
        }
        if (after === '1000') {
          return HttpResponse.json({
            namespace: 'default',
            streamType: 'task',
            streamID: params.id,
            afterSeq: 1000,
            latestSeq: 1001,
            events: [{
              id: 'default/task/my-task/1001',
              namespace: 'default',
              streamType: 'task',
              streamID: params.id,
              seq: 1001,
              type: 'ModelRequestCompleted',
              severity: 'info',
              inputTokens: 11,
              outputTokens: 13,
              createdAt: '2026-01-01T00:00:01Z',
            }],
          })
        }
        expect(after).toBe('1001')
        return HttpResponse.json({
          namespace: 'default',
          streamType: 'task',
          streamID: params.id,
          afterSeq: 1001,
          latestSeq: 1001,
          events: [],
        })
      }),
    )

    const { result } = renderHook(() => useTaskEvents('my-task'), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))

    expect(requests).toEqual([
      '?namespace=default&limit=1000',
      '?namespace=default&limit=1000&after=1000',
    ])
    expect(result.current.data?.latestSeq).toBe(1001)
    expect(result.current.data?.events.map((event) => event.seq)).toEqual([1000, 1001])

    await act(async () => {
      await result.current.refetch()
    })
    expect(requests).toEqual([
      '?namespace=default&limit=1000',
      '?namespace=default&limit=1000&after=1000',
      '?namespace=default&limit=1000&after=1001',
    ])
    expect(result.current.data?.events.map((event) => event.seq)).toEqual([1000, 1001])
  })

  it('does not advance cursor past retained events when latest grows mid-fetch', async () => {
    const requests: string[] = []
    server.use(
      http.get('/api/v1/tasks/:id/events', ({ request, params }) => {
        const url = new URL(request.url)
        requests.push(url.search)
        const after = url.searchParams.get('after')
        if (!after) {
          return HttpResponse.json({
            namespace: 'default',
            streamType: 'task',
            streamID: params.id,
            afterSeq: 0,
            latestSeq: 2000,
            events: [{
              id: 'default/task/my-task/1999',
              namespace: 'default',
              streamType: 'task',
              streamID: params.id,
              seq: 1999,
              type: 'ModelRequestCompleted',
              severity: 'info',
              createdAt: '2026-01-01T00:00:00Z',
            }],
          })
        }
        if (after === '1999') {
          return HttpResponse.json({
            namespace: 'default',
            streamType: 'task',
            streamID: params.id,
            afterSeq: 1999,
            latestSeq: 2500,
            events: [{
              id: 'default/task/my-task/2000',
              namespace: 'default',
              streamType: 'task',
              streamID: params.id,
              seq: 2000,
              type: 'ModelRequestCompleted',
              severity: 'info',
              createdAt: '2026-01-01T00:00:01Z',
            }],
          })
        }
        expect(after).toBe('2000')
        return HttpResponse.json({
          namespace: 'default',
          streamType: 'task',
          streamID: params.id,
          afterSeq: 2000,
          latestSeq: 2500,
          events: [],
        })
      }),
    )

    const { result } = renderHook(() => useTaskEvents('my-task'), { wrapper: createWrapper() })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))

    expect(result.current.data?.latestSeq).toBe(2000)
    expect(result.current.data?.events.map((event) => event.seq)).toEqual([1999, 2000])

    await act(async () => {
      await result.current.refetch()
    })
    await waitFor(() => expect(result.current.data?.latestSeq).toBe(2500))
    expect(requests).toEqual([
      '?namespace=default&limit=1000',
      '?namespace=default&limit=1000&after=1999',
      '?namespace=default&limit=1000&after=2000',
    ])
  })
})


describe('useCreateTask', () => {
  it('creates a task via mutation', async () => {
    const { result } = renderHook(() => useCreateTask(), { wrapper: createWrapper() })
    act(() => {
      result.current.mutate({ type: 'container', image: 'alpine' })
    })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))
    expect(result.current.data).toMatchObject({ metadata: { name: 'new-task' } })
  })
})

describe('useDeleteTask', () => {
  it('deletes a task via mutation', async () => {
    const { result } = renderHook(() => useDeleteTask(), { wrapper: createWrapper() })
    act(() => {
      result.current.mutate('task-to-delete')
    })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))
  })
})
