import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, within } from '@testing-library/react'
import { render } from '@/test/test-utils'
import { useAttention } from '@/hooks/use-attention'
import type { Task } from '@/schemas/task'
import { taskHooksOver } from '@/test/mocks/task-hooks'
import { OperationsOverview } from './operations'

const taskHooks = vi.hoisted(() => ({ current: {} as Record<string, (...args: unknown[]) => unknown> }))
vi.mock('@/hooks/use-tasks', () => Object.fromEntries(
  ['useTaskPage', 'useNeedsYouTasks', 'useChartedTasks', 'useTaskCounts'].map((name) => [name, (...args: unknown[]) => taskHooks.current[name](...args)]),
))
vi.mock('@/hooks/use-attention', () => ({ useAttention: vi.fn() }))
vi.mock('@tanstack/react-router', () => ({
  Link: ({ to, params, search, children, ...props }: any) => (
    <a href={to.replace('$taskId', params?.taskId ?? '')} data-review={search?.review} data-tab={search?.tab} {...props}>{children}</a>
  ),
}))

const now = Date.parse('2026-12-14T03:00:00Z')
const ago = (minutes: number) => new Date(now - minutes * 60_000).toISOString()

const taskItems = [
  {
    metadata: { name: 'review', uid: 'a' }, spec: { type: 'ai' },
    status: { phase: 'Running', startTime: ago(20), conditions: [{ type: 'WaitingForApproval', status: 'True', message: 'Deploy revision 5' }] },
  },
  {
    metadata: { name: 'migration', uid: 'b' }, spec: { type: 'container' },
    status: { phase: 'Failed', startTime: ago(16), completionTime: ago(12), message: 'Column already exists' },
  },
]

function showTasks(items: unknown[], at: number) {
  taskHooks.current = taskHooksOver(items as Task[], at) as unknown as typeof taskHooks.current
}

const attentionQuery = {
  data: {
    total: 2, sources: { approvals: 'included', monitors: 'included' },
    items: [
      { id: '1', kind: 'approval', approval: { id: 'pending' }, summary: 'Approval requested', since: ago(1), task: { name: 'review', uid: 'a' } },
      { id: '2', kind: 'failed', summary: 'Task failed', since: ago(12), task: { name: 'migration', uid: 'b' } },
    ],
  },
}

