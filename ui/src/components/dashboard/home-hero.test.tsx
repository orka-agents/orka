import { describe, it, expect, beforeEach, vi } from 'vitest'
import userEvent from '@testing-library/user-event'
import { render, screen } from '@/test/test-utils'

const mockNavigate = vi.fn()

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    useNavigate: () => mockNavigate,
    Link: ({ children, to, search, ...props }: any) => (
      <a href={`${to}${search ? `?type=${search.type}` : ''}`} {...props}>{children}</a>
    ),
  }
})

import { useChatStore } from '@/stores/chat'
import { HandOff } from './home-hero'

describe('HandOff', () => {
  beforeEach(() => {
    useChatStore.setState({ draft: '' })
    mockNavigate.mockClear()
  })

  it('hands the text to the chat composer as a draft and opens chat', async () => {
    const user = userEvent.setup()
    render(<HandOff />)
    await user.type(screen.getByLabelText('Describe what you want done'), '  summarise the incident{enter}')
    expect(useChatStore.getState().draft).toBe('summarise the incident')
    expect(mockNavigate).toHaveBeenCalledWith({ to: '/chat' })
  })

  it('does nothing for empty or blank text', async () => {
    const user = userEvent.setup()
    render(<HandOff />)
    await user.click(screen.getByRole('button', { name: /Hand it off/ }))
    await user.type(screen.getByLabelText('Describe what you want done'), '   {enter}')
    expect(useChatStore.getState().draft).toBe('')
    expect(mockNavigate).not.toHaveBeenCalled()
  })

  it('links the shortcuts to the create page with the type preselected', () => {
    render(<HandOff />)
    expect(screen.getByRole('link', { name: 'Ask a model' })).toHaveAttribute('href', '/tasks/new?type=ai')
    expect(screen.getByRole('link', { name: 'Run a coding agent' })).toHaveAttribute('href', '/tasks/new?type=agent')
    expect(screen.getByRole('link', { name: 'Run a command' })).toHaveAttribute('href', '/tasks/new?type=container')
  })
})
