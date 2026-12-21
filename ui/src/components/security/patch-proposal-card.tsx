import { Badge } from '@/components/ui/badge'
import { DefinitionList } from '@/components/ui/definition-list'
import type { PatchProposal } from '@/schemas/security'
import { timeAgo } from '@/lib/time'

export function PatchProposalCard({ proposal }: { proposal: PatchProposal }) {
  const items = [
    { term: 'Task', value: proposal.taskName, mono: true },
    { term: 'Created', value: timeAgo(proposal.createdAt) },
    ...(proposal.reason ? [{ term: 'Reason', value: <span className="text-destructive">{proposal.reason}</span> }] : []),
    ...(proposal.diffArtifact ? [{ term: 'Diff artifact', value: proposal.diffArtifact, mono: true }] : []),
    ...(proposal.summaryArtifact ? [{ term: 'Summary artifact', value: proposal.summaryArtifact, mono: true }] : []),
  ]
  return (
    <div className="flex flex-col gap-3 rounded-[10px] border border-border p-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="font-mono text-sm font-semibold [overflow-wrap:anywhere]">{proposal.branch}</span>
        <Badge variant={proposal.status === 'succeeded' || proposal.status === 'pr_opened' ? 'default' : 'secondary'}>
          {proposal.status}
        </Badge>
      </div>
      <DefinitionList items={items} />
      {proposal.prURL && (
        <a href={proposal.prURL} target="_blank" rel="noreferrer" className="text-sm font-medium text-primary hover:underline">
          Open PR #{proposal.prNumber}
        </a>
      )}
    </div>
  )
}
