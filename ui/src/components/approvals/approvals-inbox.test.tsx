import { describe, it, expect, beforeEach, vi } from 'vitest'
import { act, render, screen, waitFor, within } from '@/test/test-utils'
import userEvent from '@testing-library/user-event'
import { http, HttpResponse } from 'msw'
import { render as rawRender } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { server } from '@/test/mocks/server'
import type { AttentionItem, AttentionResponse } from '@/schemas/attention'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, params, search, ...props }: any) => (
      <a href={String(to).replace('$taskId', params?.taskId ?? '')} data-search={search ? JSON.stringify(search) : undefined} {...props}>
        {children}
      </a>
    ),
    useNavigate: () => vi.fn(),
    useLocation: () => ({ pathname: '/approvals' }),
  }
})

import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { ApprovalsInbox } from './approvals-inbox'

function approvalItem(name: string, canApprove: boolean | null, canDecline: boolean | null, extra: Partial<AttentionItem> = {}): AttentionItem {
  return {
    id: `approval:uid-${name}:ap-${name}`,
    kind: 'approval',
    rank: 1,
    since: new Date(Date.now() - 60_000).toISOString(),
    deadline: new Date(Date.now() + 10 * 60_000).toISOString(),
    summary: `Approval requested for tool-${name}`,
    task: { namespace: 'default', name, uid: `uid-${name}`, phase: 'Running' },
    approval: { id: `ap-${name}`, source: 'brokered', targetTool: `tool-${name}`, severity: 'warning', canApprove, canDecline },
    ...extra,
  }
}

function respond(items: AttentionItem[], extra: Partial<AttentionResponse> = {}) {
  server.use(
    http.get('/api/v1/approvals', ({ request }) => {
      const url = new URL(request.url)
      expect(url.searchParams.get('status')).toBe('pending')
      expect(url.searchParams.get('namespace')).toBe('default')
      return HttpResponse.json({
        namespace: 'default', generatedAt: new Date().toISOString(), items, total: items.length,
        counts: { approval: items.length }, incomplete: false,
        sources: { approvals: 'included', monitors: 'notRequested' }, metadata: {}, ...extra,
      })
    }),
  )
}

