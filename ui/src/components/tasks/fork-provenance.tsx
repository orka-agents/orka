import { Link } from '@tanstack/react-router'
import { SectionHeader } from '@/components/ui/section-header'
import { Badge } from '@/components/ui/badge'
import { ArrowRight } from 'lucide-react'

const ANNOTATION_FORK_SOURCE_TASK = 'orka.ai/fork-source-task'
const ANNOTATION_FORK_SOURCE_SEQ = 'orka.ai/fork-source-seq'
const ANNOTATION_FORK_CONTEXT_TRUNCATED = 'orka.ai/fork-context-truncated'

export interface ForkProvenanceProps {
  annotations?: Record<string, string>
}

export function ForkProvenance({ annotations }: ForkProvenanceProps) {
  const sourceTask = annotations?.[ANNOTATION_FORK_SOURCE_TASK]
  if (!sourceTask) return null

  const sourceSeq = annotations?.[ANNOTATION_FORK_SOURCE_SEQ]
  const truncated = annotations?.[ANNOTATION_FORK_CONTEXT_TRUNCATED] === 'true'

  return (
    <section data-testid="fork-provenance" className="flex flex-col gap-3.5">
      <SectionHeader title="Fork provenance" />
      <div className="space-y-2 text-sm">
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-muted-foreground">Forked from</span>
          <Link
            to="/tasks/$taskId"
            params={{ taskId: sourceTask }}
            className="inline-flex items-center gap-1 font-mono text-primary hover:underline"
          >
            {sourceTask} <ArrowRight className="h-3 w-3" />
          </Link>
          {sourceSeq && (
            <Badge variant="outline" className="font-mono text-[10px]">after #{sourceSeq}</Badge>
          )}
        </div>
        {truncated && (
          <p className="text-xs text-muted-foreground">
            The forked context was truncated to a bounded window of prior events.
          </p>
        )}
      </div>
    </section>
  )
}
