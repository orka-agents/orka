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
import { useUIStore } from '@/stores/ui'
import { HomeHero } from './home-hero'
import type { AttentionResponse } from '@/schemas/attention'
import type { Task } from '@/schemas/task'

function attention(total: number, counts: AttentionResponse['counts'] = {}): AttentionResponse {
  return {
    namespace: 'default', generatedAt: new Date().toISOString(), total, counts, incomplete: false,
    sources: { approvals: 'included', monitors: 'included' }, metadata: {}, items: [],
  }
}

const tasks: Task[] = [
  { metadata: { name: 'a', namespace: 'default', uid: 'a' }, spec: { type: 'container' }, status: { phase: 'Running' } },
  { metadata: { name: 'b', namespace: 'default', uid: 'b' }, spec: { type: 'container' }, status: { phase: 'Succeeded' } },
]

describe('HomeHero', () => {
  beforeEach(() => {
    useUIStore.setState({ namespace: 'default' })
    useChatStore.setState({ draft: '' })
    mockNavigate.mockClear()
  })

  it('says all clear and omits the artwork at zero', () => {
    const { container } = render(<HomeHero attention={attention(0)} tasks={tasks} />)
    expect(screen.getByRole('heading', { name: 'All clear.' })).toBeInTheDocument()
    expect(container.querySelector('[data-slot="home-hero-art"]')).toBeNull()
  })

  it('uses the singular for one item and shows the counts and artwork', () => {
    const { container } = render(<HomeHero attention={attention(1, { approval: 1 })} tasks={tasks} />)
    expect(screen.getByRole('heading', { name: 'One thing needs you.' })).toBeInTheDocument()
    expect(screen.getByText('1 approval')).toBeInTheDocument()
    expect(container.querySelector('[data-slot="home-hero-art"]')).not.toBeNull()
  })

  it('spells the number as a word up to twelve and as digits above', () => {
    render(<HomeHero attention={attention(3, { approval: 1, failed: 2 })} tasks={tasks} />)
    expect(screen.getByRole('heading', { name: 'Three things need you.' })).toBeInTheDocument()
    expect(screen.getByText('1 approval · 2 failed')).toBeInTheDocument()
  })

  it('switches to digits above twelve', () => {
    render(<HomeHero attention={attention(13, { failed: 13 })} tasks={tasks} />)
    expect(screen.getByRole('heading', { name: '13 things need you.' })).toBeInTheDocument()
  })

  it('still spells twelve', () => {
    render(<HomeHero attention={attention(12, { failed: 12 })} tasks={tasks} />)
    expect(screen.getByRole('heading', { name: 'Twelve things need you.' })).toBeInTheDocument()
  })

  it('shows the namespace and task count', () => {
    render(<HomeHero attention={attention(0)} tasks={tasks} />)
    expect(screen.getByText(/default · 2 tasks/)).toBeInTheDocument()
  })

  it('hands the text to the chat composer as a draft and opens chat', async () => {
    const user = userEvent.setup()
    render(<HomeHero attention={attention(0)} tasks={tasks} />)
    await user.type(screen.getByLabelText('Describe what you want done'), '  summarise the incident{enter}')
    expect(useChatStore.getState().draft).toBe('summarise the incident')
    expect(mockNavigate).toHaveBeenCalledWith({ to: '/chat' })
  })

  it('does nothing for empty or blank text', async () => {
    const user = userEvent.setup()
    render(<HomeHero attention={attention(2, { failed: 2 })} tasks={tasks} />)
    await user.click(screen.getByRole('button', { name: /Hand it off/ }))
    await user.type(screen.getByLabelText('Describe what you want done'), '   {enter}')
    expect(useChatStore.getState().draft).toBe('')
    expect(mockNavigate).not.toHaveBeenCalled()
  })

  it('links the shortcuts to the create page with the type preselected', () => {
    render(<HomeHero attention={attention(0)} tasks={tasks} />)
    expect(screen.getByRole('link', { name: 'Ask a model' })).toHaveAttribute('href', '/tasks/new?type=ai')
    expect(screen.getByRole('link', { name: 'Run a coding agent' })).toHaveAttribute('href', '/tasks/new?type=agent')
    expect(screen.getByRole('link', { name: 'Run a command' })).toHaveAttribute('href', '/tasks/new?type=container')
    expect(screen.queryByText('Write the Task YAML yourself')).toBeNull()
  })
})
