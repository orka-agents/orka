import { useRef, useState } from 'react'
import { toast } from 'sonner'
import { SectionHeader } from '@/components/ui/section-header'
import { Input } from '@/components/ui/input'
import { cn } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { ShieldCheck, Check, X, Clock, RefreshCw } from 'lucide-react'
import { useTaskApprovals, useDecideApproval } from '@/hooks/use-execution-events'
import { ApiError, isForbiddenError } from '@/lib/api-client'
import type { Approval } from '@/schemas/execution-event'
import type { TaskPhase } from '@/schemas/task'
import { formatTimestamp } from '@/lib/time'
import { isTaskInFlight, isTaskTerminal } from '@/lib/task-phase'

function statusStyle(status: string): { className: string; live: boolean; label: string } {
  switch (status) {
    case 'pending':
      return { className: 'text-status-running', live: true, label: 'Pending' }
    case 'approved':
      return { className: 'text-status-succeeded', live: false, label: 'Approved' }
    case 'declined':
      return { className: 'text-status-failed', live: false, label: 'Declined' }
    case 'expired':
      return { className: 'text-status-pending', live: false, label: 'Expired' }
    case 'cancelled':
      return { className: 'text-muted-foreground', live: false, label: 'Cancelled' }
    default:
      return { className: 'text-muted-foreground', live: false, label: status || 'unknown' }
  }
}

function ApprovalStatusBadge({ status }: { status: string }) {
  const { className, live, label } = statusStyle(status)
  return (
    <Badge variant="outline" className={`gap-1.5 ${className}`}>
      <span
        aria-hidden="true"
        className={`inline-block size-1.5 rounded-full bg-current ${live ? 'motion-safe:animate-pulse-live' : ''}`}
      />
      {label}
    </Badge>
  )
}

function ApprovalCard({
  approval,
  taskId,
  taskTerminal,
  parkedApprovalId,
  taskUid,
}: {
  approval: Approval
  taskId: string
  taskTerminal?: boolean
  parkedApprovalId?: string
  taskUid?: string
}) {
  const decide = useDecideApproval(taskId, taskUid)
  const [reason, setReason] = useState('')
  const [conflict, setConflict] = useState<string | null>(null)
  const headingRef = useRef<HTMLHeadingElement>(null)
  const isPending = approval.status === 'pending'
  const closed = !!taskTerminal && approval.id !== parkedApprovalId
  const actionable = isPending && !closed
  const submitting = decide.isPending

  async function submit(decision: 'approve' | 'decline') {
    if (submitting) return
    setConflict(null)
    try {
      const updated = await decide.mutateAsync({
        approvalId: approval.id,
        decision,
        reason: reason.trim() || undefined,
      })
      toast.success(`Decision recorded: ${statusStyle(updated.status).label}`)
      headingRef.current?.focus()
    } catch (err) {
      if (err instanceof ApiError && (err.status === 409 || err.status === 410)) {
        setConflict(err.message || 'This approval was already decided.')
        toast.error('Approval already decided')
        headingRef.current?.focus()
      } else {
        const message = err instanceof Error ? err.message : 'Unknown error'
        setConflict(message)
        toast.error(`Failed to record decision: ${message}`)
      }
    }
  }

  return (
    <article
      data-testid="approval-card"
      className={cn(
        'space-y-3.5 rounded-[10px] bg-background p-5',
        isPending ? 'border-2 border-foreground shadow-hard' : 'border border-border',
      )}
    >
        <div className="flex flex-wrap items-center gap-2">
          <ApprovalStatusBadge status={approval.status} />
          <h3
            ref={headingRef}
            tabIndex={-1}
            className="rounded-sm font-mono text-base font-bold outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            {approval.action || 'Action'}
          </h3>
          {approval.toolCallID && (
            <Badge variant="secondary" className="font-mono text-[11px]" title={approval.toolCallID}>
              call: {approval.toolCallID.length > 12 ? approval.toolCallID.slice(0, 12) + '…' : approval.toolCallID}
            </Badge>
          )}
          <Badge variant="secondary" className="ml-auto break-all font-mono text-[11px]">{approval.id}</Badge>
        </div>

        {isPending && approval.riskSummary && (
          <p className="break-words text-sm text-muted-foreground">{approval.riskSummary}</p>
        )}

        {approval.targetArgsPreview !== undefined && (
          <div className="space-y-1 text-xs">
            <p className="label-mono">Proposed inputs{approval.targetTool ? ` for ${approval.targetTool}` : ''}</p>
            <pre tabIndex={0} role="region" aria-label={`Proposed inputs for ${approval.targetTool || approval.action || approval.id}`} className="max-h-64 overflow-auto whitespace-pre-wrap rounded-lg bg-code p-4 font-mono text-[13px] leading-[1.65] text-code-foreground [overflow-wrap:anywhere]">
              {JSON.stringify(approval.targetArgsPreview, null, 2)}
            </pre>
            <p className="text-muted-foreground">Sensitive values are hidden. Approval applies to this exact call.</p>
          </div>
        )}

        {approval.executionOutcome && (
          <div className={`rounded-md px-3 py-2 text-xs ${approval.executionOutcome === 'unknown' ? 'bg-status-pending-bg text-status-pending' : 'bg-well'}`}>
            <p>Execution: {approval.executionOutcome.replace(/_/g, ' ')}</p>
            {approval.executionReason && <p className="mt-1 break-words">{approval.executionReason}</p>}
            {approval.executionOutcome === 'unknown' && <p className="mt-1">The action may have run. Check its outcome before trying again.</p>}
          </div>
        )}

        <div className="flex flex-wrap gap-x-6 gap-y-2 text-xs text-muted-foreground">
          {approval.createdAt && (
            <span>Requested <span className="font-mono font-medium tabular-nums text-foreground">{formatTimestamp(approval.createdAt, { empty: '', hour12: false })}</span></span>
          )}
          {approval.expiresAt && (
            <span className="inline-flex items-center gap-1">
              <Clock className="h-3 w-3" aria-hidden="true" />
              Expires <span className="font-mono font-medium tabular-nums text-foreground">{formatTimestamp(approval.expiresAt, { empty: '', hour12: false })}</span>
            </span>
          )}
          {approval.timeout && <span>Timeout {approval.timeout}</span>}
        </div>

        {!isPending && (approval.decisionActor || approval.decisionReason || approval.decisionTime) && (
          <div className="rounded-md bg-well px-3 py-2 text-xs">
            {approval.decisionActor && <div>Decided by <span className="font-medium">{approval.decisionActor}</span></div>}
            {approval.decisionTime && <div className="tabular-nums text-muted-foreground">{formatTimestamp(approval.decisionTime, { empty: '', hour12: false })}</div>}
            {approval.decisionReason && <div className="mt-1 break-words">{approval.decisionReason}</div>}
          </div>
        )}

        {conflict && isPending && (
          <p className="rounded-md border border-status-pending/40 bg-status-pending-bg px-3 py-2 text-xs text-status-pending">
            {conflict}
          </p>
        )}

        {isPending && closed && (
          <p className="rounded-md bg-well px-3 py-2 text-xs text-muted-foreground">
            This approval can no longer be decided because the task has completed.
          </p>
        )}

        {actionable && (
          <div className="space-y-2">
            <Input
              type="text"
              value={reason}
              onChange={(e) => setReason(e.target.value)}
              placeholder="Optional reason…"
              aria-label="Decision reason"
              disabled={submitting}
            />
            <div className="flex flex-wrap gap-2">
              <Button
                size="sm"
                onClick={() => submit('approve')}
                aria-disabled={submitting || undefined}
                className="aria-disabled:opacity-50"
                aria-label="Approve"
              >
                <Check className="mr-1 h-4 w-4" /> Approve
              </Button>
              <Button
                size="sm"
                variant="destructive"
                onClick={() => submit('decline')}
                aria-disabled={submitting || undefined}
                className="aria-disabled:opacity-50"
                aria-label="Decline"
              >
                <X className="mr-1 h-4 w-4" /> Decline
              </Button>
            </div>
          </div>
        )}
    </article>
  )
}

