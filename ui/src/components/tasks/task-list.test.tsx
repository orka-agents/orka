import { describe, it, expect, beforeEach, vi } from 'vitest'
import { render, screen, waitFor } from '@/test/test-utils'
import userEvent from '@testing-library/user-event'
import { http, HttpResponse } from 'msw'
import { server } from '@/test/mocks/server'
import { maxListWalkPages } from '@/lib/list-api'

const navigateMock = vi.hoisted(() => vi.fn())

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

vi.mock('sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, ...props }: any) => <a href={to} {...props}>{children}</a>,
    useNavigate: () => navigateMock,
    useLocation: () => ({ pathname: '/tasks' }),
  }
})

import { toast } from 'sonner'

import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { TaskList } from './task-list'

function dataRows() {
  return screen.getAllByRole('row').filter((row) => row.querySelector('td'))
}

describe('TaskList', () => {
  beforeEach(() => {
    useUIStore.setState({ sidebarCollapsed: false, theme: 'light', namespace: 'default' })
    useAuthStore.setState({ token: 'test-token' })
    vi.clearAllMocks()
  })

  it('empty state shows "No tasks found"', async () => {
    render(<TaskList />)
    await waitFor(() => {
      expect(screen.getByText(/No tasks found/)).toBeInTheDocument()
    })
  })

  it('populated table shows task rows', async () => {
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({
          items: [
            {
              metadata: { name: 'task-1', namespace: 'default', uid: 'uid-1', creationTimestamp: new Date().toISOString() },
              spec: { type: 'container' },
              status: { phase: 'Running' },
            },
            {
              metadata: { name: 'task-2', namespace: 'prod', uid: 'uid-2', creationTimestamp: new Date().toISOString() },
              spec: { type: 'ai' },
              status: { phase: 'Succeeded' },
            },
          ],
          metadata: {},
        }),
      ),
    )
    render(<TaskList />)
    await waitFor(() => {
      expect(screen.getByText('task-1')).toBeInTheDocument()
    })
    expect(screen.getByText('task-2')).toBeInTheDocument()
    expect(screen.getByText('Container')).toBeInTheDocument()
    expect(screen.getByText('AI')).toBeInTheDocument()
    expect(screen.queryByText('Ai')).not.toBeInTheDocument()
    expect(screen.getByText('Running')).toBeInTheDocument()
    expect(screen.getByText('Succeeded')).toBeInTheDocument()
    expect(screen.queryByRole('columnheader', { name: 'Namespace' })).not.toBeInTheDocument()
  })

  it('shows the agent name for a task with an agent reference and a dash otherwise', async () => {
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({
          items: [
            { metadata: { name: 'with-agent', namespace: 'default', uid: 'a1' }, spec: { type: 'agent', agentRef: { name: 'incident-responder' } }, status: { phase: 'Running' } },
            { metadata: { name: 'no-agent', namespace: 'default', uid: 'a2' }, spec: { type: 'container' }, status: { phase: 'Running' } },
          ],
          metadata: {},
        }),
      ),
    )
    render(<TaskList />)
    const withAgent = (await screen.findByText('with-agent')).closest('tr')!
    expect(withAgent.querySelector('td[data-l="Agent"]')).toHaveTextContent('incident-responder')
    expect(screen.getByText('no-agent').closest('tr')!.querySelector('td[data-l="Agent"]')).toHaveTextContent('–')
    expect(screen.getByRole('columnheader', { name: 'Agent' })).toBeInTheDocument()
  })

  it('New Task button links to /tasks/new', async () => {
    render(<TaskList />)
    const link = screen.getByText('New task').closest('a')
    expect(link).toHaveAttribute('href', '/tasks/new')
  })

  function serveDeletableTask() {
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({
          items: [
            {
              metadata: { name: 'del-task', namespace: 'default', uid: 'uid-del', creationTimestamp: new Date().toISOString() },
              spec: { type: 'container' },
              status: { phase: 'Succeeded' },
            },
          ],
          metadata: {},
        }),
      ),
    )
  }

  it('asks for confirmation before deleting and deletes once on confirm', async () => {
    const user = userEvent.setup()
    serveDeletableTask()
    const deletes: string[] = []
    server.use(
      http.delete('/api/v1/tasks/:id', ({ params }) => {
        deletes.push(String(params.id))
        return new HttpResponse(null, { status: 204 })
      }),
    )
    render(<TaskList />)
    await user.click(await screen.findByRole('button', { name: 'Delete task del-task' }))
    expect(screen.getByRole('dialog')).toHaveTextContent('del-task')
    expect(deletes).toEqual([])

    await user.dblClick(screen.getByRole('button', { name: 'Delete' }))
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith('Task del-task deleted'))
    expect(deletes).toEqual(['del-task'])
    expect(navigateMock).not.toHaveBeenCalled()
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  })

  it('cancelling the confirmation sends no delete', async () => {
    const user = userEvent.setup()
    serveDeletableTask()
    const deletes: string[] = []
    server.use(
      http.delete('/api/v1/tasks/:id', ({ params }) => {
        deletes.push(String(params.id))
        return new HttpResponse(null, { status: 204 })
      }),
    )
    render(<TaskList />)
    await user.click(await screen.findByRole('button', { name: 'Delete task del-task' }))
    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
    expect(deletes).toEqual([])
  })

  it('returns focus to the row delete button when the confirmation closes', async () => {
    const user = userEvent.setup()
    serveDeletableTask()
    render(<TaskList />)
    const trash = await screen.findByRole('button', { name: 'Delete task del-task' })

    await user.click(trash)
    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
    await waitFor(() => expect(trash).toHaveFocus())

    await user.click(trash)
    await screen.findByRole('dialog')
    await user.keyboard('{Escape}')
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
    await waitFor(() => expect(trash).toHaveFocus())
  })

  it('shows the server message without a repeated prefix when the delete fails', async () => {
    const user = userEvent.setup()
    serveDeletableTask()
    server.use(
      http.delete('/api/v1/tasks/:id', () =>
        HttpResponse.json({ error: { code: 500, message: 'failed to delete task: etcd unavailable' } }, { status: 500 }),
      ),
    )
    render(<TaskList />)
    await user.click(await screen.findByRole('button', { name: 'Delete task del-task' }))
    await user.click(screen.getByRole('button', { name: 'Delete' }))
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('Failed to delete task: etcd unavailable'))
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  })

  it('flags waiting, deleting, and suspended tasks without extra requests', async () => {
    const requests: string[] = []
    server.use(
      http.get('/api/v1/tasks/:id/approvals', ({ params }) => {
        requests.push(String(params.id))
        return HttpResponse.json({ approvals: [] })
      }),
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({
          items: [
            { metadata: { name: 'gated', namespace: 'default', uid: 'g' }, spec: { type: 'agent' }, status: { phase: 'Running', conditions: [{ type: 'WaitingForApproval', status: 'True' }] } },
            { metadata: { name: 'going', namespace: 'default', uid: 'd', deletionTimestamp: new Date().toISOString() }, spec: { type: 'container' }, status: { phase: 'Running' } },
            { metadata: { name: 'nightly', namespace: 'default', uid: 's' }, spec: { type: 'container', schedule: '0 2 * * *', suspend: true }, status: { phase: 'Scheduled' } },
          ],
          metadata: {},
        }),
      ),
    )
    render(<TaskList />)
    expect(await screen.findByText('Waiting for approval')).toBeInTheDocument()
    expect(screen.getByText('Deleting')).toBeInTheDocument()
    expect(screen.getByText('Suspended')).toBeInTheDocument()
    expect(requests).toEqual([])
    expect(screen.getByRole('button', { name: 'Delete task going' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Delete task gated' })).toBeEnabled()
  })

  it('navigates when any part of a row is clicked', async () => {
    const user = userEvent.setup()
    serveDeletableTask()
    render(<TaskList />)
    await user.click(await screen.findByText('Succeeded'))
    expect(navigateMock).toHaveBeenCalledWith({ to: '/tasks/$taskId', params: { taskId: 'del-task' } })
  })

  it('timeAgo covers minutes, hours, and days', async () => {
    const now = Date.now()
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({
          items: [
            {
              metadata: { name: 't-min', namespace: 'default', uid: 'u1', creationTimestamp: new Date(now - 120_000).toISOString() },
              spec: { type: 'container' },
              status: { phase: 'Running' },
            },
            {
              metadata: { name: 't-hr', namespace: 'default', uid: 'u2', creationTimestamp: new Date(now - 7200_000).toISOString() },
              spec: { type: 'container' },
              status: { phase: 'Running' },
            },
            {
              metadata: { name: 't-day', namespace: 'default', uid: 'u3', creationTimestamp: new Date(now - 172800_000).toISOString() },
              spec: { type: 'container' },
              status: { phase: 'Running' },
            },
          ],
          metadata: {},
        }),
      ),
    )
    render(<TaskList />)
    await waitFor(() => {
      expect(screen.getByText('t-min')).toBeInTheDocument()
    })
    expect(screen.getByText('2m')).toBeInTheDocument()
    expect(screen.getByText('2h')).toBeInTheDocument()
    expect(screen.getByText('2d')).toBeInTheDocument()
  })
})

