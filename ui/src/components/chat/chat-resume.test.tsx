import { describe, it, expect, vi, beforeEach } from 'vitest'
import { http, HttpResponse } from 'msw'
import { server } from '@/test/mocks/server'

vi.mock('zustand/middleware', async () => {
  const actual = await vi.importActual('zustand/middleware')
  return { ...actual, persist: (fn: any) => fn }
})
vi.mock('sonner', () => ({ toast: { error: vi.fn() } }))

import { act, waitFor } from '@testing-library/react'
import { render } from '@/test/test-utils'
import { toast } from 'sonner'
import { useChatStore } from '@/stores/chat'
import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { ChatResume } from './chat-resume'

const transcript = [
  JSON.stringify({ role: 'user', content: 'hello' }),
  JSON.stringify({ role: 'assistant', content: 'hi' }),
].join('\n')

beforeEach(() => {
  vi.mocked(toast.error).mockClear()
  useUIStore.setState({ namespace: 'default' })
  useAuthStore.setState({ token: 'test-token' })
  useChatStore.setState({ messages: [], currentSessionId: null, isStreaming: false, turnEpoch: 0, activeNamespace: 'default' })
})

describe('ChatResume', () => {
  it('loads the transcript and keeps the session id', async () => {
    server.use(http.get('/api/v1/sessions/:id', ({ params }) => HttpResponse.json({ name: params.id, namespace: 'default', transcript })))
    const onDone = vi.fn()
    render(<ChatResume sessionId="chat-a" onDone={onDone} />)
    await waitFor(() => expect(onDone).toHaveBeenCalledTimes(1))
    const state = useChatStore.getState()
    expect(state.currentSessionId).toBe('chat-a')
    expect(state.messages.map((m) => [m.role, m.content])).toEqual([['user', 'hello'], ['assistant', 'hi']])
  })

  it('leaves an already open chat alone', () => {
    const local = [{ id: 'm1', role: 'user' as const, content: 'local copy', timestamp: '' }]
    useChatStore.setState({ messages: local, currentSessionId: 'chat-a' })
    const onDone = vi.fn()
    render(<ChatResume sessionId="chat-a" onDone={onDone} />)
    expect(useChatStore.getState().messages).toBe(local)
    expect(onDone).toHaveBeenCalledTimes(1)
  })

  it('refuses to switch away from a streaming reply', () => {
    useChatStore.setState({ currentSessionId: 'chat-b', isStreaming: true, turnEpoch: 3 })
    const onDone = vi.fn()
    render(<ChatResume sessionId="chat-a" onDone={onDone} />)
    expect(toast.error).toHaveBeenCalledWith('Wait for the current reply to finish before opening another chat.')
    expect(useChatStore.getState()).toMatchObject({ currentSessionId: 'chat-b', isStreaming: true, turnEpoch: 3 })
    expect(onDone).toHaveBeenCalledTimes(1)
  })

  it('retries in the newly selected namespace and ignores the old response', async () => {
    let releaseOld: () => void = () => {}
    const requests: string[] = []
    server.use(http.get('/api/v1/sessions/:id', async ({ params, request }) => {
      const target = new URL(request.url).searchParams.get('namespace') ?? ''
      requests.push(target)
      if (target === 'default') {
        await new Promise<void>((resolve) => { releaseOld = resolve })
        return HttpResponse.json({ name: params.id, namespace: target, transcript: JSON.stringify({ role: 'user', content: 'old namespace' }) })
      }
      return HttpResponse.json({ name: params.id, namespace: target, transcript: JSON.stringify({ role: 'user', content: 'new namespace' }) })
    }))
    const onDone = vi.fn()
    render(<ChatResume sessionId="chat-a" onDone={onDone} />)
    await waitFor(() => expect(requests).toContain('default'))
    act(() => useUIStore.setState({ namespace: 'other' }))
    await waitFor(() => expect(useChatStore.getState().messages[0]?.content).toBe('new namespace'))
    releaseOld()
    await new Promise((resolve) => setTimeout(resolve, 20))
    expect(requests).toEqual(['default', 'other'])
    expect(useChatStore.getState().currentSessionId).toBe('chat-a')
    expect(useChatStore.getState().messages[0]?.content).toBe('new namespace')
  })

  it('does not continue a session that runs through an agent Task', async () => {
    server.use(http.get('/api/v1/sessions/:id', ({ params }) => HttpResponse.json({ name: params.id, namespace: 'default', executionControl: { sessionUID: 'u1' } })))
    const onDone = vi.fn()
    render(<ChatResume sessionId="chat-task" onDone={onDone} />)
    await waitFor(() => expect(onDone).toHaveBeenCalledTimes(1))
    expect(toast.error).toHaveBeenCalledWith('"chat-task" runs through an agent Task and cannot be continued in chat.')
    expect(useChatStore.getState().currentSessionId).toBeNull()
  })

  it('reports a session that cannot be loaded', async () => {
    server.use(http.get('/api/v1/sessions/:id', () => HttpResponse.json({ error: 'not found' }, { status: 404 })))
    const onDone = vi.fn()
    render(<ChatResume sessionId="chat-gone" onDone={onDone} />)
    await waitFor(() => expect(onDone).toHaveBeenCalledTimes(1))
    expect(vi.mocked(toast.error).mock.calls[0][0]).toMatch(/^Could not open chat "chat-gone": /)
    expect(useChatStore.getState().currentSessionId).toBeNull()
  })
})
