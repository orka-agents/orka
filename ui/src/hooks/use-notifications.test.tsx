import { renderHook, act, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { http, HttpResponse } from 'msw'
import type { ReactNode } from 'react'
import { server } from '@/test/mocks/server'
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import type { AttentionItem } from '@/schemas/attention'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

const toast = vi.hoisted(() => vi.fn())
vi.mock('sonner', () => ({ toast }))

const navigate = vi.hoisted(() => vi.fn())
vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return { ...actual, useNavigate: () => navigate }
})

import { useNotificationsStore } from '@/stores/notifications'
import { useAuthStore } from '@/stores/auth'
import { useUIStore } from '@/stores/ui'
import { notificationDetail, notificationTitle, sortNewestFirst, useNotificationAlerts, useNotifications } from './use-notifications'

function item(id: string, over: Partial<AttentionItem> = {}): AttentionItem {
  return {
    id,
    kind: 'approval',
    rank: 1,
    since: '2026-12-10T10:00:00Z',
    summary: `summary ${id}`,
    task: { namespace: 'default', name: `task-${id}`, uid: id },
    ...over,
  }
}

describe('notification text', () => {
  it('builds titles from the task name and kind', () => {
    expect(notificationTitle(item('a'))).toBe('task-a is waiting for your approval')
    expect(notificationTitle(item('b', { kind: 'failed' }))).toBe('task-b failed')
    expect(notificationTitle(item('c', { kind: 'podWaiting', task: undefined }))).toBe('summary c')
  })

  it('uses reason before summary for the detail line and hides a duplicate', () => {
    expect(notificationDetail(item('a', { reason: 'because' }))).toBe('because')
    expect(notificationDetail(item('a'))).toBe('summary a')
    expect(notificationDetail(item('c', { kind: 'podWaiting', task: undefined }))).toBeUndefined()
  })

  it('sorts newest first', () => {
    const sorted = sortNewestFirst([item('old', { since: '2026-12-09T00:00:00Z' }), item('new')])
    expect(sorted.map((i) => i.id)).toEqual(['new', 'old'])
  })
})