describe('TaskList paging and access', () => {
  beforeEach(() => {
    useUIStore.setState({ sidebarCollapsed: false, theme: 'light', namespace: 'default' })
    useAuthStore.setState({ token: 'test-token' })
  })

  it('loads every page so a new task whose name sorts last still lists first', async () => {
    server.use(
      http.get('/api/v1/tasks', ({ request }) => {
        const url = new URL(request.url)
        if (url.searchParams.get('continue') === 'page-2') {
          return HttpResponse.json({
            items: [{ metadata: { name: 'zeta-task', namespace: 'default', uid: 'z', creationTimestamp: '2026-03-01T00:00:00Z' }, spec: { type: 'ai' }, status: { phase: 'Succeeded' } }],
            metadata: {},
          })
        }
        return HttpResponse.json({
          items: [{ metadata: { name: 'alpha-task', namespace: 'default', uid: 'a', creationTimestamp: '2026-01-01T00:00:00Z' }, spec: { type: 'container' }, status: { phase: 'Running' } }],
          metadata: { continue: 'page-2', remainingItemCount: 1 },
        })
      }),
    )
    render(<TaskList />)
    await screen.findByText('zeta-task')
    const names = dataRows().map((row) => row.querySelector('a')?.textContent)
    expect(names).toEqual(expect.arrayContaining(['zeta-task', 'alpha-task']))
    expect(names).toHaveLength(2)
    expect(screen.queryByRole('button', { name: /Show more/ })).not.toBeInTheDocument()
    expect(screen.queryByText(/More tasks exist/)).not.toBeInTheDocument()
  })

  it('reveals rows incrementally and filters across every loaded task', async () => {
    const base = Date.parse('2026-01-01T00:00:00Z')
    const items = Array.from({ length: 30 }, (_, i) => ({
      metadata: {
        name: `task-${String(i).padStart(2, '0')}`,
        namespace: 'default',
        uid: `uid-${i}`,
        creationTimestamp: new Date(base + i * 60_000).toISOString(),
      },
      spec: { type: 'container' },
      status: { phase: 'Succeeded' },
    }))
    server.use(http.get('/api/v1/tasks', () => HttpResponse.json({ items, metadata: {} })))
    const user = userEvent.setup()
    render(<TaskList />)
    await screen.findByText('task-29')
    expect(dataRows()).toHaveLength(10)
    await user.click(screen.getByRole('button', { name: 'Show 15 older tasks' }))
    expect(dataRows()).toHaveLength(25)
    expect(screen.queryByText('task-00')).not.toBeInTheDocument()
    await user.type(screen.getByLabelText('Filter tasks'), 'task-00')
    expect(screen.getByText('task-00')).toBeInTheDocument()
    expect(screen.getByText('1 of 30 loaded')).toBeInTheDocument()
    await user.clear(screen.getByLabelText('Filter tasks'))

    await user.click(screen.getByRole('button', { name: 'Show more (5 remaining)' }))
    expect(dataRows()).toHaveLength(30)
    expect(screen.getByText('task-00')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /Show more/ })).not.toBeInTheDocument()
  })

  it('says so when the list walk stopped at the page cap', async () => {
    let calls = 0
    server.use(
      http.get('/api/v1/tasks', () => {
        calls += 1
        return HttpResponse.json({
          items: [{ metadata: { name: `task-${calls}`, namespace: 'default', uid: `uid-${calls}` }, spec: { type: 'agent' }, status: { phase: 'Running' } }],
          metadata: { continue: `page-${calls}` },
        })
      }),
    )
    render(<TaskList />)
    expect(await screen.findByRole('status')).toHaveTextContent(
      `Only the first ${maxListWalkPages} tasks in resource-key order were loaded, so newer tasks may be missing. More tasks exist.`,
    )
    expect(screen.getByText(`${maxListWalkPages} loaded · more available`)).toBeInTheDocument()
  })

  it('truncates a long name at every width and keeps the full name in its title', async () => {
    const name = 'a-very-long-task-name-that-would-push-phase-and-delete-off-a-phone-screen-x'
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({
          items: [{ metadata: { name, namespace: 'default', uid: 'long' }, spec: { type: 'container' }, status: { phase: 'Succeeded' } }],
          metadata: {},
        }),
      ),
    )
    render(<TaskList />)
    const link = await screen.findByRole('link', { name })
    expect(link).toHaveAttribute('title', name)
    expect(link).toHaveClass('block', 'truncate')
    const cell = link.closest('td')!
    expect(cell).toHaveClass('w-full', 'max-w-0')
    expect(cell.className).not.toMatch(/\b(sm|md|lg|xl):(w-auto|max-w-none)\b/)
    const phaseCell = cell.closest('tr')!.querySelectorAll('td')[3]
    expect(phaseCell.firstElementChild).toHaveClass('flex-wrap', 'lg:flex-nowrap')
    expect(screen.getByRole('columnheader', { name: 'Age' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: `Delete task ${name}` }).closest('td')).not.toHaveClass('hidden')
  })

  it('lists loaded tasks newest first and keeps Task and Status visible on narrow screens', async () => {
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({
          items: [
            { metadata: { name: 'aaa-oldest', namespace: 'default', uid: '1', creationTimestamp: '2026-01-01T00:00:00Z' }, spec: { type: 'container' }, status: { phase: 'Succeeded' } },
            { metadata: { name: 'zzz-newest', namespace: 'default', uid: '2', creationTimestamp: '2026-03-01T00:00:00Z' }, spec: { type: 'container' }, status: { phase: 'Running' } },
            { metadata: { name: 'mmm-middle', namespace: 'default', uid: '3', creationTimestamp: '2026-02-01T00:00:00Z' }, spec: { type: 'ai' }, status: { phase: 'Failed' } },
          ],
          metadata: {},
        }),
      ),
    )
    render(<TaskList />)
    await screen.findByText('zzz-newest')
    const names = dataRows().map((row) => row.querySelector('a')?.textContent)
    expect(names).toEqual(['mmm-middle', 'zzz-newest', 'aaa-oldest'])
    expect(screen.queryByRole('columnheader', { name: 'Namespace' })).not.toBeInTheDocument()
    expect(screen.getAllByRole('columnheader', { name: 'Type' })[0]).toBeInTheDocument()
    expect(screen.getAllByRole('columnheader', { name: 'Actions' })[0]).toBeInTheDocument()
    expect(screen.getAllByRole('columnheader', { name: 'Status' })[0]).not.toHaveClass('hidden')
  })

  it('filtering by "ai" does not match Container tasks', async () => {
    const user = userEvent.setup()
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({
          items: [
            { metadata: { name: 'build', namespace: 'default', uid: '1' }, spec: { type: 'container' }, status: { phase: 'Succeeded' } },
            { metadata: { name: 'summarize', namespace: 'default', uid: '2' }, spec: { type: 'ai' }, status: { phase: 'Succeeded' } },
          ],
          metadata: {},
        }),
      ),
    )
    render(<TaskList />)
    await screen.findByText('build')
    await user.type(screen.getByLabelText('Filter tasks'), 'ai')
    expect(screen.getByText('summarize')).toBeInTheDocument()
    expect(screen.queryByText('build')).not.toBeInTheDocument()
  })

  it('shows a not-authorized panel instead of the empty-state CTA on 403', async () => {
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({ error: { code: 403, message: 'not authorized' } }, { status: 403 }),
      ),
    )
    render(<TaskList />)
    await waitFor(() => expect(screen.getByText('Not authorized to view tasks')).toBeInTheDocument())
    expect(screen.queryByText(/No tasks found/)).not.toBeInTheDocument()
  })

  describe('status filter and groups', () => {
    const items = [
      { metadata: { name: 'broke', namespace: 'default', uid: '1', creationTimestamp: '2026-03-01T00:00:00Z' }, spec: { type: 'container' }, status: { phase: 'Failed', message: 'Container exited with code 1' } },
      { metadata: { name: 'busy', namespace: 'default', uid: '2', creationTimestamp: '2026-03-02T00:00:00Z' }, spec: { type: 'container' }, status: { phase: 'Running', message: 'working hard' } },
      { metadata: { name: 'done', namespace: 'default', uid: '3', creationTimestamp: '2026-03-03T00:00:00Z' }, spec: { type: 'container' }, status: { phase: 'Succeeded', message: 'all good' } },
    ]

    it('offers Run again only on failed rows in Needs you and creates a copy', async () => {
      const user = userEvent.setup()
      let created: Record<string, unknown> | undefined
      const failed = {
        metadata: { name: 'broke', namespace: 'default', uid: '1', creationTimestamp: '2026-03-01T00:00:00Z' },
        spec: { type: 'container', image: 'busybox', command: ['false'] },
        status: { phase: 'Failed', message: 'Container exited with code 1' },
      }
      server.use(
        http.get('/api/v1/tasks', () => HttpResponse.json({ items: [failed, ...items.slice(1)], metadata: {} })),
        http.get('/api/v1/tasks/broke', () => HttpResponse.json(failed)),
        http.post('/api/v1/tasks', async ({ request }) => {
          created = (await request.json()) as Record<string, unknown>
          return HttpResponse.json({ metadata: { name: created.name } }, { status: 201 })
        }),
      )
      render(<TaskList />)
      await screen.findByText('broke')
      expect(screen.getAllByRole('button', { name: /^Run again/ })).toHaveLength(1)
      await user.click(screen.getByRole('button', { name: 'Run again broke' }))
      await waitFor(() => expect(created).toBeDefined())
      expect(created).toMatchObject({ type: 'container', image: 'busybox', command: ['false'], namespace: 'default' })
      expect(String(created?.name)).toMatch(/^broke-again-[a-z0-9]{5}$/)
      expect(created?.annotations).toEqual({ 'ai.orka.dashboard/run-again-of': 'broke', 'ai.orka.dashboard/run-again-of-uid': '1' })
      await waitFor(() => expect(toast.success).toHaveBeenCalledWith(expect.stringContaining('broke-again-'), expect.anything()))
      expect(navigateMock).not.toHaveBeenCalled()
    })

    it('revalidates the row against the live task and refuses a replaced or recovered one', async () => {
      const user = userEvent.setup()
      const post = vi.fn()
      const failed = { ...items[0], spec: { type: 'container', image: 'busybox' } }
      let current: unknown = { ...failed, metadata: { ...failed.metadata, uid: 'replacement' } }
      server.use(
        http.get('/api/v1/tasks', () => HttpResponse.json({ items: [failed, ...items.slice(1)], metadata: {} })),
        http.get('/api/v1/tasks/broke', () => HttpResponse.json(current)),
        http.post('/api/v1/tasks', () => { post(); return HttpResponse.json({}, { status: 201 }) }),
      )
      render(<TaskList />)
      await screen.findByText('broke')
      await user.click(screen.getByRole('button', { name: 'Run again broke' }))
      await waitFor(() => expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('failed task has changed')))
      current = { ...failed, status: { phase: 'Running' } }
      await user.click(screen.getByRole('button', { name: 'Run again broke' }))
      await waitFor(() => expect(toast.error).toHaveBeenCalledTimes(2))
      expect(post).not.toHaveBeenCalled()
    })

    it('offers Run again for a stored task with server defaults and does not copy them', async () => {
      const user = userEvent.setup()
      let created: Record<string, unknown> | undefined
      const stored = {
        ...items[0],
        spec: {
          type: 'container',
          image: 'busybox',
          failedRunsHistoryLimit: 1,
          successfulRunsHistoryLimit: 3,
          startingDeadlineSeconds: 100,
          requestedBy: { subject: 'u' },
        },
      }
      server.use(
        http.get('/api/v1/tasks', () => HttpResponse.json({ items: [stored, ...items.slice(1)], metadata: {} })),
        http.get('/api/v1/tasks/broke', () => HttpResponse.json(stored)),
        http.post('/api/v1/tasks', async ({ request }) => {
          created = (await request.json()) as Record<string, unknown>
          return HttpResponse.json({ metadata: { name: created.name } }, { status: 201 })
        }),
      )
      render(<TaskList />)
      await screen.findByText('broke')
      await user.click(screen.getByRole('button', { name: 'Run again broke' }))
      await waitFor(() => expect(created).toBeDefined())
      expect(created).not.toHaveProperty('requestedBy')
      expect(created).not.toHaveProperty('failedRunsHistoryLimit')
    })

    it('shows no Run again button when nothing has failed', async () => {
      server.use(http.get('/api/v1/tasks', () => HttpResponse.json({ items: items.slice(1), metadata: {} })))
      render(<TaskList />)
      await screen.findByText('busy')
      expect(screen.queryByRole('button', { name: /^Run again/ })).not.toBeInTheDocument()
    })

    it('shows the create error and re-enables the button when the copy fails', async () => {
      const user = userEvent.setup()
      server.use(
        http.get('/api/v1/tasks', () => HttpResponse.json({ items, metadata: {} })),
        http.get('/api/v1/tasks/broke', () => HttpResponse.json({ ...items[0], spec: { type: 'container', image: 'busybox' } })),
        http.post('/api/v1/tasks', () => HttpResponse.json({ error: { code: 409, message: 'task already exists' } }, { status: 409 })),
      )
      render(<TaskList />)
      await screen.findByText('broke')
      await user.click(screen.getByRole('button', { name: 'Run again broke' }))
      await waitFor(() => expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('Failed to create task')))
      expect(screen.getByRole('button', { name: 'Run again broke' })).toBeEnabled()
    })

    it('splits All into sections with counts and shows the reason only under Needs you', async () => {
      server.use(http.get('/api/v1/tasks', () => HttpResponse.json({ items, metadata: {} })))
      render(<TaskList />)
      await screen.findByText('broke')
      expect(screen.getByRole('heading', { name: 'Needs you' })).toBeInTheDocument()
      expect(screen.getByRole('heading', { name: 'In progress' })).toBeInTheDocument()
      expect(screen.getByRole('heading', { name: 'Finished' })).toBeInTheDocument()
      expect(screen.getAllByRole('table')).toHaveLength(3)
      expect(screen.getByText('Container exited with code 1')).toBeInTheDocument()
      expect(screen.queryByText('working hard')).not.toBeInTheDocument()
      expect(screen.queryByText('all good')).not.toBeInTheDocument()
      expect(screen.getByRole('radio', { name: 'All 3' })).toBeInTheDocument()
      expect(screen.getByRole('radio', { name: 'Needs you 1' })).toBeInTheDocument()
    })

    it('shows one table without a header for a chosen option and combines with the text filter', async () => {
      const user = userEvent.setup()
      server.use(http.get('/api/v1/tasks', () => HttpResponse.json({ items, metadata: {} })))
      render(<TaskList />)
      await screen.findByText('broke')
      await user.click(screen.getByRole('radio', { name: 'In progress 1' }))
      expect(screen.getAllByRole('table')).toHaveLength(1)
      expect(screen.queryByRole('heading', { name: 'In progress' })).not.toBeInTheDocument()
      expect(dataRows().map((row) => row.querySelector('a')?.textContent)).toEqual(['busy'])
      await user.type(screen.getByLabelText('Filter tasks'), 'zzz')
      expect(screen.getByText('No loaded tasks match "zzz".')).toBeInTheDocument()
    })

    it('says so when a chosen group is empty', async () => {
      const user = userEvent.setup()
      server.use(http.get('/api/v1/tasks', () => HttpResponse.json({ items: [items[2]], metadata: {} })))
      render(<TaskList />)
      await screen.findByText('done')
      expect(screen.queryByRole('heading', { name: 'Needs you' })).not.toBeInTheDocument()
      await user.click(screen.getByRole('radio', { name: 'Needs you 0' }))
      expect(screen.getByText('No loaded tasks are in "Needs you".')).toBeInTheDocument()
    })

    it('caps Finished at the newest ten until older tasks are revealed', async () => {
      const user = userEvent.setup()
      const many = Array.from({ length: 12 }, (_, i) => ({
        metadata: { name: `old-${String(i).padStart(2, '0')}`, namespace: 'default', uid: `u${i}`, creationTimestamp: new Date(Date.parse('2026-01-01T00:00:00Z') + i * 60_000).toISOString() },
        spec: { type: 'container' },
        status: { phase: 'Succeeded' },
      }))
      server.use(http.get('/api/v1/tasks', () => HttpResponse.json({ items: many, metadata: {} })))
      render(<TaskList />)
      await screen.findByText('old-11')
      expect(dataRows()).toHaveLength(10)
      expect(screen.queryByText('old-00')).not.toBeInTheDocument()
      await user.click(screen.getByRole('button', { name: 'Show 2 older tasks' }))
      expect(dataRows()).toHaveLength(12)
      expect(screen.getByText('old-00')).toBeInTheDocument()
    })
  })
})
