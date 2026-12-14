import { useNavigate } from '@tanstack/react-router'
import { cn } from '@/lib/utils'
import { phaseStyle, typeStyle } from '@/lib/task-status'
import { StatusDot } from '@/components/ui/status-dot'
import { useTaskChildren } from '@/hooks/use-tasks'
import type { Task, TaskPhase, TaskType, ExecutionEvent } from '@/schemas/task'

interface GraphNode {
  name: string
  agent?: string
  phase?: TaskPhase | string
  type?: TaskType | string
  children: GraphNode[]
  telemetry?: string
  result?: string
}

function buildGraph(task: Task, events: ExecutionEvent[] = [], childTasks: Task[] = []): GraphNode {
  const childMessages = new Map(childTasks.map((child) => [child.metadata.name, child.status?.message]))
  const children = (task.status?.childTasks ?? []).map((c) => ({
    name: c.name,
    agent: c.agent,
    phase: c.phase,
    result: c.result || (c.phase === 'Failed' ? childMessages.get(c.name) : undefined),
    children: [] as GraphNode[],
  }))
  const latestModelEvent = [...events]
    .reverse()
    .find((event) => event.type === 'ModelRequestCompleted')
  return {
    name: task.metadata.name,
    agent: task.spec.agentRef?.name,
    phase: task.status?.phase,
    type: task.spec.type,
    telemetry: latestModelEvent
      ? [latestModelEvent.model, latestModelEvent.provider]
          .filter(Boolean)
          .join(' · ')
      : undefined,
    children,
  }
}

function TreeNode({
  node,
  depth,
  last,
  onNavigate,
}: {
  node: GraphNode
  depth: number
  last: boolean
  onNavigate: (name: string) => void
}) {
  const phase = phaseStyle(node.phase)
  const phaseLabel =
    typeof node.phase === 'string' && node.phase ? node.phase : phase.label
  const type = node.type ? typeStyle(node.type) : undefined
  const TypeIcon = type?.icon
  const hasChildren = node.children.length > 0
  const root = depth === 0

  return (
    <li
      role="treeitem"
      aria-label={`${node.name} (${phaseLabel})`}
      className={cn('relative flex flex-col', !root && 'ml-7 pt-3.5 pl-[30px]')}
    >
      {!root && (
        <>
          <span
            aria-hidden="true"
            className={cn('absolute top-0 left-0 w-0.5 bg-foreground', last ? 'h-[calc(50%+8px)]' : 'h-full')}
          />
          <span aria-hidden="true" className="absolute top-[calc(50%+6px)] left-0 h-0.5 w-[30px] bg-foreground" />
        </>
      )}
      <button
        type="button"
        onClick={() => onNavigate(node.name)}
        className={cn(
          'group flex w-full min-w-0 flex-col gap-2 rounded-[10px] bg-background px-[18px] py-4 text-left transition-colors',
          root ? 'border-2 border-foreground' : 'border border-border',
          'hover:bg-well focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring',
        )}
      >
        <span className="flex w-full min-w-0 flex-wrap items-center gap-x-3 gap-y-2">
          <StatusDot phase={node.phase} hideLabel />
          {TypeIcon && (
            <TypeIcon
              className={cn('size-3.5 shrink-0', type?.textClass)}
              aria-hidden="true"
            />
          )}
          <span className="min-w-0 truncate font-mono text-[15px] font-semibold" title={node.name}>
            {node.name}
          </span>
          <span
            className={cn(
              'label-mono ml-auto shrink-0 font-semibold',
              phase.textClass,
            )}
          >
            {phaseLabel}
          </span>
        </span>
        {(node.agent || node.telemetry) && (
          <span className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 font-mono text-[13px] text-muted-foreground">
            {node.agent && (
              <span className="truncate" title={node.agent}>
                {node.agent}
              </span>
            )}
            {node.telemetry && (
              <span className="truncate" title={node.telemetry}>
                {node.telemetry}
              </span>
            )}
          </span>
        )}
        {node.result && (
          <span
            className={cn(
              'truncate rounded-full px-2 py-0.5 text-xs',
              node.phase === 'Failed'
                ? 'bg-status-failed-bg text-status-failed'
                : node.phase === 'Succeeded'
                  ? 'bg-status-succeeded-bg text-status-succeeded'
                  : 'bg-well text-muted-foreground',
            )}
            title={node.result}
          >
            {node.phase === 'Failed' ? `Failed: ${node.result}` : node.result}
          </span>
        )}
      </button>
      {hasChildren && (
        <ul role="group" className="flex flex-col">
          {node.children.map((child, index) => (
            <TreeNode
              key={child.name}
              node={child}
              depth={depth + 1}
              last={index === node.children.length - 1}
              onNavigate={onNavigate}
            />
          ))}
        </ul>
      )}
    </li>
  )
}

interface ExecutionGraphProps {
  task: Task
  onSelect?: (taskName: string) => void
  className?: string
  events?: ExecutionEvent[]
}

export function ExecutionGraph({
  task,
  onSelect,
  className,
  events = [],
}: ExecutionGraphProps) {
  const navigate = useNavigate()
  const needsChildReasons = (task.status?.childTasks ?? []).some((c) => c.phase === 'Failed' && !c.result)
  const { data: childList } = useTaskChildren(task.metadata.name, needsChildReasons, task.metadata.uid)
  const root = buildGraph(task, events, needsChildReasons ? childList?.items : undefined)

  const handleNavigate = (name: string) => {
    if (onSelect) onSelect(name)
    else navigate({ to: '/tasks/$taskId', params: { taskId: name } })
  }

  return (
    <ul
      role="tree"
      aria-label="Task execution graph"
      className={cn('flex flex-col', className)}
    >
      <TreeNode node={root} depth={0} last onNavigate={handleNavigate} />
    </ul>
  )
}
