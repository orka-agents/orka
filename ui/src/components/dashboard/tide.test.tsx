import type { ReactNode } from 'react'
import { beforeEach, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useAttention } from '@/hooks/use-attention'
import type { Task } from '@/schemas/task'
import { taskHooksOver } from '@/test/mocks/task-hooks'
import { TideOverview } from './tide'

const taskHooks = vi.hoisted(() => ({ current: {} as Record<string, (...args: unknown[]) => unknown> }))
vi.mock('@/hooks/use-tasks', () => Object.fromEntries(
  ['useTaskPage', 'useNeedsYouTasks', 'useChartedTasks', 'useTaskCounts'].map((name) => [name, (...args: unknown[]) => taskHooks.current[name](...args)]),
))
vi.mock('@/hooks/use-attention', () => ({ useAttention: vi.fn() }))
vi.mock('@/hooks/use-execution-events', () => ({
  useTaskApprovals: () => ({ data: { approvals: [
    { id: 'old', status: 'approved', action: 'Earlier request' },
    { id: 'pending', status: 'pending', action: 'Publish report' },
  ] } }),
}))
vi.mock('@tanstack/react-router', () => ({
  Link: ({ to, params, search, children }: { to: string; params?: { taskId?: string }; search?: { tab?: string; review?: string }; children: ReactNode }) => (
    <a href={to.replace('$taskId', params?.taskId ?? '')} data-tab={search?.tab} data-review={search?.review}>{children}</a>
  ),
}))

const task = { name: 'report', namespace: 'default', uid: 'one' }
const failed = { name: 'import', namespace: 'default', uid: 'two' }
const since = new Date().toISOString()

function showTasks(items: unknown[], at: number) {
  taskHooks.current = taskHooksOver(items as Task[], at) as unknown as typeof taskHooks.current
}

beforeEach(() => {
  showTasks([
    { metadata: task, spec: { type: 'ai' }, status: { phase: 'Running' } },
    { metadata: failed, spec: { type: 'container' }, status: { phase: 'Failed', message: 'Missing column' } },
  ], Date.parse(since))
  vi.mocked(useAttention).mockReturnValue({
    data: {
      total: 2, sources: { approvals: 'included', monitors: 'included' }, counts: { approval: 1, failed: 1 },
      items: [
        { id: '1', since, kind: 'approval', summary: 'Review', task, approval: { id: 'pending' } },
        { id: '2', since, kind: 'failed', summary: 'Task failed', task: failed },
      ],
    },
  } as ReturnType<typeof useAttention>)
})

it('takes you to the matched request or the failure logs', () => {
  render(<TideOverview />)
  expect(screen.getByText('Two things need you.')).toBeVisible()
  expect(screen.getByText('Publish report')).toBeVisible()
  expect(screen.queryByText('Earlier request')).not.toBeInTheDocument()
  const review = screen.getByRole('link', { name: 'Review approval' })
  expect(review).toHaveAttribute('href', '/approvals')
  expect(review).toHaveAttribute('data-review', '1')
  expect(screen.getByRole('link', { name: /Publish report/ })).toHaveAttribute('data-review', '1')
  expect(screen.getByRole('link', { name: /Missing column/ })).toHaveAttribute('data-tab', 'logs')
})

it('filters recent tasks from the chart legend and clears the filter', async () => {
  const user = userEvent.setup()
  render(<TideOverview />)
  const activity = () => within(screen.getByRole('region', { name: 'Task activity' }))
  await user.click(screen.getByRole('button', { name: 'Failed, 1 task' }))
  expect(activity().getByText('import')).toBeVisible()
  expect(activity().queryByText('report')).not.toBeInTheDocument()
  await user.click(activity().getByRole('button', { name: 'Failed' }))
  expect(activity().getByText('report')).toBeVisible()
})

it('brings recent tasks forward when all attention sources are clear', () => {
  vi.mocked(useAttention).mockReturnValue({
    data: { items: [], total: 0, incomplete: false, sources: { approvals: 'included', monitors: 'included' } },
  } as ReturnType<typeof useAttention>)
  render(<TideOverview />)
  expect(screen.getByRole('heading', { name: 'All caught up.' })).toBeVisible()
  expect(screen.queryByRole('heading', { name: 'Needs attention' })).not.toBeInTheDocument()
  expect(screen.getByRole('heading', { name: 'Recent tasks' })).toBeVisible()
  expect(screen.getByRole('region', { name: 'Live activity' })).toBeVisible()
})

it('keeps an empty but incomplete queue visible', () => {
  vi.mocked(useAttention).mockReturnValue({
    data: { items: [], total: 0, incomplete: true, sources: { approvals: 'included', monitors: 'included' } },
  } as ReturnType<typeof useAttention>)
  render(<TideOverview />)
  expect(screen.getByRole('heading', { name: 'Needs attention' })).toBeVisible()
  expect(screen.queryByText('All caught up.')).not.toBeInTheDocument()
})

it('does not report a clear queue when attention cannot be read', () => {
  vi.mocked(useAttention).mockReturnValue({ error: new Error('Offline') } as ReturnType<typeof useAttention>)
  render(<TideOverview />)
  expect(screen.getByRole('alert')).toHaveTextContent('Could not load attention items')
  expect(screen.getByRole('button', { name: 'Ask Orka' })).toBeVisible()
  expect(screen.queryByText('No items in the available sources.')).not.toBeInTheDocument()
})
