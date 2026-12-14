import { Link } from '@tanstack/react-router'
import { SectionHeader } from '@/components/ui/section-header'
import { Skeleton } from '@/components/ui/skeleton'
import { AttentionItemCard } from '@/components/attention/attention-item-card'
import { useAttention } from '@/hooks/use-attention'
import { isForbiddenError } from '@/lib/api-client'
import type { AttentionKind } from '@/schemas/attention'
import { attentionKindLabels, attentionSourceNotes, incompleteText, needsYouEmptyText } from '@/lib/attention-lanes'

const kinds: AttentionKind[] = ['approval', 'outcomeUnknown', 'failed', 'podWaiting', 'monitorBlocked']

export function NeedsYouCard({ limit = 5 }: { limit?: number }) {
  const { data: cached, isLoading, error } = useAttention(limit, 30000)
  const shownError = error && (isForbiddenError(error) || !cached) ? error : null
  const staleError = error && !shownError ? error : null
  const data = shownError ? undefined : cached
  const items = data?.items ?? []
  const notes = data ? attentionSourceNotes(data.sources) : undefined

  return (
    <section aria-label="Needs you" id="needs-you" className="flex min-w-0 flex-col gap-4">
      <SectionHeader
        title="Needs you"
        count={data ? `${data.total.toLocaleString()}${data.incomplete ? '+' : ''}` : undefined}
        caption={
          <span className="flex items-center gap-4">
            <Link to="/approvals" className="text-primary underline">All approvals</Link>
            <Link to="/kanban" search={{ view: 'attention' }} className="text-primary underline">Attention board</Link>
          </span>
        }
      />
      <div className="space-y-3">
        {isLoading ? (
          <div className="space-y-2">
            <Skeleton className="h-16 w-full" />
            <Skeleton className="h-16 w-full" />
          </div>
        ) : shownError ? (
          <p className="text-sm text-muted-foreground" role="alert">
            {isForbiddenError(shownError) ? 'Your token cannot list tasks in this namespace.' : `Could not load attention items (${shownError instanceof Error ? shownError.message : "request failed"}).`}
          </p>
        ) : items.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            {needsYouEmptyText(notes)}.
          </p>
        ) : (
          <>
            <p className="text-xs text-muted-foreground">{kinds
                .filter((kind) => (data?.counts[kind] ?? 0) > 0)
                .map((kind) => `${data?.counts[kind]} ${attentionKindLabels[kind].toLowerCase()}`)
                .join(' · ')}</p>
            <div className="grid grid-cols-[repeat(auto-fit,minmax(min(400px,100%),1fr))] gap-4">
              {items.map((item) => <AttentionItemCard key={item.id} item={item} actions />)}
            </div>
          </>
        )}
        {staleError && (
          <p className="text-xs text-status-failed" role="status">
            Couldn't refresh attention items ({staleError instanceof Error ? staleError.message : 'request failed'}). Showing the last loaded list.
          </p>
        )}
        {data?.incomplete && (
          <p className="text-xs text-status-failed" role="status">{incompleteText(data.incompleteReasons)}</p>
        )}
        {notes?.approvalsNote && (
          <p className="text-xs text-status-failed" role="status">
            {notes.approvalsNote} {notes.approvalsPartial ? 'Those Tasks are not listed.' : 'Tasks waiting for approval are not listed.'}
          </p>
        )}
        {notes?.monitorsNote && <p className="text-xs text-muted-foreground">{notes.monitorsNote}</p>}
      </div>
    </section>
  )
}
