import { useEffect, useState } from 'react'
import { Badge } from '@/components/ui/badge'
import { SectionHeader } from '@/components/ui/section-header'
import { DefinitionList } from '@/components/ui/definition-list'
import { cn } from '@/lib/utils'
import { TaskStatusBadge } from './task-status-badge'
import type { Task, ExecutionEvent } from '@/schemas/task'
import { latestModelContextEvent, latestModelUsageEvents } from '@/lib/execution-events'

const steps = ['Pending', 'Running', 'Completed'] as const

function stepIndex(phase?: string): number {
  if (!phase || phase === 'Pending' || phase === 'Scheduled') return 0
  if (phase === 'Running' || phase === 'Finalizing') return 1
  return 2
}

function stepMarker(index: number, current: number, phase?: string): { mark: string; className: string } {
  const finished = current === steps.length - 1
  if (index < current) return { mark: '✓', className: 'bg-status-succeeded-bg text-status-succeeded' }
  if (index === current && finished) {
    if (phase === 'Succeeded') return { mark: '✓', className: 'bg-status-succeeded-bg text-status-succeeded' }
    if (phase === 'Failed') return { mark: '✕', className: 'bg-status-failed-bg text-status-failed' }
    return { mark: '✕', className: 'bg-muted text-foreground' }
  }
  if (index === current) return { mark: String(index + 1), className: 'bg-status-running-bg text-status-running' }
  return { mark: String(index + 1), className: 'bg-muted text-muted-foreground' }
}

function statusClass(value?: string) {
  switch (value) {
    case 'Succeeded':
    case 'VerifiedExact':
    case 'DeliveredSuperseded':
    case 'ReadValidated':
    case 'NoChange':
      return 'bg-status-succeeded-bg text-status-succeeded'
    case 'Running':
    case 'Accepted':
    case 'Settling':
    case 'Publishing':
    case 'Verifying':
    case 'Validating':
    case 'Preparing':
    case 'Prepared':
      return 'bg-status-running-bg text-status-running'
    case 'Failed':
    case 'OutcomeUnknown':
    case 'DeliveryConflict':
    case 'PublicationOutcomeUnknown':
    case 'ReadOnlyWorkspaceModified':
    case 'CredentialBlocked':
      return 'bg-status-failed-bg text-status-failed'
    default:
      return 'bg-muted text-muted-foreground'
  }
}

function StateBadge({ value }: { value?: string }) {
  return <Badge variant="secondary" className={statusClass(value)}>{value ?? 'Not reported'}</Badge>
}

function Panel({ title, caption, wide = false, label, children }: {
  title: string
  caption?: React.ReactNode
  wide?: boolean
  label?: string
  children: React.ReactNode
}) {
  return (
    <section
      aria-label={label}
      className={cn('flex flex-col gap-3.5', wide ? 'min-w-0 basis-full' : 'min-w-[min(100%,260px)] flex-1')}
    >
      <SectionHeader title={title} caption={caption} />
      {children}
    </section>
  )
}

function compact(value?: string) {
  if (!value) return '—'
  if (value.length <= 28) return value
  return `${value.slice(0, 16)}…${value.slice(-8)}`
}

function ElapsedTime({ startTime, completionTime }: { startTime?: string; completionTime?: string }) {
  const [elapsed, setElapsed] = useState(() => (startTime ? '' : '-'))

  useEffect(() => {
    if (!startTime) return
    const start = new Date(startTime).getTime()

    function update() {
      const end = completionTime ? new Date(completionTime).getTime() : Date.now()
      const seconds = Math.floor((end - start) / 1000)
      if (seconds < 60) setElapsed(`${seconds}s`)
      else if (seconds < 3600) setElapsed(`${Math.floor(seconds / 60)}m ${seconds % 60}s`)
      else setElapsed(`${Math.floor(seconds / 3600)}h ${Math.floor((seconds % 3600) / 60)}m`)
    }

    update()
    if (completionTime) return
    const interval = setInterval(update, 1000)
    return () => clearInterval(interval)
  }, [startTime, completionTime])

  return <span data-testid="elapsed-time">{elapsed}</span>
}

