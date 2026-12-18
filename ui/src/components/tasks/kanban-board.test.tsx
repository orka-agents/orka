import { describe, it, expect, beforeEach, vi } from 'vitest'
import { act, render, screen, waitFor, within } from '@/test/test-utils'
import userEvent from '@testing-library/user-event'
import { delay, http, HttpResponse } from 'msw'
import { render as rawRender } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { server } from '@/test/mocks/server'
import { serveTasks, type TaskListRequestLog } from '@/test/mocks/task-list'
import { queryTaskList } from '@/demo/task-list-query'
import type { Task } from '@/schemas/task'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, ...props }: any) => <a href={to} {...props}>{children}</a>,
    useNavigate: () => vi.fn(),
    useLocation: () => ({ pathname: '/kanban' }),
  }
})

import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { KanbanBoard, doneLanePageSize, phaseColumnPageSize } from './kanban-board'

describe('KanbanBoard', () => {
  beforeEach(() => {
    useUIStore.setState({ sidebarCollapsed: false, theme: 'light', namespace: 'default' })
    useAuthStore.setState({ token: 'test-token' })
  })

  function boardTask(name: string, phase: string, minute = 0, extra: Record<string, unknown> = {}): Task {
    return {
      metadata: { name, namespace: 'default', uid: `uid-${name}`, creationTimestamp: new Date(Date.parse('2026-01-01T00:00:00Z') + minute * 60_000).toISOString() },
      spec: { type: 'container' },
      status: { phase, ...extra },
    } as Task
  }

  function phaseColumn(label: string) {
    return screen.getByRole('heading', { name: label }).closest('.bg-bar') as HTMLElement
  }

  function phaseChip(label: string) {
    return screen.getByRole('heading', { name: label }).parentElement!.querySelector('span:last-child')!
  }

  it('has a column for every task phase and buckets Scheduled/Cancelled in their own columns', async () => {
    server.use(serveTasks([boardTask('sched-task', 'Scheduled'), boardTask('cancel-task', 'Cancelled')]))
    render(<KanbanBoard view="phase" />)
    await waitFor(() => expect(screen.getByText('sched-task')).toBeInTheDocument())
    expect(await screen.findByText('cancel-task')).toBeInTheDocument()
    expect(within(phaseColumn('Scheduled')).getByText('sched-task')).toBeInTheDocument()
    expect(within(phaseColumn('Cancelled')).getByText('cancel-task')).toBeInTheDocument()
    expect(await screen.findByText('No pending tasks')).toBeInTheDocument()
  })

  it('populated board shows tasks in correct columns', async () => {
    server.use(serveTasks([
      boardTask('pending-task', 'Pending'),
      boardTask('running-task', 'Running', 1, { startTime: new Date(Date.now() - 120_000).toISOString() }),
      boardTask('done-task', 'Succeeded', 2),
      boardTask('fail-task', 'Failed', 3),
    ]))
    render(<KanbanBoard view="phase" />)
    for (const [label, name] of [['Pending', 'pending-task'], ['Running', 'running-task'], ['Succeeded', 'done-task'], ['Failed', 'fail-task']]) {
      await waitFor(() => expect(within(phaseColumn(label)).getByText(name)).toBeInTheDocument())
    }
  })

  it('column headers show correct titles', async () => {
    render(<KanbanBoard view="phase" />)
    await waitFor(() => {
      expect(screen.getByText('Pending')).toBeInTheDocument()
    })
    expect(screen.getByText('Running')).toBeInTheDocument()
    expect(screen.getByText('Succeeded')).toBeInTheDocument()
    expect(screen.getByText('Failed')).toBeInTheDocument()
  })

  it('page title is Board', async () => {
    render(<KanbanBoard view="phase" />)
    expect(screen.getByText('Board')).toBeInTheDocument()
  })

  it('every column is a neutral bar-surface box with a line border', async () => {
    render(<KanbanBoard view="phase" />)
    await waitFor(() => {
      expect(screen.getByText('Pending')).toBeInTheDocument()
    })
    for (const label of ['Pending', 'Running', 'Succeeded', 'Failed']) {
      const column = screen.getByText(label).closest('.border')
      expect(column).not.toBeNull()
      expect(column).toHaveClass('bg-bar', 'border-border')
      expect(column!.className).not.toMatch(/status/)
    }
  })

  it('count chips use the status text token on the card surface, not pastels', async () => {
    server.use(serveTasks([boardTask('r1', 'Running')]))
    render(<KanbanBoard view="phase" />)
    await screen.findByText('r1')
    const chip = phaseChip('Running')
    await waitFor(() => {
      expect(chip).toHaveTextContent('1')
    })
    expect(chip).toHaveClass('text-status-running')
    expect(chip).toHaveClass('bg-card')
    expect(chip).not.toHaveClass('bg-status-running-bg')
    expect(chip.className).not.toMatch(/bg-(yellow|blue|green|red)-/)
  })

  it('shows a live pulse indicator ONLY on the Running column (liveness scarcity)', async () => {
    render(<KanbanBoard view="phase" />)
    await waitFor(() => {
      expect(screen.getByText('Running')).toBeInTheDocument()
    })
    const indicators = screen.getAllByTestId('live-indicator')
    expect(indicators).toHaveLength(1)
    const indicator = indicators[0]
    expect(indicator.className).toContain('bg-live')
    expect(indicator.className).toContain('animate-pulse-live')
    expect(indicator.parentElement?.textContent).toContain('Running')
    for (const terminal of ['Pending', 'Succeeded', 'Failed']) {
      const header = screen.getByText(terminal).parentElement!
      expect(header.querySelector('[data-testid="live-indicator"]')).toBeNull()
    }
  })

  it('counts every task in a column while loading only its newest page', async () => {
    const requests: TaskListRequestLog = []
    const tasks = [
      ...Array.from({ length: 1234 }, (_, i) => boardTask(`done-${String(i).padStart(4, '0')}`, 'Succeeded', i)),
      ...Array.from({ length: 45 }, (_, i) => boardTask(`run-${String(i).padStart(2, '0')}`, 'Running', 2000 + i)),
    ]
    server.use(serveTasks(tasks, requests))
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const user = userEvent.setup()
    rawRender(<QueryClientProvider client={client}><KanbanBoard view="phase" /></QueryClientProvider>)

    await waitFor(() => expect(phaseChip('Succeeded')).toHaveTextContent('1,234'))
    expect(phaseChip('Running')).toHaveTextContent('45')
    expect(phaseChip('Pending')).toHaveTextContent('0')
    const running = phaseColumn('Running')
    await within(running).findByText('run-44')
    expect(within(running).getAllByRole('link')).toHaveLength(phaseColumnPageSize)
    expect(within(running).queryByText('run-24')).not.toBeInTheDocument()
    expect(within(phaseColumn('Succeeded')).getAllByRole('link')).toHaveLength(phaseColumnPageSize)
    expect(screen.queryByText(/More tasks exist/)).not.toBeInTheDocument()

    expect(requests).toHaveLength(8)
    expect(requests.filter((params) => params.get('view') === 'counts')).toHaveLength(1)
    expect(requests.filter((params) => params.get('view') === 'summary').map((params) => params.get('phase')).sort())
      .toEqual(['Cancelled', 'Failed', 'Finalizing', 'Pending', 'Running', 'Scheduled', 'Succeeded'])
    expect(requests.every((params) => params.get('view') === 'counts' || params.get('limit') === String(phaseColumnPageSize))).toBe(true)
    expect(requests.every((params) => !params.get('continue'))).toBe(true)

    await act(() => client.refetchQueries({ queryKey: ['tasks'], type: 'active' }))
    expect(requests).toHaveLength(16)

    await user.click(within(running).getByRole('button', { name: 'Show more running tasks' }))
    await within(running).findByText('run-05')
    expect(within(running).getAllByRole('link')).toHaveLength(2 * phaseColumnPageSize)
    expect(requests).toHaveLength(17)
    expect(requests[16].get('limit')).toBe(String(2 * phaseColumnPageSize))

    await user.click(within(running).getByRole('button', { name: 'Show more running tasks' }))
    await within(running).findByText('run-00')
    expect(within(running).getAllByRole('link')).toHaveLength(45)
    expect(within(running).queryByRole('button', { name: 'Show more running tasks' })).not.toBeInTheDocument()
    expect(within(phaseColumn('Succeeded')).getByRole('button', { name: 'Show more succeeded tasks' })).toBeInTheDocument()
  })

  it('shows a not-authorized panel instead of empty columns on 403', async () => {
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({ error: { code: 403, message: 'not authorized' } }, { status: 403 }),
      ),
    )
    render(<KanbanBoard view="phase" />)
    expect(await screen.findByText('Not authorized to view tasks')).toBeInTheDocument()
    expect(screen.getByRole('alert')).toHaveTextContent('not authorized')
    expect(screen.queryByText('No pending tasks')).not.toBeInTheDocument()
    expect(screen.queryByRole('heading', { name: 'Pending' })).not.toBeInTheDocument()
  })

  it('shows the server error instead of empty columns when the walk fails', async () => {
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({ error: { code: 500, message: 'etcd unavailable' } }, { status: 500 }),
      ),
    )
    const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 0, gcTime: 0 } } })
    rawRender(<QueryClientProvider client={client}><KanbanBoard view="phase" /></QueryClientProvider>)
    expect(await screen.findByText('Could not load tasks')).toBeInTheDocument()
    expect(screen.getByText('etcd unavailable')).toBeInTheDocument()
    expect(screen.queryByText('No pending tasks')).not.toBeInTheDocument()
  })

  it('keeps the other columns when one column fails to load', async () => {
    const tasks = [boardTask('ok-run', 'Running'), boardTask('lost', 'Failed')]
    server.use(http.get('/api/v1/tasks', ({ request }) => {
      const params = new URL(request.url).searchParams
      if (params.get('phase') === 'Failed') {
        return HttpResponse.json({ error: { code: 500, message: 'store unavailable' } }, { status: 500 })
      }
      const result = queryTaskList(tasks, params)
      return result.status === 200 ? HttpResponse.json(result.body) : HttpResponse.json({}, { status: result.status })
    }))
    const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 0, gcTime: 0 } } })
    rawRender(<QueryClientProvider client={client}><KanbanBoard view="phase" /></QueryClientProvider>)
    expect(await screen.findByText('ok-run')).toBeInTheDocument()
    expect(await within(phaseColumn('Failed')).findByRole('alert')).toHaveTextContent('Could not load tasks (store unavailable)')
    expect(phaseChip('Failed')).toHaveTextContent('1')
    expect(within(phaseColumn('Failed')).queryByText('No failed tasks')).not.toBeInTheDocument()
  })

  it('attention view reads active tasks and a bounded page of settled ones', async () => {
    const now = new Date().toISOString()
    const requests: TaskListRequestLog = []
    const tasks = [
      ...Array.from({ length: 180 }, (_, i) => boardTask(`settled-${String(i).padStart(3, '0')}`, 'Succeeded', i)),
      boardTask('busy', 'Running', 500),
      boardTask('queued', 'Pending', 501),
      boardTask('timer', 'Succeeded', 502, { wait: { kind: 'Timer', state: 'Waiting' } }),
    ]
    server.use(
      serveTasks(tasks, requests),
      http.get('/api/v1/attention', () =>
        HttpResponse.json({
          namespace: 'default', generatedAt: now, total: 0, counts: {}, incomplete: false,
          sources: { approvals: 'included', monitors: 'included' }, metadata: {}, items: [],
        }),
      ),
    )
    const user = userEvent.setup()
    render(<KanbanBoard view="attention" />)

    const working = await screen.findByRole('region', { name: 'Agents working' })
    await within(working).findByText('busy')
    expect(within(working).getByText('queued')).toBeInTheDocument()
    expect(within(working).getByText('timer')).toBeInTheDocument()
    expect(within(working).getAllByRole('link')).toHaveLength(3)
    const done = screen.getByRole('region', { name: 'Done' })
    await within(done).findByText('settled-179')
    expect(within(done).getAllByRole('link')).toHaveLength(doneLanePageSize)
    expect(within(done).queryByText('timer')).not.toBeInTheDocument()
    expect(within(done).getByRole('heading', { name: 'Done' }).parentElement).toHaveTextContent(`${doneLanePageSize}+`)
    expect(screen.queryByText(/More exist/)).not.toBeInTheDocument()

    expect(requests.map((params) => `${params.get('active')}:${params.get('limit')}`).sort())
      .toEqual([`false:${doneLanePageSize}`, 'true:500'])
    expect(requests.every((params) => params.get('view') === 'summary' && params.get('sort') === 'newest')).toBe(true)

    await user.click(within(done).getByRole('button', { name: 'Show more done tasks' }))
    await within(done).findByText('settled-080')
    expect(within(done).getAllByRole('link')).toHaveLength(2 * doneLanePageSize)
    expect(requests).toHaveLength(3)
    expect(requests[2].get('limit')).toBe(String(2 * doneLanePageSize))
  })

  it('attention view groups Tasks into Needs you, Agents working and Done', async () => {
    const now = new Date().toISOString()
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({
          items: [
            { metadata: { name: 'needs-approval', namespace: 'default', uid: 'u-approval', creationTimestamp: now }, spec: { type: 'agent' }, status: { phase: 'Running' } },
            { metadata: { name: 'busy', namespace: 'default', uid: 'u-busy', creationTimestamp: now }, spec: { type: 'agent' }, status: { phase: 'Running' } },
            { metadata: { name: 'capacity', namespace: 'default', uid: 'u-cap', creationTimestamp: now }, spec: { type: 'agent' }, status: { phase: 'Pending', conditions: [{ type: 'WaitingForCapacity', status: 'True' }] } },
            { metadata: { name: 'timer', namespace: 'default', uid: 'u-timer', creationTimestamp: now }, spec: { type: 'agent' }, status: { phase: 'Succeeded', wait: { kind: 'Timer', state: 'Waiting' } } },
            { metadata: { name: 'finished', namespace: 'default', uid: 'u-done', creationTimestamp: now }, spec: { type: 'agent' }, status: { phase: 'Succeeded' } },
          ],
          metadata: {},
        }),
      ),
      http.get('/api/v1/attention', () =>
        HttpResponse.json({
          namespace: 'default', generatedAt: now, total: 1, counts: { approval: 1 }, incomplete: false,
          sources: { approvals: 'included', monitors: 'included' }, metadata: {},
          items: [{
            id: 'approval:u-approval:ap', kind: 'approval', rank: 1, since: now, summary: 'Approval requested for github',
            task: { namespace: 'default', name: 'needs-approval', uid: 'u-approval', phase: 'Running' },
            approval: { id: 'ap', source: 'brokered', targetTool: 'github', canApprove: true, canDecline: true },
          }],
        }),
      ),
    )
    render(<KanbanBoard view="attention" />)
    const needsYou = await screen.findByRole('region', { name: 'Needs you' })
    await waitFor(() => expect(needsYou).toHaveTextContent('Approval requested for github'))
    const working = screen.getByRole('region', { name: 'Agents working' })
    const done = screen.getByRole('region', { name: 'Done' })
    await waitFor(() => expect(working).toHaveTextContent('busy'))
    expect(working).toHaveTextContent('capacity')
    expect(working).toHaveTextContent('timer')
    expect(working).not.toHaveTextContent('needs-approval')
    expect(done).toHaveTextContent('finished')
    expect(done).not.toHaveTextContent('needs-approval')
  })

  it('attention view says when the ranking is incomplete', async () => {
    server.use(
      http.get('/api/v1/attention', () =>
        HttpResponse.json({
          namespace: 'default', generatedAt: new Date().toISOString(), total: 0, counts: {}, incomplete: true,
          incompleteReasons: ['approvalCandidateLimit'], sources: { approvals: 'included', monitors: 'forbidden' }, metadata: {}, items: [],
        }),
      ),
    )
    render(<KanbanBoard view="attention" />)
    expect(await screen.findByText(/may be incomplete: too many Tasks were waiting for approval/)).toBeInTheDocument()
  })

  it('opens on the attention lanes by default', async () => {
    render(<KanbanBoard />)
    expect(await screen.findByRole('region', { name: 'Needs you' })).toBeInTheDocument()
    expect(screen.getByRole('region', { name: 'Agents working' })).toBeInTheDocument()
    expect(screen.getByRole('region', { name: 'Done' })).toBeInTheDocument()
  })

  it('offers both board views', async () => {
    render(<KanbanBoard view="phase" />)
    const nav = screen.getByRole('group', { name: 'Board view' })
    expect(nav).toHaveTextContent('By who acts next')
    expect(nav).toHaveTextContent('By phase')
  })

  it('attention view walks later attention pages before placing Tasks in Done', async () => {
    const now = new Date().toISOString()
    const failed = (name: string) => ({
      id: `failed:u-${name}`, kind: 'failed', rank: 3, since: now, summary: 'Task failed',
      task: { namespace: 'default', name, uid: `u-${name}`, phase: 'Failed' },
    })
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({
          items: ['failed-a', 'failed-b'].map((name) => ({ metadata: { name, namespace: 'default', uid: `u-${name}`, creationTimestamp: now }, spec: { type: 'agent' }, status: { phase: 'Failed' } })),
          metadata: {},
        }),
      ),
      http.get('/api/v1/attention', ({ request }) => {
        const second = new URL(request.url).searchParams.get('continue') === 'next'
        return HttpResponse.json({
          namespace: 'default', generatedAt: now, total: 2, counts: { failed: 2 }, incomplete: false,
          sources: { approvals: 'included', monitors: 'included' },
          metadata: second ? {} : { continue: 'next' }, items: [failed(second ? 'failed-b' : 'failed-a')],
        })
      }),
    )
    render(<KanbanBoard view="attention" />)
    const needsYou = await screen.findByRole('region', { name: 'Needs you' })
    await waitFor(() => expect(needsYou).toHaveTextContent('failed-b'))
    expect(needsYou).toHaveTextContent('failed-a')
    expect(screen.getByRole('region', { name: 'Done' })).not.toHaveTextContent('failed-b')
  })

  it('attention view keeps the latest copy of an item a later page repeats', async () => {
    const now = new Date().toISOString()
    const blocked = (summary: string) => ({
      id: 'monitor:repo:a1', kind: 'monitorBlocked', rank: 5, since: now, summary, monitor: { name: 'repo', actionID: 'a1' },
    })
    server.use(
      http.get('/api/v1/tasks', () => HttpResponse.json({ items: [], metadata: {} })),
      http.get('/api/v1/attention', ({ request }) => {
        const second = new URL(request.url).searchParams.get('continue') === 'next'
        return HttpResponse.json({
          namespace: 'default', generatedAt: now, total: 2, counts: { monitorBlocked: 2 }, incomplete: false,
          sources: { approvals: 'included', monitors: 'included' }, metadata: second ? {} : { continue: 'next' },
          items: second
            ? [{ ...blocked('Monitor review blocked on pull_request #8'), id: 'monitor:repo:a2', monitor: { name: 'repo', actionID: 'a2' } }, blocked('Monitor review blocked again')]
            : [blocked('Monitor review blocked first')],
        })
      }),
    )
    const errors = vi.spyOn(console, 'error')
    render(<KanbanBoard view="attention" />)
    const needsYou = await screen.findByRole('region', { name: 'Needs you' })
    await waitFor(() => expect(needsYou).toHaveTextContent('Monitor review blocked again'))
    expect(needsYou).not.toHaveTextContent('Monitor review blocked first')
    expect(within(needsYou).getAllByRole('link')).toHaveLength(2)
    expect(errors.mock.calls.flat().join(' ')).not.toMatch(/same key/)
    errors.mockRestore()
  })

  it('attention view flags Tasks it could not classify past the walk bound', async () => {
    const now = new Date().toISOString()
    let page = 0
    server.use(
      http.get('/api/v1/attention', () => {
        page += 1
        return HttpResponse.json({
          namespace: 'default', generatedAt: now, total: 5000, counts: { failed: 5000 }, incomplete: false,
          sources: { approvals: 'included', monitors: 'included' }, metadata: { continue: `page-${page}` },
          items: [{ id: `failed:${page}`, kind: 'failed', rank: 3, since: now, summary: 'Task failed', task: { namespace: 'default', name: `t-${page}`, uid: `u-${page}` } }],
        })
      }),
    )
    render(<KanbanBoard view="attention" />)
    expect(await screen.findByText(/Agents working and Done may include Tasks that need you/)).toBeInTheDocument()
    expect(page).toBe(10)
  })

  describe('attention view classification', () => {
    const now = new Date().toISOString()
    let tasksServed = false
    const tasks = () =>
      http.get('/api/v1/tasks', () => {
        tasksServed = true
        return HttpResponse.json({
          items: [
            { metadata: { name: 'parked-signoff', namespace: 'default', uid: 'u-parked', creationTimestamp: now }, spec: { type: 'agent' }, status: { phase: 'Succeeded' } },
            { metadata: { name: 'busy', namespace: 'default', uid: 'u-busy', creationTimestamp: now }, spec: { type: 'agent' }, status: { phase: 'Running' } },
          ],
          metadata: {},
        })
      })
    const ranking = (extra: Record<string, unknown> = {}) =>
      HttpResponse.json({
        namespace: 'default', generatedAt: now, total: 1, counts: { approval: 1 }, incomplete: false,
        sources: { approvals: 'included', monitors: 'included' }, metadata: {},
        items: [{
          id: 'approval:u-parked:ap', kind: 'approval', rank: 1, since: now, summary: 'Agent sign-off requested',
          task: { namespace: 'default', name: 'parked-signoff', uid: 'u-parked', phase: 'Succeeded' },
          approval: { id: 'ap', source: 'parked', canApprove: true, canDecline: true },
        }],
        ...extra,
      })

    it('shows the dependent lanes as loading, not Done, while the attention walk is pending', async () => {
      tasksServed = false
      server.use(tasks(), http.get('/api/v1/attention', async () => { await delay('infinite'); return ranking() }))
      render(<KanbanBoard view="attention" />)
      const done = await screen.findByRole('region', { name: 'Done' })
      const working = screen.getByRole('region', { name: 'Agents working' })
      await waitFor(() => expect(tasksServed).toBe(true))
      await new Promise((r) => setTimeout(r, 50))
      for (const lane of [done, working]) {
        expect(lane).toHaveAttribute('aria-busy', 'true')
        expect(lane.querySelectorAll('[data-slot="skeleton"]').length).toBeGreaterThan(0)
      }
      expect(done).not.toHaveTextContent('parked-signoff')
      expect(working).not.toHaveTextContent('busy')
      expect(screen.queryByText('No done tasks')).not.toBeInTheDocument()
    })

    it('shows an error instead of classifying Tasks when the attention walk fails', async () => {
      server.use(tasks(), http.get('/api/v1/attention', () => HttpResponse.json({ error: { code: 500, message: 'scan failed' } }, { status: 500 })))
      const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 0, gcTime: 0 } } })
      rawRender(<QueryClientProvider client={client}><KanbanBoard view="attention" /></QueryClientProvider>)
      const needsYou = await screen.findByRole('region', { name: 'Needs you' })
      await waitFor(() => expect(needsYou).toHaveTextContent('Could not load attention items'))
      for (const name of ['Agents working', 'Done']) {
        const lane = screen.getByRole('region', { name })
        expect(lane).toHaveTextContent('Not sorted: the attention ranking could not be loaded')
        expect(lane).not.toHaveTextContent('parked-signoff')
        expect(lane).not.toHaveTextContent('busy')
      }
    })

    it('a 403 after a successful walk replaces the cached ranking and classification', async () => {
      server.use(tasks(), http.get('/api/v1/attention', () => ranking()))
      const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 0, gcTime: 0 } } })
      rawRender(<QueryClientProvider client={client}><KanbanBoard view="attention" /></QueryClientProvider>)
      const needsYou = await screen.findByRole('region', { name: 'Needs you' })
      await waitFor(() => expect(needsYou).toHaveTextContent('Agent sign-off requested'))
      await waitFor(() => expect(screen.getByRole('region', { name: 'Agents working' })).toHaveTextContent('busy'))

      server.use(http.get('/api/v1/attention', () => HttpResponse.json({ error: { code: 403, message: 'denied' } }, { status: 403 })))
      await client.refetchQueries({ queryKey: ['attention'] })

      await waitFor(() => expect(needsYou).toHaveTextContent('Not authorized to view attention items'))
      expect(needsYou).not.toHaveTextContent('Agent sign-off requested')
      expect(screen.getByRole('region', { name: 'Agents working' })).not.toHaveTextContent('busy')
      expect(screen.getByRole('region', { name: 'Done' })).toHaveTextContent('Not sorted')
    })

    it('keeps cached Needs you items but stops sorting Tasks when a refresh fails transiently', async () => {
      server.use(tasks(), http.get('/api/v1/attention', () => ranking()))
      const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 0, gcTime: 0 } } })
      rawRender(<QueryClientProvider client={client}><KanbanBoard view="attention" /></QueryClientProvider>)
      const needsYou = await screen.findByRole('region', { name: 'Needs you' })
      await waitFor(() => expect(needsYou).toHaveTextContent('Agent sign-off requested'))
      await waitFor(() => expect(screen.getByRole('region', { name: 'Agents working' })).toHaveTextContent('busy'))

      server.use(http.get('/api/v1/attention', () => HttpResponse.json({ error: { code: 500, message: 'scan failed' } }, { status: 500 })))
      await client.refetchQueries({ queryKey: ['attention'] })

      expect(await screen.findByText(/Couldn't refresh the attention ranking \(scan failed\)/)).toBeInTheDocument()
      expect(needsYou).toHaveTextContent('Agent sign-off requested')
      for (const name of ['Agents working', 'Done']) {
        const lane = screen.getByRole('region', { name })
        expect(lane).toHaveTextContent('Not sorted')
        expect(lane).not.toHaveTextContent('busy')
      }
    })

    it('qualifies the empty state when approvals were not read', async () => {
      server.use(tasks(), http.get('/api/v1/attention', () =>
        ranking({ items: [], total: 0, counts: {}, sources: { approvals: 'unavailable', monitors: 'included' } })))
      render(<KanbanBoard view="attention" />)
      const needsYou = await screen.findByRole('region', { name: 'Needs you' })
      await waitFor(() => expect(needsYou).toHaveTextContent('Nothing else needs you right now, but approvals were not checked'))
      expect(needsYou).not.toHaveTextContent('Nothing needs you right now')
      expect(screen.getByText(/Approvals could not be read/)).toHaveTextContent('in Needs you as Waiting for approval')
      await waitFor(() => expect(screen.getByRole('region', { name: 'Done' })).toHaveTextContent('parked-signoff'))
    })

    it('qualifies the empty state when only some approvals were checked', async () => {
      server.use(tasks(), http.get('/api/v1/attention', () =>
        ranking({ items: [], total: 0, counts: {}, sources: { approvals: 'partial', monitors: 'included' } })))
      render(<KanbanBoard view="attention" />)
      const needsYou = await screen.findByRole('region', { name: 'Needs you' })
      await waitFor(() => expect(needsYou).toHaveTextContent('Nothing else needs you right now, but some approvals could not be checked'))
      expect(screen.getByText(/^Some approvals could not be checked/)).toHaveAttribute('role', 'status')
      expect(screen.queryByText(/execution event storage/)).not.toBeInTheDocument()
    })

    it('puts a Task waiting for approval by its own state in Needs you when the ranking has no item for it', async () => {
      for (const approvals of ['partial', 'included'] as const) {
        server.use(
          http.get('/api/v1/tasks', () =>
            HttpResponse.json({
              items: [
                { metadata: { name: 'parked-signoff', namespace: 'default', uid: 'u-parked', creationTimestamp: now }, spec: { type: 'agent' },
                  status: { phase: 'Succeeded', wait: { kind: 'Approval', state: 'Waiting', references: ['ap'] } } },
                { metadata: { name: 'worker-wait', namespace: 'default', uid: 'u-worker', creationTimestamp: now }, spec: { type: 'agent' },
                  status: { phase: 'Running', conditions: [{ type: 'WaitingForApproval', status: 'True' }] } },
                { metadata: { name: 'busy', namespace: 'default', uid: 'u-busy', creationTimestamp: now }, spec: { type: 'agent' }, status: { phase: 'Running' } },
              ],
              metadata: {},
            }),
          ),
          http.get('/api/v1/attention', () => ranking({ items: [], total: 0, counts: {}, sources: { approvals, monitors: 'included' } })),
        )
        const { unmount } = render(<KanbanBoard view="attention" />)
        const needsYou = await screen.findByRole('region', { name: 'Needs you' })
        const working = screen.getByRole('region', { name: 'Agents working' })
        const done = screen.getByRole('region', { name: 'Done' })
        await waitFor(() => expect(working).toHaveTextContent('busy'))
        for (const name of ['parked-signoff', 'worker-wait']) {
          const card = within(needsYou).getByRole('link', { name: new RegExp(`Waiting for approval \\(${name}\\)`) })
          expect(card).toHaveAttribute('href', '/tasks/$taskId')
          expect(done).not.toHaveTextContent(name)
          expect(working).not.toHaveTextContent(name)
        }
        expect(needsYou).not.toHaveTextContent('Nothing needs you right now')
        expect(needsYou).not.toHaveTextContent(/Brokered tool|Agent tool|Parked sign-off/)
        expect(within(needsYou).getByText('2')).toBeInTheDocument()
        unmount()
      }
    })

    it('notes hidden monitor actions quietly when the caller cannot list monitors', async () => {
      server.use(tasks(), http.get('/api/v1/attention', () => ranking({ sources: { approvals: 'included', monitors: 'forbidden' } })))
      render(<KanbanBoard view="attention" />)
      const note = await screen.findByText('Blocked monitor actions are not shown: your token cannot list repository monitors.')
      expect(note).toHaveClass('text-muted-foreground')
      expect(note).not.toHaveAttribute('role')
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()
      expect(screen.queryByText(/may be incomplete/)).not.toBeInTheDocument()
      expect(screen.queryByText('May include Tasks waiting for approval.')).not.toBeInTheDocument()
    })
  })
})
