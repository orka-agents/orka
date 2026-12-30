import { describe, it, expect, beforeEach, vi } from 'vitest'
import { render, screen } from '@/test/test-utils'
import { act } from '@testing-library/react'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

const location = vi.hoisted(() => ({ current: { pathname: '/', searchStr: '' } }))

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, ...props }: any) => <a href={to} {...props}>{children}</a>,
    useNavigate: () => vi.fn(),
    useLocation: () => location.current,
    Outlet: () => <div data-testid="outlet" />,
  }
})

vi.mock('@/hooks/use-attention', () => ({
  usePendingApprovals: () => ({ data: undefined, isLoading: true }),
  useAttention: () => ({ data: undefined, isLoading: true }),
}))

import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { RootLayout } from './root-layout'

describe('RootLayout', () => {
  beforeEach(() => {
    useUIStore.setState({ sidebarCollapsed: false, theme: 'light', namespace: 'default' })
    useAuthStore.setState({ token: 'test-token' })
    location.current = { pathname: '/', searchStr: '' }
  })

  it('contains sidebar, header, and main content area', () => {
    render(<RootLayout />)
    expect(screen.getByText('Home')).toBeInTheDocument()
    expect(screen.getByRole('banner')).toBeInTheDocument()
    expect(screen.getByRole('combobox', { name: 'Namespace' })).toHaveTextContent('default')
    expect(screen.getByTestId('outlet')).toBeInTheDocument()
  })

  it('positions main so sr-only text in horizontal scrollers cannot widen the page', () => {
    render(<RootLayout />)
    expect(screen.getByRole('main')).toHaveClass('relative')
  })

  it('starts a new page at the top but keeps the position when only the tab changes', () => {
    location.current = { pathname: '/tasks', searchStr: '' }
    const { rerender } = render(<RootLayout />)
    screen.getByRole('main').scrollTop = 900

    location.current = { pathname: '/tasks/build-1', searchStr: '' }
    rerender(<RootLayout />)
    expect(screen.getByRole('main').scrollTop).toBe(0)

    screen.getByRole('main').scrollTop = 300
    location.current = { pathname: '/tasks/build-1', searchStr: '?tab=logs' }
    rerender(<RootLayout />)
    expect(screen.getByRole('main').scrollTop).toBe(300)
  })

  it('makes the page content inert while the mobile navigation drawer is open', () => {
    const original = window.matchMedia
    window.matchMedia = vi.fn().mockImplementation((query: string) => ({
      matches: query === '(max-width: 767px)',
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    })) as unknown as typeof window.matchMedia
    try {
      render(<RootLayout />)
      expect(screen.getByTestId('page-content')).not.toHaveAttribute('inert')
      act(() => useUIStore.setState({ mobileSidebarOpen: true }))
      expect(screen.getByTestId('page-content')).toHaveAttribute('inert')
      act(() => useUIStore.setState({ mobileSidebarOpen: false }))
      expect(screen.getByTestId('page-content')).not.toHaveAttribute('inert')
    } finally {
      window.matchMedia = original
    }
  })

  it('adds the quick navigation bar and bottom padding on phones only', () => {
    const original = window.matchMedia
    const mock = (mobile: boolean) => {
      window.matchMedia = vi.fn().mockImplementation((query: string) => ({
        matches: mobile && query === '(max-width: 767px)',
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
      })) as unknown as typeof window.matchMedia
    }
    try {
      mock(false)
      const wide = render(<RootLayout />)
      expect(screen.queryByRole('navigation', { name: 'Quick navigation' })).not.toBeInTheDocument()
      wide.unmount()
      mock(true)
      render(<RootLayout />)
      expect(screen.getByRole('navigation', { name: 'Quick navigation' })).toBeInTheDocument()
      expect(screen.getByRole('main').className).toContain('safe-area-inset-bottom')
      act(() => useUIStore.setState({ mobileSidebarOpen: true }))
      expect(screen.queryByRole('navigation', { name: 'Quick navigation' })).not.toBeInTheDocument()
    } finally {
      window.matchMedia = original
    }
  })
})
