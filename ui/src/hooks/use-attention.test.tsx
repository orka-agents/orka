import { act, renderHook, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider, focusManager } from '@tanstack/react-query'
import { http, HttpResponse } from 'msw'
import type { ReactNode } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { server } from '@/test/mocks/server'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

import { useAuthStore } from '@/stores/auth'
import { useUIStore } from '@/stores/ui'
import { useAttentionAll, usePendingApprovals } from './use-attention'

const emptyPage = {
  namespace: 'default', generatedAt: new Date().toISOString(), total: 0, counts: {}, incomplete: false,
  sources: { approvals: 'included', monitors: 'included' }, metadata: {}, items: [],
}

function wrapper({ children }: { children: ReactNode }) {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  return <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
}

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms))

beforeEach(() => {
  useUIStore.setState({ namespace: 'default', sidebarCollapsed: false, theme: 'light' })
  useAuthStore.setState({ token: 'test-token' })
})

afterEach(() => {
  focusManager.setFocused(undefined)
})

describe('attention polling', () => {
  it.each([
    ['the board', '/api/v1/attention', () => useAttentionAll(20)],
    ['the inbox', '/api/v1/approvals', () => usePendingApprovals(100, 20)],
  ])('%s stops polling while the tab is hidden and asks again when it returns', async (_name, path, hook) => {
    let requests = 0
    server.use(http.get(path, () => {
      requests += 1
      return HttpResponse.json(emptyPage)
    }))
    const { result } = renderHook(hook, { wrapper })
    await waitFor(() => expect(result.current.isSuccess).toBe(true))
    await waitFor(() => expect(requests).toBeGreaterThan(1))

    act(() => focusManager.setFocused(false))
    await sleep(60)
    const hidden = requests
    await sleep(150)
    expect(requests).toBe(hidden)

    act(() => focusManager.setFocused(true))
    await waitFor(() => expect(requests).toBeGreaterThan(hidden))
  })
})
