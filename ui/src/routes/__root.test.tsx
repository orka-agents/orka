import { describe, it, expect, beforeEach, vi } from 'vitest'
import { act, fireEvent, render, screen } from '@/test/test-utils'

vi.mock('zustand/middleware', async () => {
  const actual = await vi.importActual('zustand/middleware')
  return { ...actual, persist: (fn: any) => fn }
})

const mockNavigate = vi.fn().mockResolvedValue(undefined)
let mockPathname = '/'
let mockSearchStr = ''

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    createRootRoute: (opts: any) => opts,
    Link: ({ children, to, ...props }: any) => <a href={to} {...props}>{children}</a>,
    useNavigate: () => mockNavigate,
    useLocation: () => ({
      pathname: mockPathname, searchStr: mockSearchStr, hash: window.location.hash.slice(1),
      href: mockPathname + mockSearchStr + window.location.hash,
    }),
    Outlet: () => <div data-testid="outlet" />,
  }
})

import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { captureHashToken, hasPendingHashToken, takeHashToken } from '@/lib/login-return'
import lightIcon from '@/assets/favicon-light.svg?inline'
import { Route } from './__root'

describe('__root route', () => {
  beforeEach(() => {
    mockNavigate.mockClear()
    mockPathname = '/'
    mockSearchStr = ''
    sessionStorage.clear()
    takeHashToken()
    useUIStore.setState({ namespace: 'default', sidebarCollapsed: false, theme: 'light' })
    useAuthStore.setState({ token: 'test-token' })
    Object.defineProperty(window, 'matchMedia', {
      writable: true,
      value: vi.fn().mockImplementation((query: string) => ({
        matches: false,
        media: query,
        onchange: null,
        addListener: vi.fn(),
        removeListener: vi.fn(),
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
        dispatchEvent: vi.fn(),
      })),
    })
  })

  it('exports a Route with a component', () => {
    expect(Route).toBeDefined()
    expect(Route.component).toBeDefined()
  })

  it('applies the system theme while the user follows it, and an explicit pick over it', () => {
    vi.mocked(window.matchMedia).mockImplementation((query: string) => ({
      matches: query === '(prefers-color-scheme: dark)',
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    }))
    const RootComponent = Route.component!
    useUIStore.setState({ theme: 'system' })
    const { unmount } = render(<RootComponent />)
    expect(document.documentElement.classList.contains('dark')).toBe(true)
    unmount()

    useUIStore.setState({ theme: 'light' })
    render(<RootComponent />)
    expect(document.documentElement.classList.contains('dark')).toBe(false)
  })

  it('switches the tab icon on the login page and follows the system when selected', () => {
    mockPathname = '/login'
    const icon = document.createElement('link')
    icon.id = 'app-icon'
    icon.rel = 'icon'
    document.head.append(icon)
    const RootComponent = Route.component!
    try {
      render(<RootComponent />)
      expect(icon).toHaveAttribute('href', lightIcon)
      act(() => useUIStore.getState().setTheme('dark'))
      expect(icon).toHaveAttribute('href', '/favicon.svg')
      act(() => useUIStore.getState().setTheme('system'))
      expect(icon).toHaveAttribute('href', lightIcon)
    } finally {
      icon.remove()
    }
  })

  it('renders layout when authenticated', () => {
    const RootComponent = Route.component!
    render(<RootComponent />)
    expect(screen.getByText('Home')).toBeInTheDocument()
    expect(screen.getByTestId('outlet')).toBeInTheDocument()
  })

  it('navigates to /login when no token and pathname is not /login', () => {
    useAuthStore.setState({ token: null })
    mockPathname = '/tasks'
    const RootComponent = Route.component!
    render(<RootComponent />)
    expect(mockNavigate).toHaveBeenCalledWith({ to: '/login' })
  })

  it('keeps a consent callback through sign-in', () => {
    useAuthStore.setState({ token: null })
    mockPathname = '/settings/connectors'
    mockSearchStr = '?status=pending&connection=github-1'
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-1#completion=one-time')
    const RootComponent = Route.component!
    render(<RootComponent />)
    expect(mockNavigate).toHaveBeenCalledWith({ to: '/login', hash: 'completion=one-time' })
    expect(sessionStorage.getItem('orka-login-return')).toBe('/settings/connectors?status=pending&connection=github-1')
    window.history.replaceState(null, '', '/')
  })

  it('sends a deep-link #token= to the login page without the token in the address', () => {
    useAuthStore.setState({ token: null })
    window.history.replaceState(null, '', '/monitors/example?tab=runs#token=deep-link-token')
    captureHashToken()
    mockPathname = '/monitors/example'
    mockSearchStr = '?tab=runs'
    const RootComponent = Route.component!
    render(<RootComponent />)
    expect(window.location.href).not.toContain('deep-link-token')
    expect(mockNavigate).toHaveBeenCalledWith({ to: '/login' })
    expect(sessionStorage.getItem('orka-login-return')).toBe('/monitors/example?tab=runs')
    window.history.replaceState(null, '', '/')
  })

  it('treats a captured #token= as a sign-in request over an existing token', () => {
    window.history.replaceState(null, '', '/tasks#token=new-token')
    captureHashToken()
    mockPathname = '/tasks'
    const RootComponent = Route.component!
    const { container } = render(<RootComponent />)
    expect(mockNavigate).toHaveBeenCalledWith({ to: '/login' })
    expect(container.querySelector('[data-testid="outlet"]')).not.toBeInTheDocument()
    window.history.replaceState(null, '', '/')
  })

  it('keeps a pending identity change in memory when the sign-in redirect needs a retry', async () => {
    window.history.replaceState(null, '', '/tasks#token=new-token')
    captureHashToken()
    mockPathname = '/tasks'
    mockNavigate.mockRejectedValueOnce(new Error('navigation failed'))
    const RootComponent = Route.component!
    render(<RootComponent />)
    const retry = await screen.findByRole('button', { name: /try again/i })
    expect(hasPendingHashToken()).toBe(true)
    expect(screen.queryByText('Dashboard')).not.toBeInTheDocument()
    fireEvent.click(retry)
    expect(mockNavigate).toHaveBeenCalledTimes(2)
    expect(mockNavigate).toHaveBeenLastCalledWith({ to: '/login' })
    expect(hasPendingHashToken()).toBe(true)
    window.history.replaceState(null, '', '/')
  })

  it('starts a new sign-in redirect after leaving a failed destination', async () => {
    useAuthStore.setState({ token: null })
    mockPathname = '/tasks'
    mockNavigate.mockRejectedValueOnce(new Error('navigation failed'))
    const RootComponent = Route.component!
    const { rerender } = render(<RootComponent />)
    await screen.findByRole('button', { name: /try again/i })
    mockPathname = '/agents'
    rerender(<RootComponent />)
    expect(mockNavigate).toHaveBeenCalledTimes(2)
    expect(sessionStorage.getItem('orka-login-return')).toBe('/agents')
    expect(screen.queryByRole('button', { name: /try again/i })).not.toBeInTheDocument()
  })

  it('renders Outlet on /login path without token', () => {
    useAuthStore.setState({ token: null })
    mockPathname = '/login'
    const RootComponent = Route.component!
    render(<RootComponent />)
    expect(screen.getByTestId('outlet')).toBeInTheDocument()
    expect(mockNavigate).not.toHaveBeenCalled()
  })

  it('renders null when no token and not on login path', () => {
    useAuthStore.setState({ token: null })
    mockPathname = '/tasks'
    const RootComponent = Route.component!
    const { container } = render(<RootComponent />)
    expect(container.querySelector('[data-testid="outlet"]')).not.toBeInTheDocument()
  })
})
