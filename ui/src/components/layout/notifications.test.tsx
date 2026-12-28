import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest'
import { http, HttpResponse } from 'msw'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import userEvent from '@testing-library/user-event'
import { render, screen, waitFor, within } from '@/test/test-utils'
import { server } from '@/test/mocks/server'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

vi.mock('sonner', () => ({ toast: vi.fn() }))

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, params, search, ...props }: any) => (
      <a href={`${to}|${params?.taskId ?? ''}|${search?.tab ?? search?.review ?? ''}`} {...props}>{children}</a>
    ),
    useNavigate: () => vi.fn(),
  }
})

import { useAuthStore } from '@/stores/auth'
import { useUIStore } from '@/stores/ui'
import { useNotificationsStore } from '@/stores/notifications'
import { NotificationsBell } from './notifications'

function attention(items: unknown[]) {
  return { namespace: 'default', generatedAt: '2026-12-10T10:00:00Z', items, total: items.length, counts: {}, incomplete: false, sources: { approvals: 'included', monitors: 'included' }, metadata: {} }
}

const approval = { id: 'ap1', approval: { id: 'r1' }, kind: 'approval', rank: 1, since: '2026-12-10T10:00:00Z', summary: 'Roll back checkout', task: { namespace: 'default', name: 'incident-1', uid: 'u1' } }
const failed = { id: 'f1', kind: 'failed', rank: 2, since: '2026-12-10T08:00:00Z', summary: 'Ran past the timeout', task: { namespace: 'default', name: 'deps-bump', uid: 'u2' } }

function renderWithClient() {
  const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 1 } } })
  render(<QueryClientProvider client={client}><NotificationsBell /></QueryClientProvider>)
  return client
}

