import { describe, it, expect, beforeEach, vi } from 'vitest'
import { render, screen } from '@/test/test-utils'

vi.mock('zustand/middleware', () => ({ persist: (fn: unknown) => fn }))

let pathname = '/'
vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, ...props }: any) => <a href={to} {...props}>{children}</a>,
    useLocation: () => ({ pathname }),
  }
})

const approvals = vi.fn()
vi.mock('@/hooks/use-attention', () => ({ usePendingApprovals: () => approvals() }))

import { TabBar } from './tab-bar'

const pages = (total: number, ids: string[]) => ({ data: { pages: [{ total, items: ids.map((id) => ({ id })) }] }, isLoading: false })

describe('TabBar', () => {
  beforeEach(() => {
    pathname = '/'
    approvals.mockReturnValue(pages(0, []))
  })

  it('renders five links under a distinct label with the current route marked', () => {
    pathname = '/tasks/abc'
    render(<TabBar />)
    const nav = screen.getByRole('navigation', { name: 'Quick navigation' })
    expect(nav.querySelectorAll('a')).toHaveLength(5)
    expect(screen.getByRole('link', { name: 'Tasks' })).toHaveAttribute('aria-current', 'page')
    expect(screen.getByRole('link', { name: 'Home' })).not.toHaveAttribute('aria-current')
    expect(screen.getByRole('link', { name: 'Chat' })).toHaveAttribute('href', '/chat')
  })

  it('shows no pill with zero or loading approvals', () => {
    render(<TabBar />)
    expect(screen.queryByText(/pending/)).not.toBeInTheDocument()
    approvals.mockReturnValue({ data: undefined, isLoading: true })
    render(<TabBar />)
    expect(screen.queryByText(/pending/)).not.toBeInTheDocument()
  })

  it('hides the cached approval count after a failed refresh', () => {
    const cached = pages(5, ['a'])
    approvals.mockReturnValue(cached)
    const { rerender } = render(<TabBar />)
    expect(screen.getByText('5 pending')).toBeInTheDocument()

    approvals.mockReturnValue({ ...cached, isError: true })
    rerender(<TabBar />)
    expect(screen.queryByText('5 pending')).not.toBeInTheDocument()
    expect(screen.queryByText('5')).not.toBeInTheDocument()
  })

  it('shows the pending count on Approvals, preferring the server total', () => {
    approvals.mockReturnValue(pages(120, ['a', 'b']))
    render(<TabBar />)
    expect(screen.getByRole('link', { name: /Approvals\s*120 pending/ })).toBeInTheDocument()
    expect(screen.getByText('99+')).toBeInTheDocument()
  })
})