export function TaskApprovalPanel({
  taskId,
  taskPhase,
  taskUid,
  approvalId,
  expectedTaskUid,
  parkedApprovalId,
}: {
  taskId: string
  taskPhase?: TaskPhase
  taskUid?: string
  approvalId?: string
  expectedTaskUid?: string
  parkedApprovalId?: string
}) {
  const taskRunning = isTaskInFlight(taskPhase)
  const taskTerminal = isTaskTerminal(taskPhase)
  const { data, isLoading, error, refetch } = useTaskApprovals(taskId, {
    pollIntervalMs: 5000,
    taskRunning: taskRunning || parkedApprovalId !== undefined,
    taskTerminal: taskTerminal && !parkedApprovalId,
    taskUid,
  })

  if (isLoading) {
    return (
      <div className="space-y-3">
        <Skeleton className="h-6 w-40" />
        <Skeleton className="h-24 w-full" />
      </div>
    )
  }

  if (error && (isForbiddenError(error) || !data?.approvals?.length)) {
    const notImplemented = error instanceof ApiError && error.status === 501
    return (
      <EmptyState
        icon={ShieldCheck}
        headline={
          notImplemented
            ? 'Execution event storage is not enabled on this server.'
            : 'Failed to load approvals.'
        }
        action={
          !notImplemented && (
            <Button variant="outline" size="sm" onClick={() => void refetch()}>
              <RefreshCw className="mr-1 h-3 w-3" /> Retry
            </Button>
          )
        }
      />
    )
  }

  const targeted = approvalId !== undefined || expectedTaskUid !== undefined
  const all = data?.approvals ?? []
  const approvals = targeted ? all.filter((approval) => approval.id === approvalId) : all
  const replaced = data?.taskUID && taskUid && data.taskUID !== taskUid
  if (replaced || (targeted && (!approvalId || !expectedTaskUid || expectedTaskUid !== taskUid || !approvals.length))) {
    return (
      <EmptyState
        icon={ShieldCheck}
        headline="Request unavailable"
        hint="This approval no longer belongs to the current task or is unavailable in this namespace."
      />
    )
  }
  const pending = approvals.filter((a) => a.status === 'pending')
  if (approvals.length === 0) {
    return (
      <EmptyState
        icon={ShieldCheck}
        headline="No approvals requested."
        hint="High-risk actions that require human approval will appear here."
      />
    )
  }

  return (
    <div className="space-y-4" data-testid="approval-panel">
      <SectionHeader
        title="Approvals"
        caption={
          pending.length > 0 && (
            <Badge variant="outline" className="gap-1.5 text-status-running">
              <span aria-hidden="true" className="inline-block size-1.5 rounded-full bg-current motion-safe:animate-pulse-live" />
              {pending.length} pending
            </Badge>
          )
        }
      />
      {error && (
        <p role="status" className="text-sm text-status-failed">Couldn't refresh approvals ({error.message}). Showing the last loaded list.</p>
      )}
      {approvals.map((approval) => (
        <ApprovalCard
          key={JSON.stringify([taskUid ?? data?.taskUID, approval.id])}
          approval={approval}
          taskId={taskId}
          taskTerminal={taskTerminal}
          parkedApprovalId={parkedApprovalId}
          taskUid={taskUid ?? data?.taskUID}
        />
      ))}
    </div>
  )
}
