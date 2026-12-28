import { describe, it, expect, vi, beforeEach } from 'vitest'
import { fireEvent } from '@testing-library/react'

const sessions = { current: undefined as { items: Array<Record<string, unknown>> } | undefined }
vi.mock('@/hooks/use-sessions', () => ({
  useSessionListAll: () => ({ data: sessions.current }),
}))
vi.mock('@tanstack/react-router', () => ({
  Link: ({ to, search, children, ...rest }: any) => (
    <a href={search ? `${to}?${new URLSearchParams(search)}` : to} {...rest}>{children}</a>
  ),
}))

import { render, screen } from '@/test/test-utils'
import { ChatRecent } from './chat-recent'

beforeEach(() => {
  sessions.current = undefined
})

describe('ChatRecent', () => {
  it('renders nothing when there are no chat sessions', () => {
    sessions.current = { items: [{ name: 'slack-incidents-c7f3e1', namespace: 'default' }] }
    const { container } = render(<ChatRecent onNewChat={vi.fn()} />)
    expect(container).toBeEmptyDOMElement()
  })

  it('lists only chat sessions, newest first, linking to continue them in chat', () => {
    sessions.current = {
      items: [
        { name: 'github-pr-1479-a3e8d2', namespace: 'default', updatedAt: '2026-12-10T10:00:00Z' },
        { name: 'chat-old', namespace: 'default', messageCount: '1', updatedAt: '2026-12-01T10:00:00Z' },
        { name: 'chat-new', namespace: 'default', messageCount: '6', updatedAt: '2026-12-09T10:00:00Z', activeTask: 't-1' },
      ],
    }
    render(<ChatRecent onNewChat={vi.fn()} />)
    const links = screen.getAllByRole('link')
    expect(links.map((l) => l.getAttribute('href'))).toEqual(['/chat?session=chat-new', '/chat?session=chat-old'])
    expect(screen.getByText(/6 messages/)).toBeInTheDocument()
    expect(screen.getByText(/1 message ·/)).toBeInTheDocument()
    expect(screen.getByText('Task running')).toBeInTheDocument()
  })

  it('calls onNewChat from the New chat button and toggles the mobile section', () => {
    sessions.current = { items: [{ name: 'chat-a', namespace: 'default' }] }
    const onNewChat = vi.fn()
    render(<ChatRecent onNewChat={onNewChat} />)
    fireEvent.click(screen.getByRole('button', { name: 'New chat' }))
    expect(onNewChat).toHaveBeenCalledTimes(1)
    const toggle = screen.getByRole('button', { name: 'Recent' })
    expect(toggle).toHaveAttribute('aria-expanded', 'false')
    fireEvent.click(toggle)
    expect(toggle).toHaveAttribute('aria-expanded', 'true')
  })

  it('limits to eight sessions', () => {
    const items = Array.from({ length: 12 }, (_, i) => ({ name: `chat-${i}`, namespace: 'default' }))
    sessions.current = { items }
    render(<ChatRecent onNewChat={vi.fn()} />)
    expect(screen.getAllByRole('link')).toHaveLength(8)
  })
})
