import { describe, it, expect, beforeEach } from 'vitest'
import { fireEvent } from '@testing-library/react'
import { render, screen } from '@/test/test-utils'
import { ChatSuggestions } from './chat-suggestions'
import { useChatStore } from '@/stores/chat'

beforeEach(() => {
  useChatStore.setState({ draft: '', messages: [] })
})

describe('ChatSuggestions', () => {
  it('renders four labelled prompt buttons', () => {
    render(<ChatSuggestions />)
    expect(screen.getAllByRole('button')).toHaveLength(4)
    expect(screen.getByText('Look into failures')).toBeInTheDocument()
  })

  it('puts the prompt in the draft without sending', () => {
    render(<ChatSuggestions />)
    fireEvent.click(screen.getByRole('button', { name: /Build something new/ }))
    expect(useChatStore.getState().draft).toBe('Create an agent that triages new GitHub issues')
    expect(useChatStore.getState().messages).toHaveLength(0)
  })

  it('replaces an earlier draft when another card is clicked', () => {
    render(<ChatSuggestions />)
    fireEvent.click(screen.getByRole('button', { name: /See what/ }))
    fireEvent.click(screen.getByRole('button', { name: /Check what needs you/ }))
    expect(useChatStore.getState().draft).toBe('What needs my attention?')
  })
})
