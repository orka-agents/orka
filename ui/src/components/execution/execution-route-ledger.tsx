import type { ReactNode } from 'react'
import {
  CircleAlert,
  CircleCheck,
  Database,
  Route,
  ShieldAlert,
} from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { SectionHeader } from '@/components/ui/section-header'
import { cn } from '@/lib/utils'
import type { Session } from '@/schemas/session'
import { abbreviateEvidence } from './execution-route-format'

type LedgerTone = 'neutral' | 'good' | 'warning' | 'danger'

interface LedgerRow {
  label: string
  title: string
  detail?: ReactNode
  mono?: string
  icon: typeof Route
  tone?: LedgerTone
}

interface LedgerProps {
  title: string
  summary: string
  summaryTone: LedgerTone
  rows: LedgerRow[]
}

const toneClasses: Record<LedgerTone, string> = {
  neutral: 'border-border bg-well text-muted-foreground',
  good: 'border-status-succeeded/30 bg-status-succeeded-bg text-status-succeeded',
  warning: 'border-status-pending/30 bg-status-pending-bg text-status-pending',
  danger: 'border-status-failed/30 bg-status-failed-bg text-status-failed',
}

function EvidenceValue({ value }: { value: string }) {
  return (
    <span className="font-mono text-[11px] text-foreground">
      {abbreviateEvidence(value)}
    </span>
  )
}

function ExecutionRouteLedger({ title, summary, summaryTone, rows }: LedgerProps) {
  return (
    <section aria-label={`${title} evidence`} className="flex min-w-0 flex-col gap-4">
      <SectionHeader
        title={title}
        caption={
          <Badge variant="outline" className={cn('border', toneClasses[summaryTone])}>
            {summary}
          </Badge>
        }
      />
      <ol className="grid gap-0 md:grid-cols-3" aria-label={`${title} rows`}>
        {rows.map((row, index) => {
          const Icon = row.icon
          return (
            <li
              key={`${row.label}-${index}`}
              className="relative border-l border-border pb-5 pl-9 last:pb-0 md:border-l-0 md:border-t md:pb-0 md:pl-0 md:pt-8 md:pr-6 md:last:pr-0"
            >
              <span
                className={cn(
                  'absolute -left-[13px] top-0 flex size-6 items-center justify-center rounded-full border bg-background md:-top-[13px] md:left-0',
                  toneClasses[row.tone ?? 'neutral'],
                )}
                aria-hidden="true"
              >
                <Icon className="size-3" />
              </span>
              <p className="label-mono text-muted-foreground">
                {String(index + 1).padStart(2, '0')} · {row.label}
              </p>
              <p className="mt-1 text-sm font-medium">{row.title}</p>
              {row.detail && <div className="mt-1 text-xs text-muted-foreground [overflow-wrap:anywhere]">{row.detail}</div>}
              {row.mono && (
                <div className="mt-1 [overflow-wrap:anywhere]">
                  <EvidenceValue value={row.mono} />
                </div>
              )}
            </li>
          )
        })}
      </ol>
    </section>
  )
}

export function SessionExecutionRouteLedger({ session }: { session: Session }) {
  const control = session.executionControl
  if (!control) return null

  const lineage = control.lineage
  const blocked = control.availability === 'ReconciliationBlocked'
  const available = control.availability === 'Available'
  const routeTitle = lineage
    ? `Lineage ${lineage.generation}`
    : 'Lineage not yet established'

  return (
    <ExecutionRouteLedger
      title="Session lineage"
      summary={
        blocked
          ? 'Reconciliation required'
          : available
            ? 'Available'
            : 'Availability unknown'
      }
      summaryTone={blocked ? 'danger' : available ? 'good' : 'warning'}
      rows={[
        {
          label: 'Route',
          title: routeTitle,
          detail: lineage
            ? lineage.runtimeIdentity
            : `Lifecycle ${control.lifecycle ?? 'unclassified'}`,
          mono: lineage?.sessionUID ?? control.sessionUID,
          icon: Route,
          tone: lineage ? 'good' : 'warning',
        },
        {
          label: 'Evidence',
          title: lineage ? 'Immutable lineage claim' : 'Control record present',
          detail: control.runtimePoolRef
            ? `Runtime pool ${control.runtimePoolRef}`
            : `Control generation ${control.generation ?? 0}`,
          mono: lineage?.configDigest ?? control.runtimeProfileDigest,
          icon: Database,
        },
        blocked
          ? {
              label: 'Reconciliation',
              title: 'Continuation is blocked',
              detail: control.blockedReason,
              icon: ShieldAlert,
              tone: 'danger',
            }
          : {
              label: 'Availability',
              title: available ? 'Available' : 'Availability not yet established',
              detail: `Lifecycle ${control.lifecycle ?? 'unclassified'} · lease generation ${control.mutationLeaseGeneration ?? 0}`,
              icon: available ? CircleCheck : CircleAlert,
              tone: available ? 'good' : 'warning',
            },
      ]}
    />
  )
}
