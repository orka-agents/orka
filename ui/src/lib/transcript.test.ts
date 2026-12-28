import { describe, it, expect } from 'vitest'
import { chatMessagesFromTranscript, isChatSession } from './transcript'

const line = (value: unknown) => JSON.stringify(value)

describe('chatMessagesFromTranscript', () => {
  it('rebuilds user, assistant and tool messages in order', () => {
    const transcript = [
      line({ role: 'system', content: 'be brief', ts: '2026-01-01T00:00:00Z' }),
      line({ role: 'user', content: 'list tasks', ts: '2026-01-01T00:00:01Z' }),
      line({ role: 'assistant', content: '', toolCalls: [{ id: 'c1', name: 'list_tasks', arguments: { limit: 5 } }] }),
      line({ role: 'tool', name: 'list_tasks', toolCallID: 'c1', content: '{"success":true,"data":[]}' }),
      line({ role: 'tool', name: 'broken', toolCallID: 'c2', content: 'not json' }),
      line({ role: 'user', content: '[System: Progress check — summarize what you\'ve done so far and what remains.]' }),
      line({ role: 'assistant', content: 'No tasks.', model: 'gpt-x' }),
      'not json',
    ].join('\n')

    const messages = chatMessagesFromTranscript(transcript)

    expect(messages.map((m) => m.role)).toEqual(['user', 'tool_call', 'tool_result', 'tool_result', 'assistant'])
    expect(messages[0]).toMatchObject({ content: 'list tasks', timestamp: '2026-01-01T00:00:01Z' })
    expect(messages[1]).toMatchObject({ toolCallId: 'c1', toolName: 'list_tasks', toolArgs: { limit: 5 } })
    expect(messages[2]).toMatchObject({ toolCallId: 'c1', toolResult: { success: true, data: [] }, toolSuccess: true })
    expect(messages[3]).toMatchObject({ toolName: 'broken', toolResult: 'not json', toolSuccess: false })
    expect(messages[4]).toMatchObject({ content: 'No tasks.', model: 'gpt-x' })
    expect(new Set(messages.map((m) => m.id)).size).toBe(messages.length)
  })

  it('returns nothing for an empty transcript', () => {
    expect(chatMessagesFromTranscript(undefined)).toEqual([])
  })
})

describe('isChatSession', () => {
  it('matches only dashboard chat sessions', () => {
    expect(isChatSession('chat-23fabd3d')).toBe(true)
    expect(isChatSession('slack-incidents-c7f3e1')).toBe(false)
  })
})