describe('NotificationsBell', () => {
  beforeAll(() => {
    if (!HTMLElement.prototype.hasPointerCapture) HTMLElement.prototype.hasPointerCapture = () => false
    if (!HTMLElement.prototype.scrollIntoView) HTMLElement.prototype.scrollIntoView = () => {}
  })

  beforeEach(() => {
    document.title = 'Orka'
    useAuthStore.setState({ token: 'test-token' })
    useUIStore.setState({ namespace: 'default' })
    useNotificationsStore.setState({ readIds: {}, inTab: true, desktop: false })
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('shows the unread count, lists items newest first, and marks one read on open', async () => {
    server.use(http.get('/api/v1/attention', () => HttpResponse.json(attention([failed, approval]))))
    const user = userEvent.setup()
    render(<NotificationsBell />)
    const bell = await screen.findByRole('button', { name: 'Notifications, 2 new' })
    await waitFor(() => expect(document.title).toBe('(2) Orka'))
    await user.click(bell)

    const dialog = await screen.findByRole('dialog', { name: 'Notifications' })
    expect(within(dialog).getByText('2 new')).toBeInTheDocument()
    const rows = within(dialog).getAllByRole('listitem')
    expect(rows[0]).toHaveTextContent('incident-1 is waiting for your approval')
    expect(rows[1]).toHaveTextContent('deps-bump failed')
    expect(within(rows[0]).getByRole('link', { name: 'Review incident-1' })).toHaveAttribute('href', '/approvals||ap1')

    await user.click(within(rows[1]).getByRole('link', { name: /deps-bump failed/ }))
    expect(useNotificationsStore.getState().readIds).toEqual({ default: ['f1'] })
    await waitFor(() => expect(screen.getByRole('button', { name: 'Notifications, 1 new' })).toBeInTheDocument())
  })

  it('marks everything read and shows the empty state when there is nothing', async () => {
    server.use(http.get('/api/v1/attention', () => HttpResponse.json(attention([approval]))))
    const user = userEvent.setup()
    render(<NotificationsBell />)
    await user.click(await screen.findByRole('button', { name: 'Notifications, 1 new' }))
    await user.click(await screen.findByRole('button', { name: 'Mark all read' }))
    expect(useNotificationsStore.getState().readIds).toEqual({ default: ['ap1'] })
    expect(screen.getByRole('button', { name: 'Notifications', hidden: true })).toBeInTheDocument()
    expect(document.title).toBe('Orka')
  })

  it('shows Nothing new when the list is empty', async () => {
    server.use(http.get('/api/v1/attention', () => HttpResponse.json(attention([]))))
    const user = userEvent.setup()
    render(<NotificationsBell />)
    await user.click(await screen.findByRole('button', { name: 'Notifications' }))
    expect(await screen.findByText('Nothing new.')).toBeInTheDocument()
  })

  it('says it is loading until the list arrives', async () => {
    let release: () => void = () => {}
    const gate = new Promise<void>((resolve) => { release = resolve })
    server.use(http.get('/api/v1/attention', async () => {
      await gate
      return HttpResponse.json(attention([]))
    }))
    const user = userEvent.setup()
    render(<NotificationsBell />)
    await user.click(await screen.findByRole('button', { name: 'Notifications' }))
    expect(await screen.findByText('Loading notifications…')).toBeInTheDocument()
    expect(screen.queryByText('Nothing new.')).not.toBeInTheDocument()
    release()
    expect(await screen.findByText('Nothing new.')).toBeInTheDocument()
  })

  it.each([
    { status: 500, message: 'storage is down', text: 'Could not load notifications (storage is down).' },
    { status: 403, message: 'forbidden', text: 'Your token cannot list tasks in this namespace.' },
  ])('reports a failed load with HTTP $status', async ({ status, message, text }) => {
    server.use(http.get('/api/v1/attention', () => HttpResponse.json({ error: { code: status, message } }, { status })))
    const user = userEvent.setup()
    renderWithClient()
    await user.click(await screen.findByRole('button', { name: 'Notifications' }))
    expect(await screen.findByRole('alert')).toHaveTextContent(text)
    expect(screen.queryByText('Nothing new.')).not.toBeInTheDocument()
  })

  it('keeps the last list and says so when a refresh fails', async () => {
    let failing = false
    server.use(http.get('/api/v1/attention', () => failing
      ? HttpResponse.json({ error: { code: 500, message: 'storage is down' } }, { status: 500 })
      : HttpResponse.json(attention([approval]))))
    const user = userEvent.setup()
    const client = renderWithClient()
    await user.click(await screen.findByRole('button', { name: 'Notifications, 1 new' }))
    failing = true
    await client.refetchQueries({ queryKey: ['attention'] })
    expect(await screen.findByRole('status')).toHaveTextContent('Could not load notifications (storage is down). Showing the last loaded list.')
    expect(screen.getByRole('listitem')).toHaveTextContent('incident-1 is waiting for your approval')
  })

  it('says when some approvals could not be checked', async () => {
    server.use(http.get('/api/v1/attention', () => HttpResponse.json({ ...attention([]), sources: { approvals: 'partial', monitors: 'included' } })))
    const user = userEvent.setup()
    render(<NotificationsBell />)
    await user.click(await screen.findByRole('button', { name: 'Notifications' }))
    expect(await screen.findByText('Nothing else needs you right now, but some approvals could not be checked.')).toBeInTheDocument()
    expect(screen.getByRole('status')).toHaveTextContent(/your token cannot read the approvals of every Task/)
    expect(screen.queryByText('Nothing new.')).not.toBeInTheDocument()
  })

  it.each([
    { name: 'an empty list', items: [] },
    { name: 'a list with items', items: [approval] },
  ])('says when $name may be incomplete', async ({ items }) => {
    server.use(http.get('/api/v1/attention', () => HttpResponse.json({ ...attention(items), incomplete: true, incompleteReasons: ['taskScanLimit'] })))
    const user = userEvent.setup()
    render(<NotificationsBell />)
    await user.click(await screen.findByRole('button', { name: /^Notifications/ }))
    expect(await screen.findByRole('status')).toHaveTextContent('This list may be incomplete: only the first Tasks in the namespace were scanned.')
    expect(screen.queryByText('Nothing new.')).not.toBeInTheDocument()
  })

  it('reverts the desktop switch with an explanation when permission is denied', async () => {
    server.use(http.get('/api/v1/attention', () => HttpResponse.json(attention([]))))
    vi.stubGlobal('Notification', Object.assign(vi.fn(), { permission: 'default', requestPermission: vi.fn().mockResolvedValue('denied') }))
    const user = userEvent.setup()
    render(<NotificationsBell />)
    await user.click(await screen.findByRole('button', { name: 'Notifications' }))
    const desktop = await screen.findByRole('switch', { name: /Desktop notifications/ })
    expect(screen.getByRole('switch', { name: /In this tab/ })).toHaveAttribute('aria-checked', 'true')
    await user.click(desktop)
    expect(await screen.findByRole('status')).toHaveTextContent(/blocked/)
    expect(desktop).toHaveAttribute('aria-checked', 'false')
    expect(useNotificationsStore.getState().desktop).toBe(false)
  })

  it('turns desktop notifications on when permission is granted', async () => {
    server.use(http.get('/api/v1/attention', () => HttpResponse.json(attention([]))))
    vi.stubGlobal('Notification', Object.assign(vi.fn(), { permission: 'default', requestPermission: vi.fn().mockResolvedValue('granted') }))
    const user = userEvent.setup()
    render(<NotificationsBell />)
    await user.click(await screen.findByRole('button', { name: 'Notifications' }))
    await user.click(await screen.findByRole('switch', { name: /Desktop notifications/ }))
    await waitFor(() => expect(useNotificationsStore.getState().desktop).toBe(true))
  })

  it('explains when the browser has no Notification API', async () => {
    server.use(http.get('/api/v1/attention', () => HttpResponse.json(attention([]))))
    vi.stubGlobal('Notification', undefined)
    const user = userEvent.setup()
    render(<NotificationsBell />)
    await user.click(await screen.findByRole('button', { name: 'Notifications' }))
    await user.click(await screen.findByRole('switch', { name: /Desktop notifications/ }))
    expect(await screen.findByRole('status')).toHaveTextContent(/does not support/)
  })
})