function DurableExecution({ task }: { task: Task }) {
  const execution = task.status?.execution
  if (!execution) return null
  const unknown = execution.state === 'OutcomeUnknown' || execution.outcome === 'OutcomeUnknown'

  return (
    <Panel
      wide
      label="Durable execution status"
      title="Durable execution"
      caption="Prompt acceptance, settlement, and exact runtime fencing"
    >
      <div className="flex flex-wrap gap-2">
        <StateBadge value={execution.state} />
        {execution.outcome && <StateBadge value={execution.outcome} />}
      </div>
      {unknown && (
        <div className="rounded-md border border-status-failed bg-status-failed-bg p-3 text-sm text-status-failed">
          The runtime may have accepted this prompt, but Orka could not prove the outcome. It will not replay the prompt automatically.
        </div>
      )}
      <DefinitionList
        items={[
          { term: 'Attempt', value: execution.attempt ?? task.status?.attempts ?? 0 },
          { term: 'Runtime pool', value: execution.runtimePoolName ?? '—' },
          { term: 'Session generation', value: execution.runtimeSessionGeneration ?? '—' },
          { term: 'Prompt ID', mono: true, value: <span title={execution.promptID}>{compact(execution.promptID)}</span> },
          { term: 'Runtime instance', mono: true, value: <span title={execution.runtimeInstanceID}>{compact(execution.runtimeInstanceID)}</span> },
          { term: 'Controller epoch', value: execution.controllerEpoch ?? '—' },
        ]}
      />
      {(execution.reason || execution.message) && (
        <p className="text-sm text-muted-foreground">{[execution.reason, execution.message].filter(Boolean).join(' · ')}</p>
      )}
    </Panel>
  )
}

function WorkspaceDelivery({ task }: { task: Task }) {
  const delivery = task.status?.delivery
  const workspace = task.spec.workspace
  if (!delivery && !workspace) return null

  return (
    <Panel
      wide
      label="Workspace delivery status"
      title="Workspace delivery"
      caption="Clean-room validation, publication, and independent remote verification"
    >
      <div className="flex flex-wrap gap-2">
        <Badge variant="outline" className="capitalize">{workspace?.intent ?? 'read'}</Badge>
        {delivery?.state && <StateBadge value={delivery.state} />}
        {delivery?.outcome && delivery.outcome !== delivery.state && <StateBadge value={delivery.outcome} />}
      </div>
      <DefinitionList
        items={[
          { term: 'Source', value: workspace?.gitRepo ?? delivery?.sourceRepository?.id ?? '—' },
          { term: 'Publication branch', value: delivery?.branch ?? workspace?.pushBranch ?? '—' },
          { term: 'Publication ID', mono: true, value: <span title={delivery?.publicationID}>{compact(delivery?.publicationID)}</span> },
          { term: 'Expected commit', mono: true, value: <span title={delivery?.expectedCommitSHA}>{compact(delivery?.expectedCommitSHA)}</span> },
          { term: 'Verified remote', mono: true, value: <span title={delivery?.verifiedRemoteSHA}>{compact(delivery?.verifiedRemoteSHA)}</span> },
          { term: 'Artifact', mono: true, value: <span title={delivery?.artifactDigest}>{compact(delivery?.artifactDigest)}</span> },
        ]}
      />
      {delivery?.prReceipt && (
        <div className="rounded-md bg-well p-3 text-sm">
          Pull request {delivery.prReceipt.number ? `#${delivery.prReceipt.number}` : delivery.prReceipt.id}
          {delivery.prReceipt.state ? ` · ${delivery.prReceipt.state}` : ''}
          {delivery.prReceipt.baseBranch && delivery.prReceipt.headBranch ? ` · ${delivery.prReceipt.headBranch} → ${delivery.prReceipt.baseBranch}` : ''}
        </div>
      )}
      {(delivery?.reason || delivery?.message) && (
        <p className="text-sm text-muted-foreground">{[delivery.reason, delivery.message].filter(Boolean).join(' · ')}</p>
      )}
    </Panel>
  )
}

