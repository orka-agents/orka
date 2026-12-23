import { Badge } from '@/components/ui/badge'
import { cn } from '@/lib/utils'
import type { RepositoryScan } from '@/schemas/security'

type FindingCounts = NonNullable<NonNullable<RepositoryScan['status']>['findingCounts']>

const severityDotClass: Record<string, string> = {
  critical: 'bg-status-failed',
  high: 'bg-status-pending',
  medium: 'bg-muted-foreground',
  low: 'bg-mute',
}

const severityTextClass: Record<string, string> = {
  critical: 'text-status-failed',
  high: 'text-status-pending',
  medium: 'text-muted-foreground',
  low: 'text-muted-foreground',
}

export function SeverityMarker({ severity }: { severity?: string }) {
  const key = severity ?? ''
  return (
    <span className={cn('label-mono inline-flex items-center gap-1.5 font-medium', severityTextClass[key] ?? 'text-muted-foreground')}>
      <span aria-hidden="true" className={cn('size-2 shrink-0 rounded-full', severityDotClass[key] ?? 'bg-mute')} />
      {severity}
    </span>
  )
}

export function SeverityBar({ counts, className }: { counts?: FindingCounts; className?: string }) {
  const segments = (['critical', 'high', 'medium', 'low'] as const)
    .map((severity) => ({ severity, count: counts?.[severity] ?? 0 }))
    .filter((segment) => segment.count > 0)
  const total = segments.reduce((sum, segment) => sum + segment.count, 0)
  if (total === 0) return null
  return (
    <div
      role="img"
      aria-label="Open findings by severity"
      className={cn('flex h-2 w-full min-w-24 gap-0.5 overflow-hidden rounded-full bg-well', className)}
    >
      {segments.map((segment) => (
        <div
          key={segment.severity}
          className={cn('h-full rounded-full', severityDotClass[segment.severity])}
          style={{ width: `${(segment.count / total) * 100}%` }}
          title={`${segment.severity}: ${segment.count}`}
        />
      ))}
    </div>
  )
}

export function FindingCountBadges({ counts }: { counts?: FindingCounts }) {
  const critical = counts?.critical ?? 0
  const high = counts?.high ?? 0
  return (
    <>
      <Badge variant={critical > 0 ? 'destructive' : 'outline'}>{critical} critical</Badge>
      <Badge variant={high > 0 ? 'destructive' : 'outline'}>{high} high</Badge>
      <Badge variant="secondary">{counts?.medium ?? 0} medium</Badge>
      <Badge variant="outline">{counts?.low ?? 0} low</Badge>
    </>
  )
}
