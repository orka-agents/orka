import { describe, it, expect, beforeEach, vi } from 'vitest'
import { act, render, screen, waitFor, within } from '@/test/test-utils'
import { http, HttpResponse } from 'msw'
import { server } from '@/test/mocks/server'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, ...props }: any) => <a href={to} {...props}>{children}</a>,
    useNavigate: () => vi.fn(),
    useLocation: () => ({ pathname: '/' }),
    Outlet: () => <div data-testid="outlet" />,
  }
})

import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { Overview } from './overview'

describe('Overview', () => {
  beforeEach(() => {
    useUIStore.setState({ sidebarCollapsed: false, theme: 'light', namespace: 'default' })
    useAuthStore.setState({ token: 'test-token' })
  })

  it('renders Home heading', () => {
    render(<Overview />)
    expect(screen.getByRole('heading', { level: 1, name: 'Home' })).toBeInTheDocument()
  })

  it('renders without crashing', () => {
    render(<Overview />)
    expect(screen.getByText('Overview of your Orka workspace')).toBeInTheDocument()
  })

  it('renders Not authorized for tasks that 403 instead of zero counts', async () => {
    const forbidden = () => HttpResponse.json({ error: { code: 403, message: 'scope missing' } }, { status: 403 })
    server.use(http.get('/api/v1/tasks', forbidden))
    render(<Overview />)
    await waitFor(() => {
      expect(screen.getAllByText('Not authorized').length).toBeGreaterThanOrEqual(1)
    })
    expect(screen.getAllByText(/Not authorized to list tasks \(scope missing\)/)).toHaveLength(2)
    expect(screen.getByText(/lacks/).textContent).toContain('tasks')
  })

  it('says the task list failed instead of showing zero counts and "No tasks yet"', async () => {
    server.use(http.get('/api/v1/tasks', () =>
      HttpResponse.json({ error: { code: 500, message: 'store unavailable' } }, { status: 500 })))
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      render(<Overview />)
      await act(async () => {
        await vi.advanceTimersByTimeAsync(10_000)
      })
    } finally {
      vi.useRealTimers()
    }
    await waitFor(() => {
      expect(screen.getAllByText(/Could not load tasks \(store unavailable\)/)).toHaveLength(2)
    })
    expect(screen.getAllByText('Could not load').length).toBeGreaterThanOrEqual(1)
    expect(screen.queryByText(/No tasks yet/)).not.toBeInTheDocument()
  })

  it('includes Scheduled and Cancelled tasks in the phase distribution', async () => {
    const mk = (name: string, phase: string) => ({
      metadata: { name, namespace: 'default', uid: name, creationTimestamp: new Date().toISOString() },
      spec: { type: 'container' },
      status: { phase },
    })
    server.use(
      http.get('/api/v1/tasks', () =>
        HttpResponse.json({
          items: [mk('a', 'Running'), mk('b', 'Scheduled'), mk('c', 'Cancelled')],
          metadata: {},
        }),
      ),
    )
    render(<Overview />)
    const heading = await screen.findByText('Phase Distribution')
    const section = heading.closest('section') as HTMLElement
    expect(section).not.toBeNull()
    await waitFor(() => {
      expect(within(section).getAllByText('Scheduled').length).toBeGreaterThan(0)
    })
    expect(within(section).getAllByText('Cancelled').length).toBeGreaterThan(0)
    expect(within(section).getAllByText('Running').length).toBeGreaterThan(0)
  })

  it('follows list pagination before calculating dashboard totals', async () => {
    const paged = (resource: string, first: unknown[], second: unknown[]) =>
      http.get(`/api/v1/${resource}`, ({ request }) => {
        const cursor = new URL(request.url).searchParams.get('continue')
        return HttpResponse.json(cursor ? { items: second, metadata: {} } : { items: first, metadata: { continue: `${resource}-next` } })
      })
    const task = (name: string) => ({
      metadata: { name, namespace: 'default', uid: name, creationTimestamp: new Date().toISOString() },
      spec: { type: 'container' },
      status: { phase: 'Succeeded' },
    })
    server.use(
      paged('tasks', [task('one')], [task('two')]),
    )

    render(<Overview />)
    expect(await screen.findByRole('heading', { name: 'All 2 tasks' })).toBeInTheDocument()
  })
})