export function TaskExecutionPanel({ task, events = [] }: { task: Task; events?: ExecutionEvent[] }) {
  const phase = task.status?.phase
  const modelEvents = latestModelUsageEvents(events)
  const contextEvent = latestModelContextEvent(events)
  const totalIn = modelEvents.reduce((sum, event) => sum + (event.inputTokens ?? 0), 0)
  const totalOut = modelEvents.reduce((sum, event) => sum + (event.outputTokens ?? 0), 0)
  const totalCachedIn = modelEvents.reduce((sum, event) => sum + (event.cachedInputTokens ?? 0), 0)
  const usageRecorded = modelEvents.some((event) =>
    event.inputTokens !== undefined || event.outputTokens !== undefined || event.cachedInputTokens !== undefined)
  const current = stepIndex(phase)

  const facts = [
    { term: 'Phase:', value: <TaskStatusBadge phase={phase} /> },
    { term: 'Elapsed:', value: <ElapsedTime startTime={task.status?.startTime} completionTime={task.status?.completionTime} />, mono: true },
    { term: 'Attempts:', value: task.status?.attempts ?? 0, mono: true },
    ...(task.status?.message ? [{ term: 'Message:', value: task.status.message }] : []),
  ]

  return (
    <>
      <Panel title="Execution">
        <div className="flex flex-wrap items-center gap-2" data-testid="progress-steps">
          {steps.map((step, index) => {
            const marker = stepMarker(index, current, phase)
            return (
              <div key={step} className="flex items-center gap-2">
                <div className={`flex h-8 w-8 items-center justify-center rounded-full text-xs font-medium ${marker.className}`}>
                  {marker.mark}
                </div>
                <span className={`text-sm ${index <= current ? 'font-medium' : 'text-muted-foreground'}`}>{step}</span>
                {index < steps.length - 1 && <div className={`h-0.5 w-8 ${index < current ? 'bg-status-succeeded' : 'bg-muted'}`} />}
              </div>
            )
          })}
        </div>
        <DefinitionList items={facts} />
      </Panel>

      {modelEvents.length > 0 && (
        <Panel title="GenAI tokens" label="GenAI token rollup">
          <p className="font-mono text-[13px] font-medium">
            {usageRecorded ? (
              <>
                {totalIn + totalOut} total · {totalIn} input · {totalOut} output
                {totalCachedIn > 0 ? ` · ${totalCachedIn} cached input` : ''}
              </>
            ) : (
              'Usage unavailable: the runtime did not report token counts.'
            )}
          </p>
          <div className="flex flex-wrap gap-1.5">
            {modelEvents.map((event) => (
              <span key={event.id || event.seq} className="rounded-sm border border-border px-2 py-0.5 font-mono text-xs">
                {event.model ?? 'unknown model'}{event.provider ? ` · ${event.provider}` : ''}{event.stopReason ? ` · ${event.stopReason}` : ''}
              </span>
            ))}
          </div>
        </Panel>
      )}

      {contextEvent?.contextWindowSize !== undefined && (
        <Panel title="Context window" label="GenAI context window">
          <p className="font-mono text-[13px] font-medium">
            {contextEvent.contextWindowUsed ?? 0} / {contextEvent.contextWindowSize} tokens used
            {contextEvent.contextWindowSize > 0
              ? ` · ${Math.round(((contextEvent.contextWindowUsed ?? 0) / contextEvent.contextWindowSize) * 100)}%`
              : ''}
          </p>
          {(contextEvent.model || contextEvent.provider) && (
            <p className="font-mono text-xs text-muted-foreground">
              {contextEvent.model ?? 'unknown model'}
              {contextEvent.provider ? ` · ${contextEvent.provider}` : ''}
            </p>
          )}
        </Panel>
      )}

      <DurableExecution task={task} />
      <WorkspaceDelivery task={task} />
    </>
  )
}
