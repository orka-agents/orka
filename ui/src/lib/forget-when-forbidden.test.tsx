import { describe, expect, it } from 'vitest'
import { http, HttpResponse } from 'msw'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, renderHook, waitFor } from '@testing-library/react'
import { useTaskApprovals, useTaskTrace } from '@/hooks/use-execution-events'
import { usePatchProposals } from '@/hooks/use-security'
import { useTaskArtifacts } from '@/hooks/use-task-artifacts'
import { useTaskResult } from '@/hooks/use-tasks'
import { server } from '@/test/mocks/server'

const task = '/api/v1/tasks/tk'

describe('forgetWhenForbidden', () => {
  it.each([
    { name: 'approvals', path: `${task}/approvals`, body: { approvals: [] }, useData: () => useTaskApprovals('tk') },
    { name: 'trace', path: `${task}/trace`, body: { modelRequests: [] }, useData: () => useTaskTrace('tk') },
    { name: 'result', path: `${task}/result`, body: { result: 'secret' }, useData: () => useTaskResult('tk', true) },
    { name: 'artifacts', path: `${task}/artifacts`, body: { artifacts: [] }, useData: () => useTaskArtifacts('tk') },
    { name: 'patches', path: '/api/v1/security/findings/f1/patches', body: { items: [] }, useData: () => usePatchProposals('f1') },
  ])('does not bring $name back when a request after a denial fails', async ({ path, body, useData }) => {
    let status = 200
    server.use(http.get(path, () => HttpResponse.json(status === 200 ? body : { error: { message: `status ${status}` } }, { status })))
    const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 0 } } })
    const { result } = renderHook(() => {
      const { data, error, refetch } = useData()
      return { data, error, refetch }
    }, { wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider> })
    const respondWith = async (next: number) => {
      status = next
      await act(async () => { await result.current.refetch() })
      await waitFor(() => expect(result.current.error?.message).toBe(next === 200 ? undefined : `status ${next}`))
    }
    await waitFor(() => expect(result.current.data).toBeDefined())

    await respondWith(502)
    expect(result.current.data).toBeDefined()
    await respondWith(403)
    expect(result.current.data).toBeUndefined()
    await respondWith(502)
    expect(result.current.data).toBeUndefined()
    await respondWith(200)
    expect(result.current.data).toBeDefined()
  })
})
