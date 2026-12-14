import type { ReactNode } from 'react'
import { expect, it, vi, beforeEach } from 'vitest'
import { render, screen, within } from '@/test/test-utils'
import { http, HttpResponse } from 'msw'
import userEvent from '@testing-library/user-event'
import { server } from '@/test/mocks/server'
import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { FocusOverview } from './focus'

vi.mock('zustand/middleware', () => ({ persist: (fn: unknown) => fn }))
vi.mock('@tanstack/react-router', () => ({
  Link: ({ to, search, params, children }: { to: string; search?: { tab?: string }; params?: { taskId: string }; children: ReactNode }) => (
    <a href={to.replace('$taskId', params?.taskId ?? '')} data-tab={search?.tab}>{children}</a>
  ),
}))

beforeEach(() => {
  useUIStore.setState({ namespace: 'default' })
  useAuthStore.setState({ token: 'test-token' })
})

it('uses the matching pending approval and changes the detail and destination together', async () => {
  const user = userEvent.setup()
  const since = new Date().toISOString()
  const task = (name: string, phase: string) => ({ namespace: 'default', name, uid: name, phase })
  const review = task('review', 'Running')
  const failed = task('build', 'Failed')
  server.use(
    http.get('/api/v1/tasks', () => HttpResponse.json({
      metadata: {},
      items: [review, failed, task('backup', 'Running')].map((entry) => ({
        metadata: entry,
        spec: { type: 'container' },
        status: { phase: entry.phase },
      })),
    })),
    http.get('/api/v1/attention', () => HttpResponse.json({
      namespace: 'default', generatedAt: since, total: 2, counts: { approval: 1, failed: 1 },
      metadata: {}, incomplete: false, sources: { approvals: 'included', monitors: 'included' },
      items: [
        { id: '1', kind: 'approval', since, task: review, summary: 'Review', approval: { id: 'b' } },
        { id: '2', kind: 'failed', since, task: failed, summary: 'Task failed' },
      ],
    })),
    http.get('/api/v1/tasks/review/approvals', () => HttpResponse.json({
      namespace: 'default', taskName: 'review',
      approvals: [
        { id: 'a', action: 'Other pending action', status: 'pending' },
        { id: 'b', action: 'Publish report', status: 'pending', riskSummary: 'Visible to the team.', targetArgsPreview: { channel: 'team' } },
      ],
    })),
  )
  render(<FocusOverview />)
  expect(await screen.findByRole('heading', { name: 'Publish report' })).toBeVisible()
  expect(screen.getByText('Visible to the team.')).toBeVisible()
  expect(screen.getByRole('link', { name: 'Review request' })).toHaveAttribute('data-tab', 'approvals')
  const active = within(screen.getByRole('region', { name: 'In progress' }))
  expect(active.getByText('backup')).toBeVisible()
  expect(active.queryByText('review')).not.toBeInTheDocument()
  await user.click(screen.getByText('Proposed inputs'))
  expect(screen.getByText(/"channel": "team"/)).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Next item' }))
  expect(screen.getByRole('heading', { name: 'Task failed' })).toBeVisible()
  expect(screen.getByRole('link', { name: 'Inspect logs' })).toHaveAttribute('href', '/tasks/build')
  expect(screen.queryByText('Proposed inputs')).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'Previous item' }))
  expect(await screen.findByRole('heading', { name: 'Publish report' })).toBeVisible()
})

it('avoids an all-clear message when the attention feed is forbidden', async () => {
  server.use(http.get('/api/v1/attention', () =>
    HttpResponse.json({ error: { code: 403, message: 'scope missing' } }, { status: 403 })))
  render(<FocusOverview />)
  expect(await screen.findByText('Inbox unavailable')).toBeInTheDocument()
  expect(screen.queryByText('You’re all caught up')).not.toBeInTheDocument()
})