describe('useNotificationAlerts', () => {
  beforeEach(() => {
    toast.mockClear()
    navigate.mockClear()
    document.title = 'Orka'
    useNotificationsStore.setState({ readIds: {}, inTab: true, desktop: false })
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('skips the first load, toasts a new approval once and ignores failures', () => {
    const first = [item('a')]
    const { rerender } = renderHook(({ items }) => useNotificationAlerts(items, true, items.length), {
      initialProps: { items: first },
    })
    expect(toast).not.toHaveBeenCalled()

    const next = [item('a'), item('b'), item('f', { kind: 'failed' })]
    rerender({ items: next })
    expect(toast).toHaveBeenCalledTimes(1)
    expect(toast.mock.calls[0][0]).toBe('task-b is waiting for your approval')

    rerender({ items: [...next] })
    expect(toast).toHaveBeenCalledTimes(1)

    toast.mock.calls[0][1].action.onClick()
    expect(navigate).toHaveBeenCalledWith({ to: '/tasks/$taskId', params: { taskId: 'task-b' }, search: { tab: 'approvals' } })
  })

  it('does not toast when the in-tab switch is off', () => {
    useNotificationsStore.setState({ inTab: false })
    const { rerender } = renderHook(({ items }) => useNotificationAlerts(items, true, items.length), {
      initialProps: { items: [item('a')] },
    })
    rerender({ items: [item('a'), item('b')] })
    expect(toast).not.toHaveBeenCalled()
    expect(document.title).toBe('Orka')
  })

  it('prefixes the title with the unread count and restores it', () => {
    const { rerender, unmount } = renderHook(({ n }) => useNotificationAlerts([], true, n), { initialProps: { n: 2 } })
    expect(document.title).toBe('(2) Orka')
    rerender({ n: 3 })
    expect(document.title).toBe('(3) Orka')
    rerender({ n: 0 })
    expect(document.title).toBe('Orka')
    rerender({ n: 1 })
    unmount()
    expect(document.title).toBe('Orka')
  })

  it('keeps the prefix when another hook rewrites the title', async () => {
    renderHook(() => useNotificationAlerts([], true, 2))
    await act(async () => {
      document.title = 'Tasks · Orka'
      await Promise.resolve()
    })
    expect(document.title).toBe('(2) Tasks · Orka')
  })

  it('fires a browser notification for a new approval only when granted and hidden', () => {
    const ctor = vi.fn(function (this: { onclick: unknown; close: () => void }) {
      this.close = vi.fn()
    })
    vi.stubGlobal('Notification', Object.assign(ctor, { permission: 'granted' }))
    const hidden = vi.spyOn(document, 'hidden', 'get')
    useNotificationsStore.setState({ desktop: true })
    const { rerender } = renderHook(({ items }) => useNotificationAlerts(items, true, 0), {
      initialProps: { items: [item('a')] },
    })
    hidden.mockReturnValue(false)
    rerender({ items: [item('a'), item('b')] })
    expect(ctor).not.toHaveBeenCalled()
    hidden.mockReturnValue(true)
    const request = item('c', { approval: { id: 'ap-c', source: 'brokered', canApprove: true, canDecline: true } })
    rerender({ items: [item('a'), item('b'), request] })
    expect(ctor).toHaveBeenCalledTimes(1)
    expect(ctor.mock.calls[0][0]).toBe('task-c is waiting for your approval')
    const focus = vi.spyOn(window, 'focus').mockImplementation(() => {})
    toast.mock.calls[1][1].action.onClick()
    const notice = ctor.mock.instances[0] as unknown as { onclick: () => void }
    notice.onclick()
    expect(navigate).toHaveBeenCalledTimes(2)
    expect(navigate).toHaveBeenNthCalledWith(1, { to: '/approvals', search: { review: 'c' } })
    expect(navigate).toHaveBeenNthCalledWith(2, { to: '/approvals', search: { review: 'c' } })
    focus.mockRestore()
    hidden.mockRestore()
  })
})

describe('useNotifications read marks', () => {
  function wrapper({ children }: { children: ReactNode }) {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
    return <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  }

  function respond(items: AttentionItem[], total = items.length, extra: Record<string, unknown> = {}) {
    server.use(http.get('/api/v1/attention', () => HttpResponse.json({
      namespace: 'default',
      generatedAt: '2026-12-10T10:00:00Z',
      items,
      total,
      counts: {},
      incomplete: false,
      sources: { approvals: 'included', monitors: 'included' },
      metadata: {},
      ...extra,
    })))
  }

  beforeEach(() => {
    useAuthStore.setState({ token: 'test-token' })
    useUIStore.setState({ namespace: 'default' })
    useNotificationsStore.setState({ readIds: {}, inTab: true, desktop: false })
  })

  it('prunes marks for items that are gone once the page is complete', async () => {
    useNotificationsStore.setState({ readIds: { default: ['a', 'gone'] } })
    respond([item('a'), item('b')])
    const { result } = renderHook(() => useNotifications(), { wrapper })
    await waitFor(() => expect(result.current.loaded).toBe(true))
    await waitFor(() => expect(useNotificationsStore.getState().readIds).toEqual({ default: ['a'] }))
    expect(result.current.unreadCount).toBe(1)
  })

  it('keeps marks for items beyond the loaded page', async () => {
    useNotificationsStore.setState({ readIds: { default: ['a', 'beyond-page'] } })
    respond([item('a'), item('b')], 5)
    const { result } = renderHook(() => useNotifications(), { wrapper })
    await waitFor(() => expect(result.current.loaded).toBe(true))
    expect(useNotificationsStore.getState().readIds).toEqual({ default: ['a', 'beyond-page'] })
  })

  it('keeps marks when the page has a continuation or is incomplete', async () => {
    useNotificationsStore.setState({ readIds: { default: ['a', 'other'] } })
    respond([item('a')], 1, { metadata: { continue: 'next' } })
    const { result, unmount } = renderHook(() => useNotifications(), { wrapper })
    await waitFor(() => expect(result.current.loaded).toBe(true))
    expect(useNotificationsStore.getState().readIds).toEqual({ default: ['a', 'other'] })
    unmount()
    respond([item('a')], 1, { incomplete: true })
    const second = renderHook(() => useNotifications(), { wrapper })
    await waitFor(() => expect(second.result.current.loaded).toBe(true))
    expect(useNotificationsStore.getState().readIds).toEqual({ default: ['a', 'other'] })
  })

  it('keeps marks for another namespace when the current one is pruned', async () => {
    useNotificationsStore.setState({ readIds: { default: ['a'], 'team-b': ['x'] } })
    respond([item('a')])
    const { result } = renderHook(() => useNotifications(), { wrapper })
    await waitFor(() => expect(result.current.loaded).toBe(true))
    expect(useNotificationsStore.getState().readIds).toEqual({ default: ['a'], 'team-b': ['x'] })
  })

  it('reads and writes marks for the selected namespace only', async () => {
    useNotificationsStore.setState({ readIds: { default: ['a'] } })
    useUIStore.setState({ namespace: 'team-b' })
    respond([item('a'), item('b')])
    const { result } = renderHook(() => useNotifications(), { wrapper })
    await waitFor(() => expect(result.current.loaded).toBe(true))
    expect(result.current.isRead('a')).toBe(false)
    expect(result.current.unreadCount).toBe(2)
    act(() => result.current.markRead('a'))
    expect(useNotificationsStore.getState().readIds).toEqual({ default: ['a'], 'team-b': ['a'] })
    act(() => result.current.markAllRead())
    expect(useNotificationsStore.getState().readIds['team-b']).toEqual(['a', 'b'])
  })
})
