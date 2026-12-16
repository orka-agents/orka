import type { Task } from '@/schemas/task'
import { Skeleton } from '@/components/ui/skeleton'
import { cn } from '@/lib/utils'
import type { LoadProblem } from '@/lib/load-problem'

interface StatsCardsProps {
  tasks?: Task[]
  tasksTruncated?: boolean
  tasksProblem?: LoadProblem
  needYou?: { total: number; incomplete?: boolean }
  isLoading?: boolean
  loading?: { tasks?: boolean; attention?: boolean }
}

function ProblemStat({ resource, problem }: { resource: string; problem: LoadProblem }) {
  const detail = problem.message ? ` (${problem.message})` : ''
  return (
    <div className="space-y-0.5" role="alert">
      <div className="text-sm font-medium">{problem.forbidden ? 'Not authorized' : 'Could not load'}</div>
      <div className="text-xs text-muted-foreground">
        {problem.forbidden
          ? <>Your token lacks <code>{resource}</code> read permission{detail}.</>
          : <>The <code>{resource}</code> request failed{detail}.</>}
      </div>
    </div>
  )
}

function Figure({
  value,
  label,
  tone,
  first,
  note,
}: {
  value: React.ReactNode
  label: string
  tone: string
  first?: boolean
  note?: string
}) {
  return (
    <div
      data-slot="hero-figure"
      className={cn('flex min-w-0 flex-1 flex-col gap-1.5 px-3 min-[700px]:px-7', first ? 'pl-0 min-[700px]:pl-0' : 'border-l border-border')}
    >
      <span className={cn('text-[32px] leading-[0.9] font-extrabold tracking-[-0.05em] tabular-nums min-[700px]:text-[46px]', tone)}>{value}</span>
      <span className="label-mono text-muted-foreground">{label}</span>
      {note && <span className="sr-only">{note}</span>}
    </div>
  )
}

export function StatsCards({ tasks, tasksTruncated, tasksProblem, needYou, isLoading, loading = {} }: StatsCardsProps) {
  const tasksPending = isLoading || loading.tasks
  const needYouValue = isLoading || loading.attention
    ? <Skeleton className="h-8 w-12" />
    : needYou
      ? `${needYou.total.toLocaleString()}${needYou.incomplete ? '+' : ''}`
      : '–'

  const allTasks = tasks ?? []
  const running = allTasks.filter((t) => t.status?.phase === 'Running').length
  const succeeded = allTasks.filter((t) => t.status?.phase === 'Succeeded').length
  const failed = allTasks.filter((t) => t.status?.phase === 'Failed').length
  const finished = succeeded + failed
  const successRate = finished > 0 ? Math.round((succeeded / finished) * 100) : null
  const note = successRate !== null
    ? (tasksTruncated ? `${successRate}% of loaded finished tasks` : `${successRate}% success rate`)
    : undefined

  return (
    <div data-slot="hero-figures" className="flex flex-nowrap">
      <Figure first label="Need you" tone="text-status-pending" value={needYouValue} />
      {tasksPending ? (
        <>
          <Figure label="Running" tone="text-status-running" value={<Skeleton className="h-8 w-12" />} />
          <Figure label="Succeeded" tone="text-status-succeeded" value={<Skeleton className="h-8 w-12" />} />
        </>
      ) : tasksProblem ? (
        <div className="flex min-w-0 flex-[2] flex-col justify-center border-l border-border px-3 min-[700px]:px-7">
          <ProblemStat resource="tasks" problem={tasksProblem} />
        </div>
      ) : (
        <>
          <Figure label="Running" tone="text-status-running" value={running} />
          <Figure
            label="Succeeded"
            tone="text-status-succeeded"
            value={successRate === null ? '–' : <>{successRate}<span className="text-[0.6em]">%</span></>}
            note={note}
          />
        </>
      )}
    </div>
  )
}
