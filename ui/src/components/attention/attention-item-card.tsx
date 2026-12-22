import { useState } from 'react'
import { Link } from '@tanstack/react-router'
import { toast } from 'sonner'
import { CircleHelp, Hand, OctagonX, PackageX, Radar } from 'lucide-react'
import { Card, CardContent } from '@/components/ui/card'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { useInboxDecision } from '@/hooks/use-attention'
import { useRunAgain } from '@/hooks/use-run-again'
import { cn } from '@/lib/utils'
import { timeAgo } from '@/lib/time'
import { attentionKindLabels, deadlineText } from '@/lib/attention-lanes'
import type { AttentionItem, AttentionKind, AttentionTaskRef } from '@/schemas/attention'

const kindStyle: Record<AttentionKind, { icon: typeof Hand; rail: string; text: string }> = {
  approval: { icon: Hand, rail: 'border-status-running', text: 'text-status-running' },
  outcomeUnknown: { icon: CircleHelp, rail: 'border-status-finalizing', text: 'text-status-finalizing' },
  failed: { icon: OctagonX, rail: 'border-status-failed', text: 'text-status-failed' },
  podWaiting: { icon: PackageX, rail: 'border-status-pending', text: 'text-status-pending' },
  monitorBlocked: { icon: Radar, rail: 'border-border', text: 'text-muted-foreground' },
}

const sourceLabel = { parked: 'Parked sign-off', brokered: 'Brokered tool', worker: 'Agent tool' } as const

function DeclineButton({ item }: { item: AttentionItem }) {
  const decision = useInboxDecision()
  const [settled, setSettled] = useState<string | null>(null)
  const approval = item.approval
  const task = item.task
  if (!approval || !task || approval.canDecline !== true) return null
  if (settled) return <span className="text-sm text-muted-foreground" role="status">{settled}</span>
  const decline = () => {
    decision.mutate(
      { taskName: task.name, taskUID: task.uid, approvalId: approval.id, decision: 'decline' },
      {
        onSuccess: (result) => {
          if (result.outcome === 'alreadyDecided') {
            setSettled('Already decided')
            toast.info(`Approval on ${task.name} was already decided`)
          } else {
            setSettled('Declined')
            toast.success(`Declined the request on ${task.name}`)
          }
        },
        onError: (error) => toast.error(`Could not decline: ${error instanceof Error ? error.message : 'request failed'}`),
      },
    )
  }
  return (
    <Button size="sm" variant="outline" onClick={decline} disabled={decision.isPending}>
      {decision.isPending ? 'Declining…' : 'Decline'}
    </Button>
  )
}

function RunAgainButton({ task }: { task: AttentionTaskRef }) {
  const { runAgainFromRef, isPending } = useRunAgain()
  return (
    <Button size="sm" variant="outline" disabled={isPending} onClick={() => void runAgainFromRef(task)}>
      {isPending ? 'Starting…' : 'Run again'}
    </Button>
  )
}

function ItemActions({ item }: { item: AttentionItem }) {
  const task = item.task
  if (item.kind === 'approval' && task) {
    return (
      <>
        <Button asChild size="sm">
          <Link to="/tasks/$taskId" params={{ taskId: task.name }} search={{ tab: 'approvals', approvalId: item.approval?.id, taskUid: task.uid }}>Review and approve</Link>
        </Button>
        <DeclineButton item={item} />
      </>
    )
  }
  if (item.kind === 'failed' && task) {
    return (
      <>
        <RunAgainButton task={task} />
        <Button asChild size="sm" variant="outline">
          <Link to="/tasks/$taskId" params={{ taskId: task.name }} search={{ tab: 'logs' }}>Logs</Link>
        </Button>
      </>
    )
  }
  if (task) {
    return (
      <Button asChild size="sm" variant="outline">
        <Link to="/tasks/$taskId" params={{ taskId: task.name }}>Open</Link>
      </Button>
    )
  }
  if (item.monitor) {
    return (
      <Button asChild size="sm" variant="outline">
        <Link to="/monitors/$monitorId" params={{ monitorId: item.monitor.name }}>Open</Link>
      </Button>
    )
  }
  return null
}

function ItemTitle({ item }: { item: AttentionItem }) {
  const text = <span className="text-sm font-medium leading-snug">{item.summary}</span>
  const cls = 'block rounded-sm underline-offset-2 hover:underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring'
  if (item.task) {
    return (
      <Link to="/tasks/$taskId" params={{ taskId: item.task.name }} search={{ tab: item.kind === 'approval' ? 'approvals' : undefined }} className={cls}>
        {text}
      </Link>
    )
  }
  if (item.monitor) {
    return <Link to="/monitors/$monitorId" params={{ monitorId: item.monitor.name }} className={cls}>{text}</Link>
  }
  return <p>{text}</p>
}

export function AttentionItemCard({ item, className, actions = false }: { item: AttentionItem; className?: string; actions?: boolean }) {
  const style = kindStyle[item.kind] ?? kindStyle.monitorBlocked
  const Icon = style.icon
  const label = attentionKindLabels[item.kind] ?? item.kind
  const due = deadlineText(item.deadline)
  const body = (
    <Card className={cn('gap-0 py-3 border-l-4 transition-all hover:shadow-md motion-safe:hover:-translate-y-0.5', style.rail, className)}>
      <CardContent className="px-3 py-0 space-y-1.5">
        <div className="flex items-center justify-between gap-2">
          <span className={cn('inline-flex items-center gap-1.5 text-xs font-medium', style.text)}>
            <Icon className="size-3.5" aria-hidden="true" />
            {label}
          </span>
          {due && (
            <span className={cn('text-xs tabular-nums', due === 'overdue' ? 'text-status-failed' : 'text-muted-foreground')}>{due}</span>
          )}
        </div>
        {actions ? <ItemTitle item={item} /> : <p className="text-sm font-medium leading-snug">{item.summary}</p>}
        <div className="flex items-center gap-2 text-xs text-muted-foreground flex-wrap">
          {item.task && <span className="font-mono truncate" title={item.task.name}>{item.task.name}</span>}
          {item.monitor && <span className="font-mono truncate" title={item.monitor.name}>{item.monitor.name}</span>}
          {item.approval && <Badge variant="outline">{sourceLabel[item.approval.source] ?? item.approval.source}</Badge>}
          <span>{timeAgo(item.since)}</span>
        </div>
        {actions && (
          <div className="flex flex-wrap items-center gap-2 pt-1.5">
            <ItemActions item={item} />
          </div>
        )}
      </CardContent>
    </Card>
  )
  if (actions) return body
  if (item.task) {
    return (
      <Link
        to="/tasks/$taskId"
        params={{ taskId: item.task.name }}
        search={{ tab: item.kind === 'approval' ? 'approvals' : undefined }}
        className="block"
        aria-label={`${label}: ${item.summary} (${item.task.name})`}
      >
        {body}
      </Link>
    )
  }
  if (item.monitor) {
    return (
      <Link to="/monitors/$monitorId" params={{ monitorId: item.monitor.name }} className="block" aria-label={`${label}: ${item.summary}`}>
        {body}
      </Link>
    )
  }
  return body
}
