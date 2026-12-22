import { Link } from '@tanstack/react-router'
import { SectionHeader } from '@/components/ui/section-header'
import { isTaskTerminal } from '@/lib/task-phase'
import { humanizeDuration } from '@/lib/time'
import { isTaskAwaitingApproval } from '@/lib/attention-lanes'
import type { Task } from '@/schemas/task'

const WINDOW_MS = 30 * 60 * 1000
const MAX_ROWS = 6
const ticks = [
  { label: '30m ago', at: 0 },
  { label: '20m', at: 100 / 3 },
  { label: '10m', at: 200 / 3 },
]

function clockNow(): number {
  return Date.now()
}

function startMs(task: Task): number | undefined {
  const raw = task.status?.startTime ?? task.metadata.creationTimestamp
  const ms = raw ? Date.parse(raw) : Number.NaN
  return Number.isNaN(ms) ? undefined : ms
}

function runningLabel(elapsedMs: number): string {
  const minutes = Math.floor(elapsedMs / 60000)
  if (minutes < 1) return 'running for less than a minute'
  if (minutes < 60) return `running for ${minutes} ${minutes === 1 ? 'minute' : 'minutes'}`
  const hours = Math.floor(minutes / 60)
  return `running for ${hours} ${hours === 1 ? 'hour' : 'hours'}`
}

function Track({ elapsedMs, waiting }: { elapsedMs: number; waiting: boolean }) {
  const left = Math.min(100, Math.max(0, 100 - (elapsedMs / WINDOW_MS) * 100))
  return (
    <span
      role="img"
      aria-label={`${runningLabel(elapsedMs)}${waiting ? ', waiting on you' : ''}`}
      data-slot="right-now-track"
      className="relative block h-[22px] min-w-0 flex-1"
    >
      {ticks.map((tick) => (
        <span key={tick.label} aria-hidden="true" className="absolute inset-y-0 w-px bg-border" style={{ left: `${tick.at}%` }} />
      ))}
      <span
        data-slot="right-now-bar"
        data-waiting={waiting ? 'true' : undefined}
        className={`absolute inset-y-1 right-0 rounded-[4px] ${waiting ? 'bg-status-pending' : 'bg-status-running'}`}
        style={{ left: `${left}%` }}
      />
    </span>
  )
}

export function RightNow({ tasks, now: nowOverride }: { tasks?: Task[]; now?: number }) {
  const now = nowOverride ?? clockNow()
  const live = (tasks ?? []).filter((t) => !isTaskTerminal(t.status?.phase) && !t.metadata.deletionTimestamp)
  if (live.length === 0) return null

  const running = live
    .filter((t) => t.status?.phase === 'Running')
    .map((task) => ({ task, start: startMs(task) ?? now }))
    .sort((a, b) => a.start - b.start)
  const pending = live.filter((t) => (t.status?.phase ?? 'Pending') === 'Pending').length
  const scheduled = live.filter((t) => t.status?.phase === 'Scheduled').length
  const shown = running.slice(-MAX_ROWS)
  const hidden = running.length - shown.length

  const caption = [pending > 0 ? `${pending} pending` : '', scheduled > 0 ? `${scheduled} scheduled` : '']
    .filter(Boolean)
    .join(', ')

  return (
    <section aria-label="Right now" id="right-now" className="flex min-w-0 flex-col gap-4">
      <SectionHeader
        title="Right now"
        count={<span className="text-status-running">{running.length.toLocaleString()} running</span>}
        caption={
          <span className="flex flex-wrap items-baseline gap-x-4">
            {caption && <span>{caption}</span>}
            <Link to="/kanban" search={{ view: 'attention' }} className="font-medium text-primary underline">Open the board</Link>
          </span>
        }
      />
      {shown.length > 0 && (
        <div className="flex flex-col rounded-lg border border-border px-5 pb-1 pt-4">
          <div aria-hidden="true" className="relative mb-2 hidden h-4 font-mono text-[11px] uppercase tracking-[0.06em] text-muted-foreground min-[700px]:ml-[44%] min-[700px]:block">
            {ticks.map((tick) => (
              <span key={tick.label} className="absolute whitespace-nowrap" style={{ left: `${tick.at}%` }}>{tick.label}</span>
            ))}
            <span className="absolute right-0 text-foreground">Now</span>
          </div>
          <ul className="flex flex-col">
            {shown.map(({ task, start }) => {
              const waiting = isTaskAwaitingApproval(task)
              const elapsed = Math.max(0, now - start)
              const agent = task.spec.agentRef?.name
              return (
                <li
                  key={task.metadata.uid || task.metadata.name}
                  className="flex flex-col gap-2 border-t border-border py-3 min-[700px]:flex-row min-[700px]:items-center min-[700px]:gap-3"
                >
                  <div className="flex min-w-0 flex-col min-[700px]:flex-[0_0_calc(44%-12px)]">
                    <Link
                      to="/tasks/$taskId"
                      params={{ taskId: task.metadata.name }}
                      title={task.metadata.name}
                      className="truncate font-mono text-[13.5px] font-semibold hover:underline"
                    >
                      {task.metadata.name}
                    </Link>
                    <span className={`truncate text-[12.5px] ${waiting ? 'text-status-pending' : 'text-muted-foreground'}`}>
                      {[agent, humanizeDuration(elapsed / 1000), waiting ? 'waiting on you' : ''].filter(Boolean).join(' · ')}
                    </span>
                  </div>
                  <Track elapsedMs={elapsed} waiting={waiting} />
                </li>
              )
            })}
          </ul>
        </div>
      )}
      {hidden > 0 && (
        <Link to="/tasks" className="text-sm font-medium text-primary underline">
          {hidden.toLocaleString()} more running
        </Link>
      )}
    </section>
  )
}
