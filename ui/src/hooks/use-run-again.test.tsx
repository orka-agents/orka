import { renderHook, waitFor, act } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { http, HttpResponse } from 'msw'
import type { ReactNode } from 'react'
import { server } from '@/test/mocks/server'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

const navigateMock = vi.hoisted(() => vi.fn())
vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return { ...actual, useNavigate: () => navigateMock }
})
vi.mock('sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

import { toast } from 'sonner'
import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { useRunAgain } from './use-run-again'
import type { Task } from '@/schemas/task'

function setup() {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } } })
  const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  )
  return { ...renderHook(() => useRunAgain(), { wrapper }), invalidate }
}

const ref = { name: 'broken', namespace: 'default', uid: 'u1' }
const source: Task = {
  metadata: ref,
  spec: { type: 'container', image: 'busybox', command: ['false'] },
  status: { phase: 'Failed' },
}

beforeEach(() => {
  useAuthStore.setState({ token: 'test-token' })
  useUIStore.setState({ namespace: 'default', sidebarCollapsed: false, theme: 'light' })
  vi.clearAllMocks()
})

describe('useRunAgain', () => {
  it('creates a copy, invalidates tasks, and toasts with an Open action', async () => {
    let body: Record<string, unknown> | undefined
    server.use(
      http.get('/api/v1/tasks/broken', () => HttpResponse.json(source)),
      http.post('/api/v1/tasks', async ({ request }) => {
        body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json({ metadata: { name: body.name } }, { status: 201 })
      }),
    )
    const { result, invalidate } = setup()
    await act(async () => { await result.current.runAgainFromRef(ref) })
    expect(body).toMatchObject({ type: 'container', image: 'busybox', annotations: { 'ai.orka.dashboard/run-again-of': 'broken', 'ai.orka.dashboard/run-again-of-uid': 'u1' } })
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['tasks'] })
    const [message, options] = vi.mocked(toast.success).mock.calls[0] as [string, { action: { label: string; onClick: () => void } }]
    expect(message).toMatch(/^Started broken-again-/)
    options.action.onClick()
    expect(navigateMock).toHaveBeenCalledWith({ to: '/tasks/$taskId', params: { taskId: body?.name } })
  })

  it('reports a create error with the standard toast', async () => {
    server.use(
      http.get('/api/v1/tasks/broken', () => HttpResponse.json(source)),
      http.post('/api/v1/tasks', () => HttpResponse.json({ error: { code: 403, message: 'forbidden' } }, { status: 403 })),
    )
    const { result } = setup()
    await act(async () => { await result.current.runAgainFromRef(ref) })
    expect(toast.error).toHaveBeenCalledWith(expect.stringMatching(/^Failed to create task: /))
    expect(toast.success).not.toHaveBeenCalled()
  })

  it('loads the task by name before copying', async () => {
    let body: Record<string, unknown> | undefined
    server.use(
      http.get('/api/v1/tasks/broken', () => HttpResponse.json(source)),
      http.post('/api/v1/tasks', async ({ request }) => {
        body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json({ metadata: { name: body.name } }, { status: 201 })
      }),
    )
    const { result } = setup()
    await act(async () => { await result.current.runAgainFromRef(ref) })
    await waitFor(() => expect(body).toBeDefined())
    expect(body).toMatchObject({ image: 'busybox', command: ['false'] })
  })

  it.each([
    { ...source, metadata: { ...ref, uid: 'replacement' } },
    { ...source, metadata: { ...ref, uid: undefined } },
    { ...source, metadata: { ...ref, namespace: 'other' } },
    { ...source, metadata: { ...ref, deletionTimestamp: '2026-12-14T00:00:00Z' } },
    { ...source, status: { phase: 'Running' } },
  ])('rejects a stale failed task reference without creating a copy (%#)', async (current) => {
    const post = vi.fn()
    server.use(
      http.get('/api/v1/tasks/broken', () => HttpResponse.json(current)),
      http.post('/api/v1/tasks', () => { post(); return HttpResponse.json({}, { status: 201 }) }),
    )
    const { result } = setup()
    await act(async () => { await result.current.runAgainFromRef(ref) })
    expect(post).not.toHaveBeenCalled()
    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('failed task has changed'))
  })

  it('stops when the selected namespace changes during the lookup', async () => {
    const post = vi.fn()
    server.use(
      http.get('/api/v1/tasks/broken', () => {
        useUIStore.setState({ namespace: 'other' })
        return HttpResponse.json(source)
      }),
      http.post('/api/v1/tasks', () => { post(); return HttpResponse.json({}, { status: 201 }) }),
    )
    const { result } = setup()
    await act(async () => { await result.current.runAgainFromRef(ref) })
    expect(post).not.toHaveBeenCalled()
    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('failed task has changed'))
  })

  it('does not create when the task has uncopyable settings', async () => {
    let posted = false
    server.use(
      http.get('/api/v1/tasks/broken', () => HttpResponse.json({ ...source, spec: { ...source.spec, env: [{ name: 'A', value: 'b' }] } })),
      http.post('/api/v1/tasks', () => { posted = true; return HttpResponse.json({}, { status: 201 }) }),
    )
    const { result } = setup()
    await act(async () => { await result.current.runAgainFromRef(ref) })
    expect(posted).toBe(false)
    expect(toast.error).toHaveBeenCalledWith('This task has settings the dashboard cannot copy. Use Fork or recreate it.')
  })

  it('does not create when the task cannot be loaded', async () => {
    let posted = false
    server.use(
      http.get('/api/v1/tasks/gone', () => HttpResponse.json({ error: { code: 404, message: 'not found' } }, { status: 404 })),
      http.post('/api/v1/tasks', () => { posted = true; return HttpResponse.json({}, { status: 201 }) }),
    )
    const { result } = setup()
    await act(async () => { await result.current.runAgainFromRef({ ...ref, name: 'gone' }) })
    expect(posted).toBe(false)
    expect(toast.error).toHaveBeenCalledWith(expect.stringMatching(/^Failed to load task: /))
  })

  it('copies a realistic stored task and leaves server-set fields out', async () => {
    let body: Record<string, unknown> | undefined
    const stored = {
      ...source,
      spec: {
        ...source.spec,
        failedRunsHistoryLimit: 1,
        successfulRunsHistoryLimit: 3,
        startingDeadlineSeconds: 100,
        requestedBy: { subject: 'u', email: 'rob@example.com' },
      },
    }
    server.use(
      http.get('/api/v1/tasks/broken', () => HttpResponse.json(stored)),
      http.post('/api/v1/tasks', async ({ request }) => {
        body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json({ metadata: { name: body.name } }, { status: 201 })
      }),
    )
    const { result } = setup()
    await act(async () => { await result.current.runAgainFromRef(ref) })
    expect(body).toBeDefined()
    for (const key of ['requestedBy', 'failedRunsHistoryLimit', 'successfulRunsHistoryLimit', 'startingDeadlineSeconds']) {
      expect(body).not.toHaveProperty(key)
    }
  })

  it('creates one copy when triggered twice in quick succession', async () => {
    const post = vi.fn()
    server.use(
      http.get('/api/v1/tasks/broken', () => HttpResponse.json(source)),
      http.post('/api/v1/tasks', async ({ request }) => {
        post()
        const body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json({ metadata: { name: body.name } }, { status: 201 })
      }),
    )
    const { result } = setup()
    await act(async () => {
      await Promise.all([result.current.runAgainFromRef(ref), result.current.runAgainFromRef(ref)])
    })
    expect(post).toHaveBeenCalledTimes(1)
  })

  it('creates one copy when two mounted buttons trigger the same task', async () => {
    const post = vi.fn()
    server.use(
      http.get('/api/v1/tasks/broken', () => HttpResponse.json(source)),
      http.post('/api/v1/tasks', async ({ request }) => {
        post()
        const body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json({ metadata: { name: body.name } }, { status: 201 })
      }),
    )
    const first = setup()
    const second = setup()
    await act(async () => {
      await Promise.all([first.result.current.runAgainFromRef(ref), second.result.current.runAgainFromRef(ref)])
    })
    expect(post).toHaveBeenCalledTimes(1)
  })

  it('allows a new run after the previous one finished', async () => {
    const post = vi.fn()
    server.use(
      http.get('/api/v1/tasks/broken', () => HttpResponse.json(source)),
      http.post('/api/v1/tasks', async ({ request }) => {
        post()
        const body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json({ metadata: { name: body.name } }, { status: 201 })
      }),
    )
    const { result } = setup()
    await act(async () => { await result.current.runAgainFromRef(ref) })
    await act(async () => { await result.current.runAgainFromRef(ref) })
    expect(post).toHaveBeenCalledTimes(2)
  })
})
