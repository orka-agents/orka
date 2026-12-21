import { EmptyState } from '@/components/ui/empty-state'
import { MessageSquare, Wrench } from 'lucide-react'
import { cn } from '@/lib/utils'
import type { TranscriptMessage } from '@/schemas/session'

function parseTranscript(jsonl?: string): TranscriptMessage[] {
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

function formatToolContent(content: unknown): string {
  if (typeof content === 'string') return content
  return JSON.stringify(content, null, 2) ?? ''
}

function ToolDetails({ kind, name, id, content }: {
  kind: 'call' | 'result'
  name: string
  id?: string
  content: unknown
}) {
  return (
    <details className="rounded-md border border-border bg-well text-sm">
      <summary className="cursor-pointer px-3 py-2 font-medium">
        Tool {kind}: <span className="font-mono">{name}</span>
      </summary>
      <div className="space-y-2 border-t border-border p-3">
        {id && <div className="text-xs text-muted-foreground">Call ID: {id}</div>}
        <pre tabIndex={0} role="region" aria-label={`Tool ${kind} ${name}`} className="max-h-64 overflow-auto whitespace-pre-wrap break-words font-mono text-xs">
          {formatToolContent(content)}
        </pre>
      </div>
    </details>
  )
}

export function TranscriptViewer({ transcript }: { transcript?: string }) {
  const messages = parseTranscript(transcript)
  const toolNames = new Map<string, string>()

  if (messages.length === 0) {
    return <EmptyState icon={MessageSquare} headline="No messages in this session." />
  }

  return (
    <div className="flex flex-col gap-3.5 pt-1.5">
      {messages.map((msg, i) => {
        const toolCalls = Array.isArray(msg.toolCalls)
          ? msg.toolCalls.filter((call) => call && typeof call.id === 'string' && typeof call.name === 'string')
          : []
        for (const call of toolCalls) toolNames.set(call.id, call.name)
        const isTool = msg.role === 'tool'
        const isUser = msg.role === 'user'
        const hasCaption = msg.model || msg.inputTokens || msg.outputTokens

        return (
          <div key={i} className={cn('flex min-w-0 max-w-full flex-col gap-2 sm:max-w-[82%]', isUser ? 'self-end sm:max-w-[78%]' : 'self-stretch sm:self-start')}>
            {!isUser && toolCalls.length > 0 && (
              <div className="flex flex-wrap gap-1.5">
                {toolCalls.map((call, callIndex) => (
                  <span key={callIndex} className="inline-flex items-center gap-1.5 rounded-sm bg-well px-2 py-0.5 font-mono text-xs font-medium">
                    <Wrench aria-hidden="true" className="h-3 w-3" />
                    {call.name}
                  </span>
                ))}
              </div>
            )}
            <div
              data-slot="bubble"
              className={cn(
                'min-w-0 space-y-2 px-4 py-3 text-sm leading-normal',
                isUser
                  ? 'rounded-[12px_12px_2px_12px] bg-foreground text-background'
                  : 'rounded-[12px_12px_12px_2px] border border-border',
              )}
            >
              {isTool ? (
                <ToolDetails
                  kind="result"
                  name={msg.name || toolNames.get(msg.toolCallID ?? '') || msg.toolCallID || 'Unknown tool'}
                  id={msg.toolCallID}
                  content={msg.content}
                />
              ) : msg.content && (
                <pre className="whitespace-pre-wrap wrap-anywhere font-sans text-sm">{msg.content}</pre>
              )}
              {toolCalls.map((call, callIndex) => (
                <ToolDetails
                  key={callIndex}
                  kind="call"
                  name={call.name}
                  id={call.id}
                  content={typeof call.argumentsText === 'string' ? call.argumentsText : call.arguments}
                />
              ))}
            </div>
            {hasCaption && (
              <div className="flex flex-wrap gap-2 font-mono text-xs text-muted-foreground">
                {msg.model && <span>{msg.model}</span>}
                {msg.inputTokens !== undefined && <span>↑{msg.inputTokens}</span>}
                {msg.outputTokens !== undefined && <span>↓{msg.outputTokens}</span>}
              </div>
            )}
          </div>
        )
      })}
    </div>
  )
}
