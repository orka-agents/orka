import { useMemo, useState } from 'react'
import { Link } from '@tanstack/react-router'
import { ArrowRight, X } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Segmented } from '@/components/ui/segmented'
import { isTaskTerminal } from '@/lib/task-phase'
import { humanizeDuration } from '@/lib/time'
import { cn } from '@/lib/utils'
import type { Task } from '@/schemas/task'

function taskTimes(task: Task) {
  const phase = task.status?.phase
  const terminal = isTaskTerminal(phase)
  if (!terminal && phase !== 'Running' && phase !== 'Finalizing') return
  const start = Date.parse(task.status?.startTime ?? '')
  const end = terminal ? Date.parse(task.status?.completionTime ?? '') : Infinity
  if (!Number.isFinite(start) || Number.isNaN(end) || end < start) return
  return { start, end }
}

export function TaskRuntime({ task, now }: { task: Task; now: number }) {
  const times = taskTimes(task)
  if (!times || times.start > now) return '—'
  const end = times.end === Infinity ? now : times.end
  return humanizeDuration((end - times.start) / 1000)
}

const ranges = [
  { value: '30', label: '30m' },
  { value: '60', label: '1h' },
  { value: '360', label: '6h' },
] as const
const intervals = 60

function concurrency(tasks: Task[], minutes: number, now: number) {
  const step = minutes * 60_000 / intervals
  const base = now - minutes * 60_000
  const changes: { at: number; delta: number }[] = []
  for (const task of tasks) {
    const times = taskTimes(task)
    if (!times) continue
    const { start, end } = times
    if (start > now || end <= base || end === start) continue
    changes.push({ at: Math.max(start, base), delta: 1 })
    if (end <= now) changes.push({ at: end, delta: -1 })
  }
  changes.sort((a, b) => a.at - b.at || a.delta - b.delta)
  let count = 0
  let next = 0
  return Array.from({ length: intervals + 1 }, (_, index) => {
    const from = base + step * index
    while (changes[next]?.at <= from) count += changes[next++].delta
    let peak = { count, at: from }
    while (index < intervals && changes[next]?.at < from + step) {
      const change = changes[next++]
      count += change.delta
      if (count > peak.count) peak = { count, at: change.at }
    }
    return peak
  })
}

const formatTime = (at: number) => new Date(at).toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit', second: '2-digit' })

