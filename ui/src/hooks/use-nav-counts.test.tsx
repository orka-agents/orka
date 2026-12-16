import { renderHook, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { http, HttpResponse } from 'msw'
import { server } from '@/test/mocks/server'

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
    server.use(http.get('/api/v1/tasks', () => HttpResponse.json({
      items: [
        { metadata: { name: 'a', namespace: 'default' }, spec: { type: 'agent' }, status: { phase: 'Running' } },
        { metadata: { name: 'b', namespace: 'default' }, spec: { type: 'agent' }, status: { phase: 'Failed' } },
      ],
      metadata: {},
    })))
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

  it('reads only the first page of tasks and flags a truncated count', async () => {
    const requests: string[] = []
    server.use(http.get('/api/v1/tasks', ({ request }) => {
      requests.push(new URL(request.url).search)
      return HttpResponse.json({
        items: [
          { metadata: { name: 'a', namespace: 'default' }, spec: { type: 'agent' }, status: { phase: 'Running' } },
          { metadata: { name: 'b', namespace: 'default' }, spec: { type: 'agent' }, status: { phase: 'Succeeded' } },
        ],
        metadata: { continue: 'page-2' },
      })
    }))
    const { result } = renderHook(() => useNavCounts(), { wrapper: wrapper() })
    await waitFor(() => expect(result.current.tasks).toEqual({ count: 2, truncated: true }))
    expect(result.current.liveTasks).toBe(1)
    expect(requests).toHaveLength(1)
    expect(requests[0]).toContain('limit=100')
    expect(requests[0]).not.toContain('continue')
  })
})
