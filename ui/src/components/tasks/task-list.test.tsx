import { describe, it, expect, beforeEach, vi } from 'vitest'
import { render, screen, waitFor } from '@/test/test-utils'
import userEvent from '@testing-library/user-event'
import { http, HttpResponse } from 'msw'
import { server } from '@/test/mocks/server'
import { serveTasks, type TaskListRequestLog } from '@/test/mocks/task-list'
import { taskGroup } from '@/lib/task-groups'
import type { Task } from '@/schemas/task'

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
import { TaskList, taskListPageSize } from './task-list'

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
      serveTasks([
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
          ] as Task[]),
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
      serveTasks([
            { metadata: { name: 'with-agent', namespace: 'default', uid: 'a1' }, spec: { type: 'agent', agentRef: { name: 'incident-responder' } }, status: { phase: 'Running' } },
            { metadata: { name: 'no-agent', namespace: 'default', uid: 'a2' }, spec: { type: 'container' }, status: { phase: 'Running' } },
          ] as Task[]),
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
      serveTasks([
            {
              metadata: { name: 'del-task', namespace: 'default', uid: 'uid-del', creationTimestamp: new Date().toISOString() },
              spec: { type: 'container' },
              status: { phase: 'Succeeded' },
            },
          ] as Task[]),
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
      serveTasks([
            { metadata: { name: 'gated', namespace: 'default', uid: 'g' }, spec: { type: 'agent' }, status: { phase: 'Running', conditions: [{ type: 'WaitingForApproval', status: 'True' }] } },
            { metadata: { name: 'going', namespace: 'default', uid: 'd', deletionTimestamp: new Date().toISOString() }, spec: { type: 'container' }, status: { phase: 'Running' } },
            { metadata: { name: 'nightly', namespace: 'default', uid: 's' }, spec: { type: 'container', schedule: '0 2 * * *', suspend: true }, status: { phase: 'Scheduled' } },
          ] as Task[]),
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
      serveTasks([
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
          ] as Task[]),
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

  const base = Date.parse('2026-01-01T00:00:00Z')
  function numbered(count: number, phase: string, prefix = 'task'): Task[] {
    return Array.from({ length: count }, (_, i) => ({
      metadata: { name: `${prefix}-${String(i).padStart(3, '0')}`, namespace: 'default', uid: `${prefix}-${i}`, creationTimestamp: new Date(base + i * 60_000).toISOString() },
      spec: { type: 'container', agentRef: { name: i === 0 ? 'night-coder' : 'builder' } },
      status: { phase },
    })) as Task[]
  }

  it('loads one full page of every task, newest first, without group previews', async () => {
    const requests: TaskListRequestLog = []
    server.use(serveTasks([...numbered(1500, 'Succeeded'), ...numbered(40, 'Running', 'run'), ...numbered(30, 'Failed', 'bad').map((task) => ({ ...task, status: { ...task.status, completionTime: new Date().toISOString() } }))], requests))
    render(<TaskList />)
    await screen.findByText('task-1499')
    expect(screen.getByRole('radio', { name: 'All 1,570' })).toBeInTheDocument()
    expect(screen.getByRole('radio', { name: 'Needs you 30' })).toBeInTheDocument()
    expect(screen.getByText('1,570 tasks')).toBeInTheDocument()
    expect(dataRows()).toHaveLength(taskListPageSize)
    expect(requests.map((params) => `${params.get('group')}:${params.get('view')}:${params.get('sort')}:${params.get('limit')}`).sort()).toEqual([
      'null:counts:null:null', `null:full:newest:${taskListPageSize}`,
    ])
    expect(screen.queryByRole('button', { name: /^See all/ })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Older' })).toBeEnabled()
  })

  it('pages through All and starts again when the search or filter changes', async () => {
    const user = userEvent.setup()
    const requests: TaskListRequestLog = []
    server.use(serveTasks(numbered(120, 'Succeeded'), requests))
    render(<TaskList />)
    await screen.findByText('task-070')
    expect(dataRows()).toHaveLength(taskListPageSize)
    await user.click(screen.getByRole('button', { name: 'Older' }))
    await screen.findByText('task-069')
    expect(screen.getByText('Page 2')).toBeInTheDocument()
    expect(screen.queryByText('task-070')).not.toBeInTheDocument()
    await waitFor(() => expect(screen.getByRole('button', { name: 'Older' })).toBeEnabled())
    await user.click(screen.getByRole('button', { name: 'Older' }))
    await screen.findByText('task-000')
    expect(dataRows()).toHaveLength(20)
    expect(screen.getByRole('button', { name: 'Older' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: 'Newer' }))
    await screen.findByText('task-069')

    await user.click(screen.getByRole('radio', { name: 'Finished 120' }))
    await screen.findByText('task-119')
    expect(screen.getByText('Page 1')).toBeInTheDocument()

    await user.click(screen.getByRole('radio', { name: 'All 120' }))
    await waitFor(() => expect(screen.getByRole('button', { name: 'Older' })).toBeEnabled())
    await user.click(screen.getByRole('button', { name: 'Older' }))
    await screen.findByText('Page 2')
    await user.type(screen.getByLabelText('Filter tasks'), 'task-11')
    await screen.findByText('10 of 120 tasks')
    await screen.findByText('task-119')
    expect(screen.queryByRole('navigation', { name: 'Task pages' })).not.toBeInTheDocument()
    expect(requests[requests.length - 1].get('continue')).toBeNull()
  })

  it('searches every task by name and agent, not just the loaded ones', async () => {
    const user = userEvent.setup()
    server.use(serveTasks(numbered(300, 'Succeeded')))
    render(<TaskList />)
    await screen.findByText('task-299')
    await user.type(screen.getByLabelText('Filter tasks'), 'night-coder')
    expect(await screen.findByText('task-000')).toBeInTheDocument()
    await waitFor(() => expect(dataRows()).toHaveLength(1))
    expect(await screen.findByText('1 of 300 tasks')).toBeInTheDocument()
  })

  it('truncates a long name at every width and keeps the full name in its title', async () => {
    const name = 'a-very-long-task-name-that-would-push-phase-and-delete-off-a-phone-screen-x'
    server.use(
      serveTasks([{ metadata: { name, namespace: 'default', uid: 'long' }, spec: { type: 'container' }, status: { phase: 'Succeeded' } }] as Task[]),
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
      serveTasks([
            { metadata: { name: 'aaa-oldest', namespace: 'default', uid: '1', creationTimestamp: '2026-01-01T00:00:00Z' }, spec: { type: 'container' }, status: { phase: 'Succeeded' } },
            { metadata: { name: 'zzz-newest', namespace: 'default', uid: '2', creationTimestamp: '2026-03-01T00:00:00Z' }, spec: { type: 'container' }, status: { phase: 'Running' } },
            { metadata: { name: 'mmm-middle', namespace: 'default', uid: '3', creationTimestamp: '2026-02-01T00:00:00Z' }, spec: { type: 'ai' }, status: { phase: 'Failed' } },
          ] as Task[]),
    )
    render(<TaskList />)
    await screen.findByText('zzz-newest')
    const names = dataRows().map((row) => row.querySelector('a')?.textContent)
    expect(names).toEqual(['zzz-newest', 'mmm-middle', 'aaa-oldest'])
    expect(screen.queryByRole('columnheader', { name: 'Namespace' })).not.toBeInTheDocument()
    expect(screen.getAllByRole('columnheader', { name: 'Type' })[0]).toBeInTheDocument()
    expect(screen.getAllByRole('columnheader', { name: 'Actions' })[0]).toBeInTheDocument()
    expect(screen.getAllByRole('columnheader', { name: 'Status' })[0]).not.toHaveClass('hidden')
  })

  it('filtering by "ai" does not match Container tasks', async () => {
    const user = userEvent.setup()
    server.use(
      serveTasks([
            { metadata: { name: 'build', namespace: 'default', uid: '1' }, spec: { type: 'container' }, status: { phase: 'Succeeded' } },
            { metadata: { name: 'summarize', namespace: 'default', uid: '2' }, spec: { type: 'ai' }, status: { phase: 'Succeeded' } },
          ] as Task[]),
    )
    render(<TaskList />)
    await screen.findByText('build')
    await user.type(screen.getByLabelText('Filter tasks'), 'ai')
    await waitFor(() => expect(screen.queryByText('build')).not.toBeInTheDocument())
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

  describe('status filter', () => {
    const items = [
      { metadata: { name: 'broke', namespace: 'default', uid: '1', creationTimestamp: '2026-03-01T00:00:00Z' }, spec: { type: 'container' }, status: { phase: 'Failed', message: 'Container exited with code 1', completionTime: new Date().toISOString() } },
      { metadata: { name: 'busy', namespace: 'default', uid: '2', creationTimestamp: '2026-03-02T00:00:00Z' }, spec: { type: 'container' }, status: { phase: 'Running', message: 'working hard' } },
      { metadata: { name: 'done', namespace: 'default', uid: '3', creationTimestamp: '2026-03-03T00:00:00Z' }, spec: { type: 'container' }, status: { phase: 'Succeeded', message: 'all good' } },
    ]

    it('offers Run again only on failed rows and creates a copy', async () => {
      const user = userEvent.setup()
      let created: Record<string, unknown> | undefined
      const failed = {
        metadata: { name: 'broke', namespace: 'default', uid: '1', creationTimestamp: '2026-03-01T00:00:00Z' },
        spec: { type: 'container', image: 'busybox', command: ['false'] },
        status: { phase: 'Failed', message: 'Container exited with code 1' },
      }
      server.use(
        serveTasks([failed, ...items.slice(1)] as Task[]),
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
        serveTasks([failed, ...items.slice(1)] as Task[]),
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
        serveTasks([stored, ...items.slice(1)] as Task[]),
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
      server.use(serveTasks(items.slice(1) as Task[]))
      render(<TaskList />)
      await screen.findByText('busy')
      expect(screen.queryByRole('button', { name: /^Run again/ })).not.toBeInTheDocument()
    })

    it('shows the create error and re-enables the button when the copy fails', async () => {
      const user = userEvent.setup()
      server.use(
        serveTasks(items as Task[]),
        http.get('/api/v1/tasks/broke', () => HttpResponse.json({ ...items[0], spec: { type: 'container', image: 'busybox' } })),
        http.post('/api/v1/tasks', () => HttpResponse.json({ error: { code: 409, message: 'task already exists' } }, { status: 409 })),
      )
      render(<TaskList />)
      await screen.findByText('broke')
      await user.click(screen.getByRole('button', { name: 'Run again broke' }))
      await waitFor(() => expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('Failed to create task')))
      expect(screen.getByRole('button', { name: 'Run again broke' })).toBeEnabled()
    })

    it('lists All in one table by creation time, with each row as under its own filter', async () => {
      const user = userEvent.setup()
      server.use(serveTasks([
        { ...items[0], spec: { type: 'container', image: 'busybox' } },
        { ...items[1], metadata: { ...items[1].metadata, creationTimestamp: '2026-03-03T00:00:00Z' } },
        { ...items[2], metadata: { ...items[2].metadata, creationTimestamp: '2026-03-02T00:00:00Z' } },
      ] as Task[]))
      render(<TaskList />)
      await screen.findByText('broke')
      expect(screen.getAllByRole('table')).toHaveLength(1)
      expect(screen.queryByRole('heading', { name: 'Needs you' })).not.toBeInTheDocument()
      expect(dataRows().map((row) => row.querySelector('a')?.textContent)).toEqual(['busy', 'done', 'broke'])
      const [, done, broke] = dataRows()
      expect(broke).toHaveTextContent('Container exited with code 1')
      expect(broke).toContainElement(screen.getByRole('button', { name: 'Run again broke' }))
      expect(done).not.toHaveTextContent('all good')
      expect(screen.getAllByRole('button', { name: /^Run again/ })).toHaveLength(1)
      expect(screen.queryByText('working hard')).not.toBeInTheDocument()

      const allRow = broke.textContent
      await user.click(screen.getByRole('radio', { name: 'Needs you 1' }))
      await waitFor(() => expect(dataRows()).toHaveLength(1))
      expect(dataRows()[0].textContent).toBe(allRow)
    })

    it('shows the reason on every Needs you row the server returns, even when this clock says its approval expired', async () => {
      const user = userEvent.setup()
      const parked = {
        ...items[2],
        status: {
          phase: 'Succeeded',
          message: 'waiting for approval of deploy',
          wait: { kind: 'Approval', state: 'Waiting', references: ['approval-1'], deadline: new Date(Date.now() - 60_000).toISOString() },
        },
      }
      expect(taskGroup(parked as Task)).toBe('finished')
      server.use(http.get('/api/v1/tasks', () => HttpResponse.json({ items: [parked], metadata: {}, counts: { total: 1, phases: {}, groups: { needsYou: 1, inProgress: 0, finished: 0 } } })))
      render(<TaskList />)
      await user.click(await screen.findByRole('radio', { name: 'Needs you 1' }))
      expect(await screen.findByText('waiting for approval of deploy')).toBeInTheDocument()
    })

    it('shows one table without a header for a chosen option and combines with the text filter', async () => {
      const user = userEvent.setup()
      server.use(serveTasks(items as Task[]))
      render(<TaskList />)
      await screen.findByText('broke')
      await user.click(screen.getByRole('radio', { name: 'In progress 1' }))
      await waitFor(() => expect(screen.getAllByRole('table')).toHaveLength(1))
      await screen.findByText('busy')
      expect(screen.queryByRole('heading', { name: 'In progress' })).not.toBeInTheDocument()
      expect(dataRows().map((row) => row.querySelector('a')?.textContent)).toEqual(['busy'])
      await user.type(screen.getByLabelText('Filter tasks'), 'zzz')
      expect(await screen.findByText('No tasks match "zzz".')).toBeInTheDocument()
    })

    it('keeps the reason and Run again on an old failure under Finished and All', async () => {
      const user = userEvent.setup()
      const old = {
        ...items[0],
        spec: { type: 'container', image: 'busybox' },
        status: { ...items[0].status, completionTime: new Date(Date.now() - 25 * 3_600_000).toISOString() },
      }
      const requests: TaskListRequestLog = []
      server.use(serveTasks([old] as Task[], requests))
      render(<TaskList />)
      await screen.findByText('broke')
      expect(screen.getByRole('radio', { name: 'Needs you 0' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Run again broke' })).toBeInTheDocument()
      expect(screen.getByText('Container exited with code 1')).toBeInTheDocument()

      await user.click(screen.getByRole('radio', { name: 'Finished 1' }))
      expect(await screen.findByRole('button', { name: 'Run again broke' })).toBeInTheDocument()
      expect(screen.getByText('Container exited with code 1')).toBeInTheDocument()
      expect(screen.getByText('Failed')).toBeInTheDocument()
      expect(requests.filter((params) => params.get('group') === 'finished').map((params) => params.get('view'))).toEqual(['full'])
    })

    it('says so when a chosen group is empty', async () => {
      const user = userEvent.setup()
      server.use(serveTasks([items[2]] as Task[]))
      render(<TaskList />)
      await screen.findByText('done')
      await user.click(screen.getByRole('radio', { name: 'Needs you 0' }))
      expect(await screen.findByText('No tasks are in "Needs you".')).toBeInTheDocument()
    })
  })
})
