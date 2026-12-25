import { memo, useId, useState } from 'react'
import { ChevronRight, GitFork } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { SeverityIcon } from './severity-icon'
import {
  executionEventCategory,
  EXECUTION_EVENT_CATEGORY_LABELS,
  isTruncated,
} from '@/lib/execution-events'
import type { ExecutionEvent } from '@/schemas/execution-event'

const timeFormat = new Intl.DateTimeFormat(undefined, { hour: 'numeric', minute: 'numeric', second: 'numeric', hour12: false })

function formatTime(ts?: string): string {
  if (!ts) return ''
  const d = new Date(ts)
  if (Number.isNaN(d.getTime())) return ''
  return timeFormat.format(d) + '.' + String(d.getMilliseconds()).padStart(3, '0')
}

function stringifyContent(event: ExecutionEvent): string | null {
  if (event.content === undefined || event.content === null) return null
  try {
    return JSON.stringify(event.content, null, 2)
  } catch {
    return null
  }
}

function TruncationMarkers({ event }: { event: ExecutionEvent }) {
  const t = event.truncation
  if (!t || !isTruncated(event)) return null
  const parts: string[] = []
  if (t.summaryTruncated) parts.push(`summary truncated${t.summaryOriginalChars ? ` (${t.summaryOriginalChars} chars)` : ''}`)
  if (t.contentTextTruncated) parts.push(`text truncated${t.contentTextOriginalChars ? ` (${t.contentTextOriginalChars} chars)` : ''}`)
  if (t.contentJsonTruncated) parts.push(`payload truncated${t.contentJsonOriginalBytes ? ` (${t.contentJsonOriginalBytes} bytes)` : ''}`)
  return (
    <Badge variant="outline" className="border-status-pending/50 text-status-pending" title={parts.join('; ')}>
      truncated
    </Badge>
  )
}

export interface EventRowProps {
  event: ExecutionEvent
  showTask?: boolean
  taskLink?: (taskName: string) => React.ReactNode
  onFork?: (event: ExecutionEvent) => void
  onCopy?: (event: ExecutionEvent) => void
}

function EventRowView({ event, showTask, taskLink, onFork, onCopy }: EventRowProps) {
  const [expanded, setExpanded] = useState(false)
  const payloadId = useId()
  const category = executionEventCategory(event.type)
  const contentJson = stringifyContent(event)
  const hasDisclosure = Boolean(contentJson || event.contentText)

  return (
    <div className="group/event border-b border-border px-1 py-3 text-sm" data-testid="event-row">
      <div className="flex items-start gap-2">
        <span className="mt-0.5">
          <SeverityIcon severity={event.severity} />
        </span>
        <span className="mt-0.5 w-12 shrink-0 select-none font-mono text-xs text-muted-foreground tabular-nums" title={`sequence ${event.seq}`}>
          #{event.seq}
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <span className="font-mono text-[13px] font-semibold">{event.type}</span>
            <Badge variant="secondary" className="text-[10px]">
              {EXECUTION_EVENT_CATEGORY_LABELS[category]}
            </Badge>
            {showTask && event.taskName && (
              <span className="text-xs text-muted-foreground">
                {taskLink ? taskLink(event.taskName) : event.taskName}
              </span>
            )}
            <TruncationMarkers event={event} />
            <span className="ml-auto font-mono text-xs text-muted-foreground" title={event.createdAt}>
              {formatTime(event.createdAt)}
            </span>
          </div>
          {event.summary && <p className="mt-1 break-words text-muted-foreground">{event.summary}</p>}
          <div className="mt-1 flex flex-wrap items-center gap-1.5">
            {event.toolName && (
              <Badge variant="outline" className="text-[10px]">tool: {event.toolName}</Badge>
            )}
            {event.agentName && (
              <Badge variant="outline" className="text-[10px]">agent: {event.agentName}</Badge>
            )}
            {event.toolCallID && (
              <Badge variant="outline" className="font-mono text-[10px]" title={event.toolCallID}>
                call: {event.toolCallID.length > 12 ? event.toolCallID.slice(0, 12) + '…' : event.toolCallID}
              </Badge>
            )}
          </div>
          {(hasDisclosure || onFork || onCopy) && (
            <div className="mt-1.5 flex flex-wrap items-center gap-x-4 gap-y-2">
              {hasDisclosure && (
                <button
                  type="button"
                  onClick={() => setExpanded((v) => !v)}
                  className="inline-flex items-center gap-1 rounded text-xs text-muted-foreground hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                  aria-expanded={expanded}
                  aria-controls={expanded ? payloadId : undefined}
                >
                  <ChevronRight className={`h-3 w-3 transition-transform ${expanded ? 'rotate-90' : ''}`} aria-hidden="true" />
                  {expanded ? 'Hide payload' : 'Show payload'}
                </button>
              )}
              {onCopy && (contentJson || event.contentText) && (
                <button
                  type="button"
                  onClick={() => onCopy(event)}
                  className="rounded text-xs text-muted-foreground hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                >
                  Copy JSON
                </button>
              )}
              {onFork && (
                <button
                  type="button"
                  onClick={() => onFork(event)}
                  className="inline-flex items-center gap-1 rounded text-xs text-muted-foreground hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                >
                  <GitFork className="h-3 w-3" aria-hidden="true" /> Fork from here
                </button>
              )}
            </div>
          )}
          {expanded && (
            <div className="mt-1.5 space-y-2" id={payloadId}>
              {event.contentText && (
                <pre className="max-h-96 overflow-auto whitespace-pre-wrap rounded-lg bg-code p-4 font-mono text-xs leading-[1.65] text-code-foreground [overflow-wrap:anywhere]">{event.contentText}</pre>
              )}
              {contentJson && (
                <pre className="max-h-96 overflow-auto rounded-lg bg-code p-4 font-mono text-xs leading-[1.65] text-code-foreground" data-testid="event-payload">{contentJson}</pre>
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  )
}

export const EventRow = memo(EventRowView)
