import { renderHook, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { http, HttpResponse } from 'msw'
import { server } from '@/test/mocks/server'
import { serveTasks, type TaskListRequestLog } from '@/test/mocks/task-list'
import type { Task } from '@/schemas/task'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { useNavCounts } from './use-nav-counts'

function wrapper() {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  )
}

beforeEach(() => {
  useAuthStore.setState({ token: 'test-token' })
  useUIStore.setState({ namespace: 'default' })
})

describe('useNavCounts', () => {
  it('is null for every count before data arrives', () => {
    const { result } = renderHook(() => useNavCounts(), { wrapper: wrapper() })
    expect(result.current).toEqual({ tasks: null, liveTasks: null, approvals: null, agents: null, tools: null, sessions: null })
  })

  it('counts loaded lists and live tasks', async () => {
    server.use(serveTasks([
        { metadata: { name: 'a', namespace: 'default' }, spec: { type: 'agent' }, status: { phase: 'Running' } },
        { metadata: { name: 'b', namespace: 'default' }, spec: { type: 'agent' }, status: { phase: 'Failed' } },
      ] as Task[]))
    const { result } = renderHook(() => useNavCounts(), { wrapper: wrapper() })
    await waitFor(() => expect(result.current.tasks).toEqual({ count: 2, truncated: false }))
    expect(result.current.liveTasks).toBe(1)
    await waitFor(() => expect(result.current.approvals).toEqual({ count: 0, truncated: false }))
  })

  it('stays null for a list that errors and flags a truncated list', async () => {
    server.use(
      http.get('/api/v1/agents', () => HttpResponse.json({ error: 'boom' }, { status: 500 })),
      http.get('/api/v1/tools', () => HttpResponse.json({ items: [{}], metadata: { continue: 'n' } })),
    )
    const { result } = renderHook(() => useNavCounts(), { wrapper: wrapper() })
    await waitFor(() => expect(result.current.tools).toEqual({ count: 1, truncated: true }))
    expect(result.current.agents).toBeNull()
  })

  it('counts every task from one small request', async () => {
    const requests: TaskListRequestLog = []
    const tasks = Array.from({ length: 1200 }, (_, i) => ({ metadata: { name: `t-${i}`, namespace: 'default' }, spec: { type: 'agent' }, status: { phase: i < 340 ? 'Running' : 'Succeeded' } }))
    server.use(serveTasks(tasks as Task[], requests))
    const { result } = renderHook(() => useNavCounts(), { wrapper: wrapper() })
    await waitFor(() => expect(result.current.tasks).toEqual({ count: 1200, truncated: false }))
    expect(result.current.liveTasks).toBe(340)
    expect(requests.map((params) => Object.fromEntries(params))).toEqual([{ namespace: 'default', view: 'counts' }])
  })
})
