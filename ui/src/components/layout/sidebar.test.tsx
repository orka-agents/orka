import { describe, it, expect, beforeEach, vi } from 'vitest'
import { render, screen, waitFor } from '@/test/test-utils'
import { http, HttpResponse } from 'msw'
import { server } from '@/test/mocks/server'
import userEvent from '@testing-library/user-event'
import { act } from '@testing-library/react'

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
import { Sidebar } from './sidebar'

describe('Sidebar', () => {
  beforeEach(() => {
    useUIStore.setState({ sidebarCollapsed: false, mobileSidebarOpen: false, theme: 'light', namespace: 'default' })
    useAuthStore.setState({ token: 'test-token' })
  })

  it('renders every nav item under its group', () => {
    render(<Sidebar />)
    expect(screen.getByText('Home')).toBeInTheDocument()
    expect(screen.getByText('Work')).toBeInTheDocument()
    expect(screen.getByText('Automate')).toBeInTheDocument()
    expect(screen.getByText('Platform')).toBeInTheDocument()
    expect(screen.getByText('Chat')).toBeInTheDocument()
    expect(screen.getByText('Tasks')).toBeInTheDocument()
    expect(screen.getByText('Sessions')).toBeInTheDocument()
    expect(screen.getByText('Runtimes')).toBeInTheDocument()
    expect(screen.getByText('Agents')).toBeInTheDocument()
    expect(screen.getByText('Tools')).toBeInTheDocument()
  })

  it('hides Connectors once the server says connectors are disabled', async () => {
    server.use(http.get('/api/v1/chat/config', () => HttpResponse.json({
      enabled: true, provider: 'p', model: 'm', maxIterations: 1, maxDuration: '1m', maxTasksPerTurn: 1, maxConcurrent: 1, availableTools: [], connectorsEnabled: false,
    })))
    render(<Sidebar />)
    await waitFor(() => expect(screen.queryByText('Connectors')).not.toBeInTheDocument())
    expect(screen.getByText('Tools')).toBeInTheDocument()
  })

  it('asks the connectors API when chat is off and hides Connectors on 501', async () => {
    server.use(
      http.get('/api/v1/chat/config', () => HttpResponse.json({ error: 'not found' }, { status: 404 })),
      http.get('/api/v1/connectors', () => HttpResponse.json({ error: 'connectors are not enabled on this controller' }, { status: 501 })),
    )
    render(<Sidebar />)
    await waitFor(() => expect(screen.queryByText('Connectors')).not.toBeInTheDocument())
  })

  it('keeps Connectors when chat is off but connectors answer', async () => {
    let probed = false
    server.use(
      http.get('/api/v1/chat/config', () => HttpResponse.json({ error: 'not found' }, { status: 404 })),
      http.get('/api/v1/connectors', () => { probed = true; return HttpResponse.json({ items: [] }) }),
    )
    render(<Sidebar />)
    await waitFor(() => expect(probed).toBe(true))
    expect(screen.getByText('Connectors')).toBeInTheDocument()
  })

  it('active nav item has correct styling', () => {
    render(<Sidebar />)
    const homeLink = screen.getByText('Home').closest('a')
    expect(homeLink).toHaveAttribute('aria-current', 'page')
    expect(homeLink?.className).toContain('bg-well font-bold text-foreground')
    const tasksLink = screen.getByText('Tasks').closest('a')
    expect(tasksLink).not.toHaveAttribute('aria-current')
    expect(tasksLink?.className).not.toContain('bg-well font-bold')
    expect(tasksLink?.className).toContain('text-muted-foreground')
  })

  it('collapsed sidebar hides labels', () => {
    useUIStore.setState({ sidebarCollapsed: true })
    render(<Sidebar />)
    expect(screen.queryByText('Home')).not.toBeInTheDocument()
    expect(screen.queryByText('Chat')).not.toBeInTheDocument()
    expect(screen.queryByText('Tasks')).not.toBeInTheDocument()
  })

  it('collapsed navigation links keep an accessible name', () => {
    useUIStore.setState({ sidebarCollapsed: true })
    render(<Sidebar />)
    expect(screen.getByRole('link', { name: 'Tasks' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Home' })).toHaveAttribute('title', 'Home')
  })

  it('toggle button collapses sidebar', async () => {
    const user = userEvent.setup()
    render(<Sidebar />)
    expect(screen.getByText('Home')).toBeInTheDocument()
    const toggleButton = screen.getByRole('button', { name: /collapse sidebar/i })
    await user.click(toggleButton)
    expect(useUIStore.getState().sidebarCollapsed).toBe(true)
  })

  it('is hidden below the md breakpoint until opened as an overlay drawer', async () => {
    const original = window.matchMedia
    window.matchMedia = vi.fn().mockImplementation((query: string) => ({
      matches: query === '(max-width: 767px)',
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    })) as unknown as typeof window.matchMedia
    try {
      const user = userEvent.setup()
      const opener = document.createElement('button')
      document.body.appendChild(opener)
      render(<Sidebar />)
      expect(screen.queryByRole('complementary')).not.toBeInTheDocument()
      expect(screen.queryByRole('link', { name: 'Tasks' })).not.toBeInTheDocument()
      expect(useUIStore.getState().sidebarCollapsed).toBe(false)
      expect(screen.queryByTestId('sidebar-backdrop')).not.toBeInTheDocument()

      const open = () => {
        opener.focus()
        act(() => useUIStore.getState().setMobileSidebarOpen(true))
      }
      open()
      const drawer = screen.getByRole('dialog', { name: 'Navigation' })
      expect(drawer.className).toContain('max-md:fixed')
      expect(drawer).toHaveAttribute('aria-modal', 'true')
      expect(drawer.contains(document.activeElement)).toBe(true)
      expect(screen.getByTestId('sidebar-backdrop')).toBeInTheDocument()
      expect(useUIStore.getState().sidebarCollapsed).toBe(false)
      expect(screen.queryByRole('button', { name: /collapse sidebar/i })).not.toBeInTheDocument()

      const links = screen.getAllByRole('link')
      const namespace = screen.getByRole('combobox', { name: 'Namespace' })
      namespace.focus()
      await user.tab()
      expect(drawer.contains(document.activeElement)).toBe(true)
      expect(document.activeElement).toBe(links[0])
      await user.tab({ shift: true })
      expect(document.activeElement).toBe(namespace)

      await user.keyboard('{Escape}')
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
      expect(document.activeElement).toBe(opener)

      open()
      await user.click(screen.getByText('Tasks'))
      expect(useUIStore.getState().mobileSidebarOpen).toBe(false)
      expect(screen.queryByTestId('sidebar-backdrop')).not.toBeInTheDocument()

      open()
      await user.click(screen.getByTestId('sidebar-backdrop'))
      expect(useUIStore.getState().mobileSidebarOpen).toBe(false)
      expect(useUIStore.getState().sidebarCollapsed).toBe(false)
      opener.remove()
    } finally {
      window.matchMedia = original
    }
  })

  it('shows the namespace picker at the foot of the sidebar', () => {
    render(<Sidebar />)
    expect(screen.getByRole('combobox', { name: 'Namespace' })).toHaveTextContent('default')
  })

  it('collapse toggle exposes an accessible name reflecting its state', () => {
    useUIStore.setState({ sidebarCollapsed: true })
    render(<Sidebar />)
    expect(
      screen.getByRole('button', { name: /expand sidebar/i }),
    ).toBeInTheDocument()
  })
})
