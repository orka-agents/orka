import { useRef, useEffect, useState, useCallback } from 'react'
import { SectionHeader } from '@/components/ui/section-header'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { useTaskLogs } from '@/hooks/use-task-logs'
import type { TaskPhase } from '@/schemas/task'
import { ArrowDown, Search, X, RefreshCw, ScrollText } from 'lucide-react'
import { EmptyState } from '@/components/ui/empty-state'

type LogLevel = 'info' | 'warn' | 'error' | 'debug' | 'default'

const levelColors: Record<LogLevel, string> = {
  info: 'text-code-foreground',
  warn: 'text-status-pending',
  error: 'text-status-failed',
  debug: 'text-code-foreground/60',
  default: 'text-code-foreground',
}

function parseLogLevel(line: string): LogLevel {
  if (line.trimStart().startsWith('{')) {
    try {
      const entry: unknown = JSON.parse(line)
      if (typeof entry === 'object' && entry !== null && 'level' in entry && typeof entry.level === 'string') {
        const level = entry.level.toLowerCase()
        if (level === 'warning') return 'warn'
        if (level === 'info' || level === 'warn' || level === 'error' || level === 'debug') {
          return level
        }
      }
    } catch {
      // Malformed JSON keeps the same text-based fallback as ordinary log lines.
    }
  }

  const lower = line.toLowerCase()
  if (/\berror\b|"level"\s*:\s*"error"|level=error|\[error\]/i.test(lower)) return 'error'
  if (/\bwarn(ing)?\b|"level"\s*:\s*"warn"|level=warn|\[warn\]/i.test(lower)) return 'warn'
  if (/\bdebug\b|"level"\s*:\s*"debug"|level=debug|\[debug\]/i.test(lower)) return 'debug'
  if (/\binfo\b|"level"\s*:\s*"info"|level=info|\[info\]/i.test(lower)) return 'info'
  return 'default'
}

function sameLines(a: string[], b: string[]): boolean {
  return a.length === b.length && a.every((line, i) => line === b[i])
}

function HighlightedText({ text, search }: { text: string; search: string }) {
  if (!search) return <>{text}</>
  const parts = text.split(new RegExp(`(${search.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')})`, 'gi'))
  return (
    <>
      {parts.map((part, i) =>
        part.toLowerCase() === search.toLowerCase() ? (
          <mark key={i} className="rounded bg-status-pending/40 px-0.5 text-code-foreground">{part}</mark>
        ) : (
          <span key={i}>{part}</span>
        )
      )}
    </>
  )
}

