import { cn } from '@/lib/utils'
import { phaseStyle } from '@/lib/task-status'
import type { TaskPhase } from '@/schemas/task'

interface DistributionSegment {
  phase: TaskPhase | string
  count: number
}

interface DistributionProps {
  segments: DistributionSegment[]
  className?: string
}

export function Distribution({ segments, className }: DistributionProps) {
  const total = segments.reduce((sum, s) => sum + Math.max(0, s.count), 0)

  return (
    <div className={cn('space-y-2', className)}>
      <div
        className="flex h-2.5 w-full gap-0.5 overflow-hidden rounded-full bg-well"
        role="img"
        aria-label="Task phase distribution"
      >
        {total > 0 &&
          segments.map((s) => {
            const pct = (Math.max(0, s.count) / total) * 100
            if (pct === 0) return null
            return (
              <div
                key={s.phase}
                data-testid={`dist-segment-${s.phase}`}
                className={cn('h-full rounded-full', phaseStyle(s.phase).dotClass)}
                style={{ width: `${pct}%` }}
                title={`${phaseStyle(s.phase).label}: ${s.count}`}
              />
            )
          })}
      </div>
      <div className="flex flex-wrap gap-x-4 gap-y-1">
        {segments.map((s) => {
          const style = phaseStyle(s.phase)
          return (
            <span key={s.phase} className="inline-flex items-center gap-1.5 text-[13px]">
              <span className={cn('size-2 rounded-full', style.dotClass)} aria-hidden="true" />
              <span className="text-muted-foreground">{style.label}</span>
              <span className="font-mono font-semibold tabular-nums">{s.count}</span>
            </span>
          )
        })}
      </div>
    </div>
  )
}