describe('ApprovalsInbox', () => {
  beforeEach(() => {
    useUIStore.setState({ sidebarCollapsed: false, theme: 'light', namespace: 'default' })
    useAuthStore.setState({ token: 'test-token' })
    server.use(http.get('/api/v1/tasks/:id/approvals', ({ params }) => HttpResponse.json({
      namespace: 'default', taskName: params.id, taskUID: `uid-${params.id}`,
      approvals: [{ id: `ap-${params.id}`, status: 'pending' }],
    })))
    server.use(http.get('/api/v1/tasks/:id', ({ params }) => HttpResponse.json({
      metadata: { name: params.id, namespace: 'default', uid: `uid-${params.id}` },
      spec: { type: 'ai', agentRef: { name: 'reviewer' } },
      status: { phase: 'Running' },
    })))
  })

  it('shows decision controls only as the capability hints allow', async () => {
    respond([
      approvalItem('both', true, true),
      approvalItem('decline-only', false, true),
      approvalItem('unknown', null, null),
    ])
    render(<ApprovalsInbox />)
    const list = await screen.findByRole('list', { name: 'Pending approvals' })
    const rows = within(list).getAllByRole('listitem')
    expect(rows).toHaveLength(3)

    const user = userEvent.setup()
    const review = screen.getByRole('link', { name: 'Review and approve' })
    expect(review).toHaveAttribute('href', '/tasks/both')
    expect(review).toHaveAttribute('data-search', JSON.stringify({ tab: 'approvals', approvalId: 'ap-both', taskUid: 'uid-both' }))
    expect(screen.getByRole('button', { name: 'Decline' })).toBeInTheDocument()

    await user.click(within(rows[1]).getByRole('button'))
    expect(screen.queryByRole('link', { name: 'Review and approve' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Decline' })).toBeInTheDocument()

    await user.click(within(rows[2]).getByRole('button'))
    expect(screen.queryByRole('button', { name: 'Decline' })).not.toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Open Task' })).toHaveAttribute('href', '/tasks/unknown')
  })

  it('preselects an exact request, displays its context and supports keyboard review', async () => {
    const target = approvalItem('second', true, true)
    respond([approvalItem('first', true, false), target])
    server.use(http.get('/api/v1/tasks/second/approvals', () => HttpResponse.json({
      namespace: 'default', taskName: 'second', approvals: [
        { id: 'other', action: 'Unrelated request', status: 'pending' },
        { id: 'ap-second', action: 'Publish the report', status: 'pending', riskSummary: 'Visible to the team.', targetArgsPreview: { channel: 'releases' } },
      ],
    })))
    render(<ApprovalsInbox review={target.id} />)
    const user = userEvent.setup()
    expect(await screen.findByRole('heading', { name: 'Publish the report' })).toBeVisible()
    expect(screen.getByText('Visible to the team.')).toBeVisible()
    await user.click(screen.getByText('Proposed inputs'))
    expect(screen.getByText(/"channel": "releases"/)).toBeVisible()
    expect(screen.getByRole('region', { name: 'Proposed inputs' })).toHaveAttribute('tabindex', '0')
    expect(screen.getByRole('link', { name: 'Review and approve' })).toHaveAttribute('href', '/tasks/second')
    const queue = within(screen.getByRole('list', { name: 'Pending approvals' }))
    const selected = queue.getByRole('button', { pressed: true })
    selected.focus()
    await user.keyboard('{ArrowUp}')
    expect(queue.getByRole('button', { pressed: true })).toHaveFocus()
    expect(screen.getByRole('link', { name: 'Review and approve' })).toHaveAttribute('href', '/tasks/first')
    expect(screen.queryByText('Proposed inputs')).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Next approval' }))
    expect(screen.getByRole('link', { name: 'Review and approve' })).toHaveAttribute('href', '/tasks/second')
  })

  it('never switches a missing targeted request to an unrelated decision', async () => {
    respond([approvalItem('first', true, true)])
    const { unmount } = render(<ApprovalsInbox review="missing" />)
    expect(await screen.findByText('Request unavailable')).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Decline' })).not.toBeInTheDocument()
    expect(screen.queryByRole('link', { name: 'Review and approve' })).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: /tool-first/ }))
    expect(screen.getByRole('link', { name: 'Review and approve' })).toHaveAttribute('href', '/tasks/first')
    unmount()
    respond([])
    render(<ApprovalsInbox review="missing" />)
    expect(await screen.findByText('Request unavailable')).toBeVisible()
  })

  it('removes decision controls when the targeted request drops out of the queue', async () => {
    const target = approvalItem('target', true, true)
    const other = approvalItem('first', true, true)
    respond([other, target])
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
    rawRender(<QueryClientProvider client={client}><ApprovalsInbox review={target.id} /></QueryClientProvider>)
    expect(await screen.findByRole('link', { name: 'Review and approve' })).toHaveAttribute('href', '/tasks/target')
    respond([other])
    await act(async () => { await client.refetchQueries({ queryKey: ['approvals'] }) })
    expect(await screen.findByText('Request unavailable')).toBeVisible()
    expect(screen.queryByRole('link', { name: 'Review and approve' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Decline' })).not.toBeInTheDocument()
  })

  it('shows the single request deadline and hides paging controls', async () => {
    respond([approvalItem('only', true, true)])
    render(<ApprovalsInbox />)
    expect(await screen.findByText('Decision window')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Next approval' })).not.toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'only' })).toHaveAttribute('href', '/tasks/only')
  })

  it('does not offer a decision on a replacement task with the same name', async () => {
    const target = approvalItem('reused', true, true)
    respond([target])
    server.use(http.get('/api/v1/tasks/reused', () => HttpResponse.json({
      metadata: { name: 'reused', namespace: 'default', uid: 'newer-task' },
      spec: { type: 'ai' },
      status: { phase: 'Running' },
    })))
    render(<ApprovalsInbox review={target.id} />)
    expect(await screen.findByText('Request unavailable')).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: 'Review and approve' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Decline' })).not.toBeInTheDocument()
  })

  it.each([
    { taskUID: 'uid-new', approvals: [{ id: 'ap-old', status: 'pending' }] },
    { taskUID: 'uid-old', approvals: [{ id: 'other', status: 'pending' }] },
  ])('hides stale actions when the approval list no longer contains the exact request ($taskUID)', async (response) => {
    respond([approvalItem('old', true, true)])
    server.use(http.get('/api/v1/tasks/old/approvals', () => HttpResponse.json({
      namespace: 'default', taskName: 'old', ...response,
    })))
    render(<ApprovalsInbox />)
    expect(await screen.findByText('Request unavailable')).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Decline' })).not.toBeInTheDocument()
    expect(screen.queryByRole('link', { name: 'Review and approve' })).not.toBeInTheDocument()
  })

  it('declines through the per-Task decision route fenced to the Task UID', async () => {
    let posted: { url: URL; body: unknown } | undefined
    respond([approvalItem('task-a', true, true)])
    server.use(
      http.post('/api/v1/tasks/:id/approvals/:approvalID/decision', async ({ request }) => {
        posted = { url: new URL(request.url), body: await request.json() }
        return HttpResponse.json({ id: 'ap-task-a', status: 'declined', createdAt: new Date().toISOString(), action: 'x' })
      }),
    )
    render(<ApprovalsInbox />)
    await userEvent.click(await screen.findByRole('button', { name: 'Decline' }))
    await screen.findByText('Declined')
    expect(posted?.url.pathname).toBe('/api/v1/tasks/task-a/approvals/ap-task-a/decision')
    expect(posted?.url.searchParams.get('uid')).toBe('uid-task-a')
    expect(posted?.url.searchParams.get('namespace')).toBe('default')
    expect(posted?.body).toEqual({ decision: 'decline' })
  })

  it.each([409, 410])('treats %i as already decided', async (status) => {
    respond([approvalItem('task-b', false, true)])
    server.use(
      http.post('/api/v1/tasks/:id/approvals/:approvalID/decision', () =>
        HttpResponse.json({ error: { code: status, message: 'approval is already approved' } }, { status }),
      ),
    )
    render(<ApprovalsInbox />)
    await userEvent.click(await screen.findByRole('button', { name: 'Decline' }))
    expect(await screen.findByText('Already decided')).toBeInTheDocument()
  })

  it('shows parked sign-offs and never shows free text it was not given', async () => {
    respond([approvalItem('parked', true, true, {
      summary: 'Agent sign-off requested',
      approval: { id: 'ap-parked', source: 'parked', action: 'Agent sign-off (parked turn)', severity: 'info', canApprove: true, canDecline: true },
      task: { namespace: 'default', name: 'parked', uid: 'uid-parked', phase: 'Succeeded' },
    })])
    render(<ApprovalsInbox />)
    expect(await screen.findByText('Agent sign-off requested')).toBeInTheDocument()
    expect(screen.getByText('Parked sign-off')).toBeInTheDocument()
  })

  it('warns when the ranking is incomplete and handles empty, forbidden and unavailable states', async () => {
    respond([approvalItem('a', true, true)], { incomplete: true, incompleteReasons: ['approvalCandidateLimit'], total: 3 })
    const { unmount } = render(<ApprovalsInbox />)
    expect(await screen.findByText(/may be incomplete/)).toBeInTheDocument()
    expect(screen.getByText('Showing 1 of 3 pending approvals.')).toBeInTheDocument()
    unmount()

    respond([])
    const empty = render(<ApprovalsInbox />)
    expect(await screen.findByText('No pending approvals')).toBeInTheDocument()
    empty.unmount()

    respond([], { sources: { approvals: 'partial', monitors: 'notRequested' } })
    const partial = render(<ApprovalsInbox />)
    expect(await screen.findByText('No pending approvals you can read')).toBeInTheDocument()
    expect(screen.queryByText('No pending approvals')).not.toBeInTheDocument()
    expect(screen.getByText(/^Some approvals could not be checked/)).toHaveAttribute('role', 'status')
    partial.unmount()

    server.use(http.get('/api/v1/approvals', () => HttpResponse.json({ error: { code: 403, message: 'not authorized' } }, { status: 403 })))
    const forbidden = render(<ApprovalsInbox />)
    expect(await screen.findByText('Not authorized to view approvals')).toBeInTheDocument()
    forbidden.unmount()

    server.use(http.get('/api/v1/approvals', () => HttpResponse.json({ error: { code: 501, message: 'off' } }, { status: 501 })))
    render(<ApprovalsInbox />)
    await waitFor(() => expect(screen.getByText('Approvals are unavailable')).toBeInTheDocument())
  })

  it('loads later pages through the continue token', async () => {
    const seen: Array<string | null> = []
    server.use(
      http.get('/api/v1/approvals', ({ request }) => {
        const token = new URL(request.url).searchParams.get('continue')
        seen.push(token)
        const items = token === 'page-2' ? [approvalItem('second', false, true)] : [approvalItem('first', false, true)]
        return HttpResponse.json({
          namespace: 'default', generatedAt: new Date().toISOString(), items, total: 2, counts: { approval: 2 }, incomplete: false,
          sources: { approvals: 'included', monitors: 'notRequested' }, metadata: token === 'page-2' ? {} : { continue: 'page-2' },
        })
      }),
    )
    render(<ApprovalsInbox review={approvalItem('second', false, true).id} />)
    expect(await screen.findByText('Approval requested for tool-first')).toBeInTheDocument()
    expect(screen.getByText('Request unavailable')).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Decline' })).not.toBeInTheDocument()
    expect(screen.getByText('Showing 1 of 2 pending approvals.')).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }))
    expect(await screen.findByRole('heading', { name: 'Approval requested for tool-second' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Open Task' })).toHaveAttribute('href', '/tasks/second')
    expect(seen).toContain('page-2')
    expect(screen.queryByRole('button', { name: 'Load more' })).not.toBeInTheDocument()
    expect(screen.queryByText(/Showing 1 of 2/)).not.toBeInTheDocument()
  })

  it.each([
    [403, 'Not authorized to view approvals'],
    [501, 'Approvals are unavailable'],
  ])('a %i after a successful load replaces the cached rows and decision controls', async (status, headline) => {
    respond([approvalItem('cached', true, true)])
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
    rawRender(<QueryClientProvider client={client}><ApprovalsInbox /></QueryClientProvider>)
    expect(await screen.findByRole('button', { name: 'Decline' })).toBeInTheDocument()

    server.use(http.get('/api/v1/approvals', () => HttpResponse.json({ error: { code: status, message: 'gone' } }, { status })))
    await act(async () => { await client.refetchQueries({ queryKey: ['approvals'] }) })

    expect(await screen.findByText(headline)).toBeInTheDocument()
    expect(screen.queryByRole('list', { name: 'Pending approvals' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Decline' })).not.toBeInTheDocument()
    expect(screen.queryByRole('link', { name: 'Review and approve' })).not.toBeInTheDocument()
  })

  it('keeps the last loaded rows with a stale note when a refresh fails transiently', async () => {
    respond([approvalItem('cached', true, true)])
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, retryDelay: 0, gcTime: 0 } } })
    rawRender(<QueryClientProvider client={client}><ApprovalsInbox /></QueryClientProvider>)
    expect(await screen.findByRole('button', { name: 'Decline' })).toBeInTheDocument()

    server.use(http.get('/api/v1/approvals', () => HttpResponse.json({ error: { code: 500, message: 'store timeout' } }, { status: 500 })))
    await act(async () => { await client.refetchQueries({ queryKey: ['approvals'] }) })

    expect(await screen.findByText(/Couldn't refresh approvals \(store timeout\)/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Decline' })).toBeInTheDocument()
  })
})