export function StructuredLogViewer({ taskId, taskPhase }: { taskId: string; taskPhase?: TaskPhase }) {
  const { logs, isLoading, isStreaming, isLive, error, forbidden, unavailable, refetch, clear } = useTaskLogs(taskId, true, taskPhase)
  const [search, setSearch] = useState('')
  const [pinToBottom, setPinToBottom] = useState(true)
  const scrollContainerRef = useRef<HTMLDivElement>(null)
  const [frozen, setFrozen] = useState<{ taskId: string; lines: string[] } | null>(null)
  const frozenLines = !forbidden && !pinToBottom && frozen?.taskId === taskId ? frozen.lines : null
  const shownLogs = frozenLines ?? logs
  const newLinesWaiting = frozenLines !== null && !sameLines(frozenLines, logs)

  const indexedLogs = shownLogs.map((line, index) => ({ index: index + 1, line }))
  const lineNumberWidth = `${String(shownLogs.length).length}ch`

  const filteredLogs = search
    ? indexedLogs.filter(({ line }) => line.toLowerCase().includes(search.toLowerCase()))
    : indexedLogs

  const scrollToBottom = useCallback(() => {
    const el = scrollContainerRef.current
    if (el) el.scrollTop = el.scrollHeight
  }, [])

  useEffect(() => {
    if (pinToBottom) scrollToBottom()
  }, [logs, pinToBottom, scrollToBottom])

  const handleScroll = useCallback(() => {
    const el = scrollContainerRef.current
    if (!el) return
    const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 40
    if (!atBottom && pinToBottom) {
      setPinToBottom(false)
      setFrozen({ taskId, lines: logs })
    }
  }, [pinToBottom, taskId, logs])

  const jumpToLatest = useCallback(() => {
    setPinToBottom(true)
    scrollToBottom()
  }, [scrollToBottom])

  if (!shownLogs.length && unavailable && !error) {
    return (
      <section className="space-y-4">
        <SectionHeader title="Logs" />
        <div>
          <EmptyState
            headline="No pod logs for this task"
            hint={`${unavailable.charAt(0).toUpperCase()}${unavailable.slice(1)}. Logs appear once the task's pod starts; tasks that only schedule child tasks or run on an agent runtime pool may have none. The Overview and Activity tabs show what they did.`}
            icon={ScrollText}
            action={
              <Button variant="outline" size="sm" onClick={refetch} disabled={isStreaming}>
                <RefreshCw className="mr-1 h-3 w-3" /> Check again
              </Button>
            }
          />
        </div>
      </section>
    )
  }

  if (!shownLogs.length && !error) {
    return (
      <section className="space-y-4">
        <SectionHeader title="Logs" />
        <div>
          {isLoading ? (
            <div role="status" aria-label="Loading logs" className="space-y-2">
              <Skeleton className="h-4 w-full" />
              <Skeleton className="h-4 w-3/4" />
              <Skeleton className="h-4 w-5/6" />
            </div>
          ) : (
            <EmptyState headline="No logs available yet." icon={ScrollText} />
          )}
        </div>
      </section>
    )
  }

  if (error && !shownLogs.length) {
    return (
      <section className="space-y-4">
        <SectionHeader title="Logs" />
        <div>
          <div className="flex items-center gap-2">
            <p className="text-sm text-destructive">{error}</p>
            <Button variant="outline" size="sm" onClick={refetch}>
              <RefreshCw className="mr-1 h-3 w-3" /> Retry
            </Button>
          </div>
        </div>
      </section>
    )
  }

  return (
    <section className="space-y-4">
      <SectionHeader
        title="Logs"
        count={
          search
            ? `(${filteredLogs.length} of ${shownLogs.length} loaded line${shownLogs.length !== 1 ? 's' : ''})`
            : `(${filteredLogs.length} line${filteredLogs.length !== 1 ? 's' : ''})`
        }
      />
      {error && (
        <div role="status" className="flex flex-wrap items-center gap-2 text-sm text-status-failed">
          <span>{error}. Showing the last loaded lines.</span>
          <Button variant="outline" size="sm" onClick={refetch}>
            <RefreshCw className="mr-1 h-3 w-3" /> Retry
          </Button>
        </div>
      )}
      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
        <div className="flex items-center gap-3">
          {isLive && (
            <span className="label-mono flex items-center gap-1.5 text-live">
              <span className="inline-block size-1.5 rounded-full bg-live motion-safe:animate-pulse-live" aria-hidden="true" />
              Live
            </span>
          )}
          {isStreaming && !isLive && (
            <span className="label-mono flex items-center gap-1.5 text-live">
              <span className="inline-block size-1.5 rounded-full bg-live" aria-hidden="true" />
              Streaming
            </span>
          )}
        </div>
        <div className="flex w-full items-center gap-2 sm:w-auto">
          <div className="relative min-w-0 flex-1 sm:flex-none">
            <Search className="absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" aria-hidden="true" />
            <input
              type="text"
              placeholder="Filter logs..."
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              className="h-9 w-full rounded-md border-[1.5px] border-foreground bg-background pl-8 pr-8 font-mono text-[13px] outline-none focus-visible:ring-2 focus-visible:ring-ring sm:w-48"
              aria-label="Filter logs"
            />
            {search && (
              <button
                onClick={() => setSearch('')}
                className="absolute right-2 top-1/2 -translate-y-1/2 text-muted-foreground hover:text-foreground"
                aria-label="Clear filter"
              >
                <X className="h-3.5 w-3.5" />
              </button>
            )}
          </div>
          <Button
            variant={pinToBottom ? 'default' : 'outline'}
            size="sm"
            onClick={jumpToLatest}
            title="Pin to bottom"
            aria-label="Pin logs to bottom"
          >
            <ArrowDown className="h-3 w-3" />
          </Button>
          <Button
            variant="outline"
            size="sm"
            onClick={() => {
              clear()
              setPinToBottom(true)
            }}
            aria-label="Clear logs"
          >
            Clear
          </Button>
        </div>
      </div>
      <div className="relative">
        <div
          ref={scrollContainerRef}
          onScroll={handleScroll}
          tabIndex={0}
          role="region"
          aria-label="Log output"
          className="h-[500px] w-full overflow-auto rounded-lg bg-code p-4 font-mono text-[12px] leading-[1.6] text-code-foreground"
        >
          <div className="w-max min-w-full">
            {search && filteredLogs.length === 0 && (
              <div className="py-4 text-sm text-code-foreground/60" data-testid="log-no-matches">
                {`No matching lines for "${search}".`}
              </div>
            )}
            {filteredLogs.map(row => {
              const level = parseLogLevel(row.line)
              return (
                <div key={`log-${row.index}`} className={`whitespace-pre py-0.5 ${levelColors[level]}`} data-testid="log-line">
                  <span className="mr-3 inline-block select-none text-right tabular-nums text-code-foreground/50" style={{ width: lineNumberWidth }}>{row.index}</span>
                  <HighlightedText text={row.line} search={search} />
                </div>
              )
            })}
          </div>
        </div>
        {newLinesWaiting && (
          <Button
            variant="secondary"
            size="sm"
            onClick={jumpToLatest}
            className="absolute bottom-3 left-1/2 -translate-x-1/2 shadow-hard"
          >
            <ArrowDown className="mr-1 h-3 w-3" /> New lines · Jump to latest
          </Button>
        )}
      </div>
    </section>
  )
}
