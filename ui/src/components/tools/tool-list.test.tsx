import { describe, it, expect, beforeEach, vi } from 'vitest'
import { render, screen, waitFor } from '@/test/test-utils'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, ...props }: any) => <a href={to} {...props}>{children}</a>,
    useNavigate: () => vi.fn(),
    useLocation: () => ({ pathname: '/tools' }),
  }
})

import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { http, HttpResponse } from 'msw'
import { server } from '@/test/mocks/server'
import { ToolList } from './tool-list'

describe('ToolList', () => {
  beforeEach(() => {
    useUIStore.setState({ namespace: 'default', sidebarCollapsed: false, theme: 'light' })
    useAuthStore.setState({ token: 'test-token' })
  })

  it('loading state shows skeleton rows', () => {
    const { container } = render(<ToolList />)
    const skeletons = container.querySelectorAll('[class*="animate-pulse"], [data-slot="skeleton"]')
    expect(skeletons.length).toBeGreaterThan(0)
  })

  it('empty state shows "No tools found."', async () => {
    render(<ToolList />)
    await waitFor(() => {
      expect(screen.getByText('No tools found.')).toBeInTheDocument()
    })
  })

  it('permission-denied (403) shows an authorization error, not "No tools found."', async () => {
    server.use(
      http.get('/api/v1/tools', () =>
        HttpResponse.json({ error: { code: 403, message: 'not authorized' } }, { status: 403 }),
      ),
    )

    render(<ToolList />)
    await waitFor(() => {
      expect(screen.getByText('Not authorized to view tools')).toBeInTheDocument()
    })
    expect(screen.getByText(/read permission for tools \(not authorized\)/)).toBeInTheDocument()
    expect(screen.queryByText('No tools found.')).not.toBeInTheDocument()
    expect(screen.queryByText(/"code":403/)).not.toBeInTheDocument()
    expect(screen.queryByRole('table')).not.toBeInTheDocument()
    expect(screen.queryByRole('columnheader', { name: 'Name' })).not.toBeInTheDocument()
  })

  it('server-error (500) shows a load-failure error, not "No tools found."', async () => {
    server.use(
      http.get('/api/v1/tools', () =>
        HttpResponse.json({ error: { code: 500, message: 'internal server error' } }, { status: 500 }),
      ),
    )

    render(<ToolList />)
    await waitFor(() => {
      expect(screen.getByText('Could not load tools')).toBeInTheDocument()
    })
    expect(screen.getByText('internal server error')).toBeInTheDocument()
    expect(screen.queryByText('No tools found.')).not.toBeInTheDocument()
    expect(screen.queryByRole('table')).not.toBeInTheDocument()
  })

  it('populated table shows tools with correct data', async () => {
    server.use(
      http.get('/api/v1/tools', () =>
        HttpResponse.json({
          items: [
            { name: 'create_task', builtin: true, description: 'Create a task', available: true },
            { name: 'custom-tool', namespace: 'default', builtin: false, description: 'A custom tool', available: false, url: 'http://example.com' },
          ],
          metadata: {},
        })
      )
    )

    render(<ToolList />)
    await waitFor(() => {
      expect(screen.getByText('create_task')).toBeInTheDocument()
    })
    expect(screen.getByText('custom-tool')).toBeInTheDocument()
    expect(screen.getByText('Create a task')).toBeInTheDocument()
    expect(screen.getByText('A custom tool')).toBeInTheDocument()
    expect(screen.getByRole('heading', { name: 'Custom' })).toBeInTheDocument()
    expect(screen.getByRole('heading', { name: 'Built-in' })).toBeInTheDocument()
  })

  it('lists and counts the tools from every page', async () => {
    const custom = (name: string) => ({ name, namespace: 'default', builtin: false, description: name, available: true })
    server.use(
      http.get('/api/v1/tools', ({ request }) =>
        new URL(request.url).searchParams.get('continue') === 'next'
          ? HttpResponse.json({ items: [custom('last-tool')], metadata: {} })
          : HttpResponse.json({ items: [{ name: 'create_task', builtin: true }, custom('first-tool')], metadata: { continue: 'next' } }),
      ),
    )

    render(<ToolList />)
    expect(await screen.findByText('last-tool', { selector: 'a' })).toBeInTheDocument()
    expect(screen.getByText('first-tool', { selector: 'a' })).toBeInTheDocument()
    expect(screen.getByText('Tools', { selector: '[data-slot="stat"] span' }).parentElement).toHaveTextContent('3Tools')
  })

  it('built-in tools show "Built-in" badge', async () => {
    server.use(
      http.get('/api/v1/tools', () =>
        HttpResponse.json({
          items: [
            { name: 'create_task', builtin: true, description: 'Create a task', available: true },
          ],
          metadata: {},
        })
      )
    )

    render(<ToolList />)
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: 'Built-in' })).toBeInTheDocument()
    })
    expect(screen.queryByRole('heading', { name: 'Custom' })).not.toBeInTheDocument()
  })

  it('built-in tools report no availability status instead of a fixed "Available"', async () => {
    server.use(
      http.get('/api/v1/tools', () =>
        HttpResponse.json({
          items: [
            { name: 'web_search', builtin: true, description: 'Search the web' },
          ],
          metadata: {},
        })
      )
    )

    render(<ToolList />)
    await waitFor(() => {
      expect(screen.getByText('web_search')).toBeInTheDocument()
    })
    expect(screen.queryByText('Available')).not.toBeInTheDocument()
    expect(screen.getByTitle('Built-in tools have no availability check')).toBeInTheDocument()
  })

  it('exposes the full description of a truncated cell as a tooltip', async () => {
    const description = 'A very long description that the table truncates to a single line of text'
    server.use(
      http.get('/api/v1/tools', () =>
        HttpResponse.json({
          items: [{ name: 'long-tool', namespace: 'default', builtin: false, description, available: true }],
          metadata: {},
        })
      )
    )

    render(<ToolList />)
    await waitFor(() => {
      expect(screen.getByText(description)).toBeInTheDocument()
    })
    expect(screen.getByText(description)).toHaveAttribute('title', description)
    expect(screen.getByText(description)).toHaveClass('truncate', 'max-w-48', 'xl:max-w-xs')
    expect(screen.getByText(description)).not.toHaveClass('max-w-xs')
  })

  it('custom tools show "Custom" badge', async () => {
    server.use(
      http.get('/api/v1/tools', () =>
        HttpResponse.json({
          items: [
            { name: 'custom-tool', namespace: 'default', builtin: false, description: 'A custom tool', available: false },
          ],
          metadata: {},
        })
      )
    )

    render(<ToolList />)
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: 'Custom' })).toBeInTheDocument()
    })
    expect(screen.queryByRole('heading', { name: 'Built-in' })).not.toBeInTheDocument()
  })

  it('available tool shows "Available" status badge', async () => {
    server.use(
      http.get('/api/v1/tools', () =>
        HttpResponse.json({
          items: [
            { name: 'my-tool', builtin: false, description: 'desc', available: true },
          ],
          metadata: {},
        })
      )
    )

    render(<ToolList />)
    await waitFor(() => {
      expect(screen.getByText('Available')).toBeInTheDocument()
    })
  })

  it('unavailable tool shows "Unavailable" status badge', async () => {
    server.use(
      http.get('/api/v1/tools', () =>
        HttpResponse.json({
          items: [
            { name: 'my-tool', builtin: false, description: 'desc', available: false },
          ],
          metadata: {},
        })
      )
    )

    render(<ToolList />)
    await waitFor(() => {
      expect(screen.getByText('Unavailable')).toBeInTheDocument()
    })
  })
})
