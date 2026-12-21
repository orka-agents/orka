import { CheckCircle2, XCircle, AlertTriangle, HelpCircle, Info } from 'lucide-react'
import { SectionHeader } from '@/components/ui/section-header'
import { Badge } from '@/components/ui/badge'
import { cn } from '@/lib/utils'
import {
  deriveRuntimeChecks,
  rollupStatus,
  type RuntimeCheck,
  type CheckStatus,
  type RollupStatus,
} from '@/lib/runtime-validation'
import type { Task } from '@/schemas/task'
import type { TaskTrace, Approval } from '@/schemas/execution-event'
import type { ArtifactMetadata } from '@/schemas/artifact'

interface ValidationSummaryProps {
  task: Task
  trace?: TaskTrace
  approvals?: Approval[]
  artifacts?: ArtifactMetadata[]
}

const STATUS_META: Record<
  CheckStatus,
  { Icon: typeof CheckCircle2; label: string; tag: string; color: string; variant: 'default' | 'secondary' | 'destructive' | 'outline' }
> = {
  pass: { tag: 'PASS', Icon: CheckCircle2, label: 'Pass', color: 'text-status-succeeded', variant: 'secondary' },
  fail: { tag: 'FAIL', Icon: XCircle, label: 'Fail', color: 'text-status-failed', variant: 'destructive' },
  warn: { tag: 'WARN', Icon: AlertTriangle, label: 'Warn', color: 'text-status-pending', variant: 'secondary' },
  unknown: { tag: 'UNKNOWN', Icon: HelpCircle, label: 'Unknown', color: 'text-muted-foreground', variant: 'outline' },
  info: { tag: 'INFO', Icon: Info, label: 'Info', color: 'text-muted-foreground', variant: 'outline' },
}

const ROLLUP_LABEL: Record<RollupStatus, string> = {
  pass: 'All derived checks pass',
  fail: 'Derived checks failing',
  warn: 'Derived checks need attention',
  unknown: 'Derived health unknown',
}

export function ValidationSummary({ task, trace, approvals, artifacts }: ValidationSummaryProps) {
  const checks = deriveRuntimeChecks({ task, trace, approvals, artifacts })
  const rollup = rollupStatus(checks)
  const banner = STATUS_META[rollup]

  return (
    <section className="space-y-3">
      <SectionHeader title="Derived checks" caption="Not a formal evaluation" />
      <div className="flex flex-wrap items-center gap-2">
        <Badge variant={banner.variant} className={cn('shrink gap-1 whitespace-normal', rollup !== 'fail' && banner.color)}>
          <banner.Icon className="size-3" aria-hidden="true" />
          {ROLLUP_LABEL[rollup]}
        </Badge>
      </div>
      <ul className="divide-y divide-border rounded-[10px] border border-border">
        {checks.map((check) => (
          <CheckRow key={check.id} check={check} />
        ))}
      </ul>
    </section>
  )
}

function CheckRow({ check }: { check: RuntimeCheck }) {
  const meta = STATUS_META[check.status]
  return (
    <li className="flex items-start gap-3 px-3.5 py-2.5 text-sm">
      <meta.Icon className={cn('mt-0.5 size-4 shrink-0', meta.color)} aria-hidden="true" />
      <div className="min-w-0 flex-1">
        <span className="font-medium">{check.label}</span>
        <span className="sr-only"> — {meta.label}</span>
        <span className="ml-2 text-[13px] text-muted-foreground">{check.reason}</span>
      </div>
      <span aria-hidden="true" className={cn('label-mono shrink-0 font-mono', meta.color)}>{meta.tag}</span>
    </li>
  )
}
