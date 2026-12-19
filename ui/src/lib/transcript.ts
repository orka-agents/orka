import { generateMessageId } from '@/stores/chat'
import type { ChatMessage } from '@/schemas/chat'
import type { TranscriptMessage } from '@/schemas/session'

export const CHAT_SESSION_PREFIX = 'chat-'
const SERVER_PROMPT_PREFIX = '[System: '

export function isChatSession(name: string): boolean {
  return name.startsWith(CHAT_SESSION_PREFIX)
}

export function parseTranscript(jsonl?: string): TranscriptMessage[] {
  if (!jsonl) return []
  return jsonl
    .split('\n')
    .filter(Boolean)
    .flatMap((line) => {
      try {
        const parsed: unknown = JSON.parse(line)
        return parsed && typeof parsed === 'object' ? [parsed as TranscriptMessage] : []
      } catch {
        return []
      }
    })
}

function parseToolResult(content: unknown): unknown {
  if (typeof content !== 'string') return content
  try {
    return JSON.parse(content)
  } catch {
    return content
  }
}

function succeeded(result: unknown): boolean {
  return Boolean(result && typeof result === 'object' && (result as Record<string, unknown>).success === true)
}

export function chatMessagesFromTranscript(jsonl: string | undefined): ChatMessage[] {
  return parseTranscript(jsonl).flatMap((msg): ChatMessage[] => {
    const timestamp = typeof msg.ts === 'string' ? msg.ts : ''
    const content = typeof msg.content === 'string' ? msg.content : ''
    if (msg.role === 'user') {
      return content && !content.startsWith(SERVER_PROMPT_PREFIX) ? [{ id: generateMessageId(), role: 'user', content, timestamp }] : []
    }
    if (msg.role === 'assistant') {
      const text: ChatMessage[] = content
        ? [{ id: generateMessageId(), role: 'assistant', content, timestamp, ...(msg.model ? { model: msg.model } : {}) }]
        : []
      const calls: ChatMessage[] = (Array.isArray(msg.toolCalls) ? msg.toolCalls : [])
        .filter((call) => call && typeof call.id === 'string' && typeof call.name === 'string')
        .map((call) => ({
          id: generateMessageId(),
          role: 'tool_call',
          content: call.name,
          timestamp,
          toolCallId: call.id,
          toolName: call.name,
          toolArgs: call.arguments,
        }))
      return [...text, ...calls]
    }
    if (msg.role === 'tool' && typeof msg.toolCallID === 'string') {
      const name = typeof msg.name === 'string' && msg.name ? msg.name : 'tool'
      const result = parseToolResult(msg.content)
      return [{
        id: generateMessageId(),
        role: 'tool_result',
        content: name,
        timestamp,
        toolCallId: msg.toolCallID,
        toolName: name,
        toolResult: result,
        toolSuccess: succeeded(result),
      }]
    }
    return []
  })
}
