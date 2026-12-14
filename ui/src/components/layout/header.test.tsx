import { describe, it, expect, beforeAll, beforeEach, vi } from 'vitest'
import { render, screen } from '@/test/test-utils'
import userEvent from '@testing-library/user-event'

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
import { Header } from './header'

describe('Header', () => {
  beforeAll(() => {
    if (!HTMLElement.prototype.hasPointerCapture) HTMLElement.prototype.hasPointerCapture = () => false
    if (!HTMLElement.prototype.setPointerCapture) HTMLElement.prototype.setPointerCapture = () => {}
    if (!HTMLElement.prototype.releasePointerCapture) HTMLElement.prototype.releasePointerCapture = () => {}
    if (!HTMLElement.prototype.scrollIntoView) HTMLElement.prototype.scrollIntoView = () => {}
  })

  beforeEach(() => {
    useUIStore.setState({ sidebarCollapsed: false, mobileSidebarOpen: false, theme: 'light' })
    useAuthStore.setState({ token: 'test-token' })
  })

  it('shows the logo linking home and no namespace selector', () => {
    render(<Header />)
    expect(screen.getByRole('link', { name: 'Orka' })).toHaveAttribute('href', '/')
    expect(screen.queryByRole('combobox', { name: 'Namespace' })).not.toBeInTheDocument()
  })

  it('collapses and expands the sidebar from the header with click or keyboard', async () => {
    const user = userEvent.setup()
    render(<Header />)
    const toggle = screen.getByRole('button', { name: 'Collapse sidebar', expanded: true })
    await user.click(toggle)
    expect(useUIStore.getState().sidebarCollapsed).toBe(true)
    expect(screen.getByRole('button', { name: 'Expand sidebar', expanded: false })).toHaveFocus()
    await user.keyboard('{Enter}')
    expect(useUIStore.getState().sidebarCollapsed).toBe(false)
    expect(toggle).toHaveAccessibleName('Collapse sidebar')
    expect(useUIStore.getState().mobileSidebarOpen).toBe(false)
  })

  it('opens the mobile navigation drawer from the menu button', async () => {
    const user = userEvent.setup()
    render(<Header />)
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    expect(useUIStore.getState().mobileSidebarOpen).toBe(true)
  })

  it('exposes accessible names on the icon-only theme + logout buttons', () => {
    render(<Header />)
    expect(screen.getByRole('button', { name: 'Switch to dark mode' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /log out/i })).toBeInTheDocument()
  })

  it('switches modes with one click and supports the keyboard without opening a menu', async () => {
    const user = userEvent.setup()
    render(<Header />)
    await user.click(screen.getByRole('button', { name: 'Switch to dark mode' }))
    expect(useUIStore.getState().theme).toBe('dark')
    expect(screen.queryByRole('menu')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Switch to light mode' })).toHaveFocus()
    await user.keyboard('{Enter}')
    expect(useUIStore.getState().theme).toBe('light')
  })

  it('switches away from the displayed system theme on the first click', async () => {
    const user = userEvent.setup()
    useUIStore.setState({ theme: 'system' })
    render(<Header />)
    const toggle = screen.getByRole('button', { name: /Switch to (light|dark) mode/ })
    const next = toggle.getAttribute('aria-label')?.includes('light') ? 'light' : 'dark'
    await user.click(toggle)
    expect(useUIStore.getState().theme).toBe(next)
  })

  it('offers System, Light and Dark, and records the pick', async () => {
    const user = userEvent.setup()
    useUIStore.setState({ theme: 'system' })
    render(<Header />)
    await user.click(screen.getByRole('button', { name: 'Theme options, current preference System' }))
    const options = await screen.findAllByRole('menuitemradio')
    expect(options.map((option) => option.textContent)).toEqual(['System', 'Light', 'Dark'])
    expect(screen.getByRole('menuitemradio', { name: 'System' })).toHaveAttribute('aria-checked', 'true')

    await user.click(screen.getByRole('menuitemradio', { name: 'Dark' }))
    expect(useUIStore.getState().theme).toBe('dark')
    expect(screen.getByRole('button', { name: 'Switch to light mode' })).toBeInTheDocument()
  })

  it('shows the notifications bell before the theme menu', () => {
    render(<Header />)
    const bell = screen.getByRole('button', { name: 'Notifications' })
    const theme = screen.getByRole('button', { name: 'Switch to dark mode' })
    expect(bell.compareDocumentPosition(theme) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  })

  it('opens the command palette from the search button and the keyboard shortcut, returning focus on close', async () => {
    const user = userEvent.setup()
    render(<Header />)
    const trigger = screen.getByRole('button', { name: 'Search tasks, agents and commands' })
    await user.click(trigger)
    expect(await screen.findByRole('combobox')).toHaveFocus()
    await user.keyboard('{Escape}')
    expect(screen.queryByRole('combobox')).not.toBeInTheDocument()
    expect(trigger).toHaveFocus()

    await user.keyboard('{Control>}k{/Control}')
    expect(await screen.findByRole('combobox')).toBeInTheDocument()
  })

  it('logout button calls clearToken on auth store', async () => {
    const user = userEvent.setup()
    render(<Header />)
    await user.click(screen.getByRole('button', { name: /log out/i }))
    expect(useAuthStore.getState().token).toBeNull()
  })
})
