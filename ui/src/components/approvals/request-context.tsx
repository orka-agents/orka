import { Link } from '@tanstack/react-router'
import { ChevronRight } from 'lucide-react'
import { DefinitionList } from '@/components/ui/definition-list'
import { formatTimestamp } from '@/lib/time'
import type { AttentionItem } from '@/schemas/attention'
import type { Approval } from '@/schemas/execution-event'
import type { Task } from '@/schemas/task'

export function RequestContext({ item, task, approval }: { item: AttentionItem; task?: Task; approval?: Approval }) {
  const agent = task?.spec.agentRef?.name
  const tool = approval?.targetTool ?? item.approval?.targetTool
  const inputs = approval?.targetArgsPreview
  return (
    <div className="border-t pt-4">
      <DefinitionList
        className="grid-cols-[auto_minmax(0,1fr)] gap-x-6 gap-y-2"
        items={[
          ...(agent ? [{ term: 'Agent', value: agent, mono: true }] : []),
          ...(item.task ? [{
            term: 'Task',
            value: <Link to="/tasks/$taskId" params={{ taskId: item.task.name }} className="underline-offset-2 hover:underline">{item.task.name}</Link>,
            mono: true,
          }] : []),
          ...(item.monitor ? [{ term: 'Monitor', value: item.monitor.name, mono: true }] : []),
          ...(tool ? [{ term: 'Tool', value: tool, mono: true }] : []),
          ...(item.deadline ? [{ term: 'Deadline', value: formatTimestamp(item.deadline) }] : []),
          ...(!item.approval ? [{ term: 'Since', value: formatTimestamp(item.since) }] : []),
        ]}
      />
      {inputs !== undefined && (
        <details className="group mt-2">
          <summary className="flex w-fit cursor-pointer list-none items-center gap-1.5 rounded py-2 text-sm font-medium underline-offset-4 hover:underline focus-visible:outline-2 focus-visible:outline-ring">
            <ChevronRight aria-hidden="true" className="size-4 transition-transform group-open:rotate-90" />
            Proposed inputs
          </summary>
          <pre tabIndex={0} role="region" aria-label="Proposed inputs" className="max-h-56 overflow-auto rounded-md bg-well p-4 font-mono text-[13px] leading-relaxed whitespace-pre-wrap [overflow-wrap:anywhere] focus-visible:outline-2 focus-visible:outline-ring">
            {JSON.stringify(inputs, null, 2)}
          </pre>
        </details>
      )}
    </div>
  )
}