export function ExecutionChart({ tasks, now, compact = false }: { tasks: Task[]; now: number; compact?: boolean }) {
  const [range, setRange] = useState<typeof ranges[number]['value']>('60')
  const [cursor, setCursor] = useState<number>()
  const [pinnedAt, setPinnedAt] = useState<number>()
  const points = useMemo(() => concurrency(tasks, Number(range), now), [tasks, range, now])
  const ticks = range === '30' ? ['30m ago', '22m 30s', '15m', '7m 30s', 'Now']
    : range === '60' ? ['1h ago', '45m', '30m', '15m', 'Now']
      : ['6h ago', '4h 30m', '3h', '1h 30m', 'Now']
  const peak = Math.max(...points.map((p) => p.count))
  const index = cursor ?? intervals
  const active = points[index]
  const label = `${formatTime(active.at)} · ${active.count} active`
  const matches = pinnedAt === undefined ? [] : tasks.filter((task) => {
    const times = taskTimes(task)
    return times && times.start <= pinnedAt && pinnedAt < times.end
  })
  function inspect(i: number) {
    const at = points[i].at
    setPinnedAt(at === pinnedAt ? undefined : at)
  }
  return (
    <div className="@container min-w-0 flex-1">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-col gap-x-3 @min-[370px]:flex-row @min-[370px]:items-baseline">
          <h2 className="text-sm font-semibold" title="Peak simultaneous tasks in each interval, followed by the current count">Concurrent tasks</h2>
          <span className="font-mono text-[11px] text-muted-foreground">Peak {peak}</span>
        </div>
        <Segmented
          label="Activity window"
          className="shrink-0 [&_button]:h-7 [&_button]:px-2.5 [&_button]:text-xs @max-[270px]:[&_button]:px-1.5"
          value={range}
          options={ranges}
          onChange={(next) => { setRange(next); setPinnedAt(undefined); setCursor(undefined) }}
        />
      </div>
      <div className={cn('relative mt-5', compact ? 'h-[76px]' : 'h-24')}>
        <div className="pointer-events-none absolute inset-0 border-y border-border" aria-hidden="true">
          <div className="h-1/2 border-b border-dashed border-border" />
        </div>
        <div className="relative flex h-full items-end gap-px @min-[325px]:gap-[2px] @min-[500px]:gap-[3px]" aria-hidden="true">
          {points.map(({ count }, i) => (
            <span
              key={i}
              className={cn('min-w-0 flex-1 rounded-t-[2px] motion-safe:transition-[height,opacity] motion-safe:duration-150', count ? 'bg-status-running' : 'bg-border', cursor === i && 'bg-foreground', cursor !== undefined && cursor !== i && 'opacity-60')}
              style={{ height: count ? `${count * 100 / peak}%` : '2px' }}
            />
          ))}
        </div>
        <input
          aria-label="Inspect concurrent task count"
          aria-valuetext={cursor === undefined ? `${points[intervals].count} active now` : label}
          aria-description="Use the arrow keys to inspect a time, then Enter to list active tasks."
          type="range"
          min={0}
          max={intervals}
          className="peer absolute inset-0 size-full cursor-crosshair opacity-0"
          value={index}
          onChange={(event) => setCursor(event.currentTarget.valueAsNumber)}
          onPointerMove={(event) => {
            const { left, width } = event.currentTarget.getBoundingClientRect()
            setCursor(Math.min(intervals, Math.max(0, Math.floor((event.clientX - left) * points.length / width))))
          }}
          onPointerLeave={(event) => { if (!event.currentTarget.matches(':focus-visible')) setCursor(undefined) }}
          onClick={(event) => inspect(event.currentTarget.valueAsNumber)}
          onKeyDown={(event) => {
            if (event.key === 'Enter' || event.key === ' ') {
              event.preventDefault()
              inspect(index)
            }
            if (event.key === 'Escape') { setPinnedAt(undefined); setCursor(undefined) }
          }}
          onBlur={() => setCursor(undefined)}
        />
        {cursor !== undefined && (
          <span aria-hidden="true" style={{ left: `clamp(5.25rem, ${(cursor + 0.5) / points.length * 100}%, 100% - 5.25rem)` }}
            className="pointer-events-none absolute -top-4 -translate-x-1/2 rounded-md bg-foreground px-2 py-1 font-mono text-[11px] whitespace-nowrap text-background">
            {label}
          </span>
        )}
        <div className="pointer-events-none absolute inset-0 rounded-sm peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-ring" />
      </div>
      <div className="mt-2 flex justify-between font-mono text-[11px] text-muted-foreground" aria-hidden="true">
        {ticks.map((tick, i) => <span key={tick} className={cn(i % 2 === 1 && '@max-[270px]:hidden')}>{tick}</span>)}
      </div>
      {pinnedAt !== undefined && (
        <section aria-label="Tasks at selected time" className="mt-4 min-w-0 border-t pt-3 text-[13px]">
          <div className="flex items-center justify-between gap-2">
            <h3 aria-live="polite" className="font-semibold">{matches.length} active at {formatTime(pinnedAt)}</h3>
            <Button size="icon-sm" variant="ghost" aria-label="Close selected time" onClick={() => setPinnedAt(undefined)}><X /></Button>
          </div>
          <div className="max-h-44 overflow-y-auto">
            {matches.map((task) => (
              <Link key={task.metadata.uid || task.metadata.name} to="/tasks/$taskId" params={{ taskId: task.metadata.name }} className="flex items-center justify-between gap-2 rounded py-2 hover:underline">
                <span className="truncate">{task.metadata.name}</span><ArrowRight aria-hidden="true" className="size-3.5 shrink-0" />
              </Link>
            ))}
          </div>
        </section>
      )}
    </div>
  )
}
