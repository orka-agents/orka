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

  it('opens the mobile navigation drawer from the menu button', async () => {
    const user = userEvent.setup()
    render(<Header />)
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    expect(useUIStore.getState().mobileSidebarOpen).toBe(true)
  })

  it('exposes accessible names on the icon-only theme + logout buttons', () => {
    render(<Header />)
    expect(screen.getByRole('button', { name: 'Theme: Light' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /log out/i })).toBeInTheDocument()
  })

  it('offers System, Light and Dark, and records the pick', async () => {
    const user = userEvent.setup()
    useUIStore.setState({ theme: 'system' })
    render(<Header />)
    await user.click(screen.getByRole('button', { name: 'Theme: System' }))
    const options = await screen.findAllByRole('menuitemradio')
    expect(options.map((option) => option.textContent)).toEqual(['System', 'Light', 'Dark'])
    expect(screen.getByRole('menuitemradio', { name: 'System' })).toHaveAttribute('aria-checked', 'true')

    await user.click(screen.getByRole('menuitemradio', { name: 'Dark' }))
    expect(useUIStore.getState().theme).toBe('dark')
    expect(screen.getByRole('button', { name: 'Theme: Dark' })).toBeInTheDocument()
  })

  it('shows the notifications bell before the theme menu', () => {
    render(<Header />)
    const bell = screen.getByRole('button', { name: 'Notifications' })
    const theme = screen.getByRole('button', { name: 'Theme: Light' })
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