describe('OperationsOverview', () => {
  beforeEach(() => {
    showTasks(taskItems, now)
    vi.mocked(useAttention).mockReturnValue(attentionQuery as ReturnType<typeof useAttention>)
  })

  it('samples the execution window and treats completion as the end of a task', () => {
    render(<OperationsOverview />)
    const slider = screen.getByRole('slider')
    expect(screen.getByText('Peak 2')).toBeInTheDocument()
    expect(slider).toHaveAttribute('aria-valuetext', '1 active now')
    fireEvent.change(slider, { target: { value: '44' } })
    expect(slider).toHaveAttribute('aria-valuetext', expect.stringContaining('2 active'))
    fireEvent.keyDown(slider, { key: 'Enter' })
    const details = within(screen.getByRole('region', { name: 'Tasks at selected time' }))
    expect(details.getByRole('link', { name: 'migration' })).toHaveAttribute('href', '/tasks/migration')
    expect(details.getByRole('link', { name: 'review' })).toHaveAttribute('href', '/tasks/review')
    fireEvent.change(slider, { target: { value: '48' } })
    expect(slider).toHaveAttribute('aria-valuetext', expect.stringContaining('1 active'))
    fireEvent.click(screen.getByRole('radio', { name: '6h' }))
    expect(screen.queryByRole('region', { name: 'Tasks at selected time' })).not.toBeInTheDocument()
    expect(within(screen.getByRole('region', { name: 'Task activity' })).getByText('6h ago')).toBeInTheDocument()
  })

  it('counts short runs without double counting tasks that hand off within a minute', () => {
    const items = [[0.9, 0.7], [0.7, 0.3], [0.6, 0.4]].map(([start, end], i) => ({
      metadata: { name: String(i), uid: String(i) }, spec: { type: 'container' },
      status: { phase: 'Succeeded', startTime: ago(start), completionTime: ago(end) },
    }))
    showTasks(items, now)
    render(<OperationsOverview />)
    expect(screen.getByText('Peak 2')).toBeInTheDocument()
    expect(screen.getByRole('slider')).toHaveAttribute('aria-valuetext', '0 active now')
  })

  it('ignores start times retained between attempts while counting finalizing tasks', () => {
    const items = ['Pending', 'Scheduled', undefined, 'Finalizing'].map((phase, i) => ({
      metadata: { name: 'run-' + i }, spec: { type: 'ai' }, status: { phase, startTime: ago(5) },
    }))
    showTasks(items, now)
    render(<OperationsOverview />)
    expect(screen.getByText('Peak 1')).toBeInTheDocument()
    expect(screen.getByRole('slider')).toHaveAttribute('aria-valuetext', '1 active now')
    fireEvent.keyDown(screen.getByRole('slider'), { key: 'Enter' })
    const details = within(screen.getByRole('region', { name: 'Tasks at selected time' }))
    expect(details.getByRole('link')).toHaveTextContent('run-3')
    const log = within(screen.getByRole('region', { name: 'Task activity log' }))
    expect(log.getAllByText('—')).toHaveLength(3)
    expect(log.getByRole('link', { name: /run-3/ })).toHaveTextContent('5m')
  })

  it('expands the selected task list and resets the limit when the filter changes', () => {
    const items = Array.from({ length: 19 }, (_, i) => ({
      metadata: { name: 'job-' + i, creationTimestamp: ago(i) }, spec: { type: 'container' },
      status: { phase: i < 9 ? 'Running' : 'Succeeded' },
    }))
    showTasks(items, now)
    render(<OperationsOverview />)
    const log = within(screen.getByRole('region', { name: 'Task activity log' }))
    expect(log.queryByText('job-8')).not.toBeInTheDocument()
    fireEvent.click(log.getByRole('button', { name: 'Show 1 more' }))
    expect(log.getByText('job-8')).toBeVisible()
    expect(log.queryByText('job-9')).not.toBeInTheDocument()
    expect(log.queryByRole('button', { name: /more/ })).not.toBeInTheDocument()
    fireEvent.click(log.getByRole('radio', { name: 'Finished' }))
    expect(log.queryByText('job-8')).not.toBeInTheDocument()
    expect(log.queryByText('job-17')).not.toBeInTheDocument()
    fireEvent.click(log.getByRole('button', { name: 'Show 2 more' }))
    expect(log.getByText('job-18')).toBeVisible()
    fireEvent.click(log.getByRole('radio', { name: 'All' }))
    fireEvent.click(log.getByRole('button', { name: 'Show 8 more' }))
    fireEvent.click(log.getByRole('button', { name: 'Show 3 more' }))
    expect(log.getAllByText(/^job-/)).toHaveLength(19)
  })

  it('shows the issue and links to the correct point of intervention', () => {
    render(<OperationsOverview />)
    expect(screen.getByText('Deploy revision 5')).toBeInTheDocument()
    expect(screen.getByText('Column already exists')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Review' })).toHaveAttribute('data-review', '1')
    expect(screen.getByRole('link', { name: 'View logs' })).toHaveAttribute('data-tab', 'logs')
  })

  it('keeps the incomplete warning even if the queue is empty', () => {
    vi.mocked(useAttention).mockReturnValue({ data: { total: 0, items: [], incomplete: true, sources: { approvals: 'partial', monitors: 'included' } } } as unknown as ReturnType<typeof useAttention>)
    render(<OperationsOverview />)
    expect(screen.getByText(/Some approvals could not be checked/)).toBeInTheDocument()
    expect(screen.queryByText(/Nothing needs you/)).not.toBeInTheDocument()
  })
})
