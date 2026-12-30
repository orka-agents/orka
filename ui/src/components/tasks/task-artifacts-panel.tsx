import { Download, FileText, AlertTriangle } from 'lucide-react'
import { toast } from 'sonner'
import { useTaskArtifacts, downloadTaskArtifact } from '@/hooks/use-task-artifacts'
import { ApiError, isForbiddenError } from '@/lib/api-client'
import { actionErrorMessage } from './action-error'
import type { ArtifactMetadata } from '@/schemas/artifact'
import { useUIStore } from '@/stores/ui'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { SectionHeader } from '@/components/ui/section-header'
import { EmptyState } from '@/components/ui/empty-state'
import { Skeleton } from '@/components/ui/skeleton'

function formatSize(size?: number) {
  if (size == null) return null
  if (size < 1024) return `${size} B`
  if (size < 1024 * 1024) return `${(size / 1024).toFixed(1)} KB`
  return `${(size / (1024 * 1024)).toFixed(1)} MB`
}

export function TaskArtifactsPanel({
  taskId,
  taskUid,
  refetchInterval = false,
}: {
  taskId: string
  taskUid?: string
  refetchInterval?: number | false
}) {
  const namespace = useUIStore((s) => s.namespace)
  const { data, isLoading, isFetching, error, refetch } = useTaskArtifacts(taskId, true, taskUid, refetchInterval)
  const artifacts = data?.artifacts ?? []
  const isUnsupported = error instanceof ApiError && error.status === 501
  const failed = error && !isUnsupported && (isForbiddenError(error) || !data)

  return (
    <section className="space-y-4">
      <SectionHeader title="Artifacts" count={artifacts.length > 0 ? artifacts.length : undefined} />
      {error && !isUnsupported && !failed && (
        <p role="status" className="text-sm text-status-failed">Couldn't refresh artifacts ({error.message}). Showing the last loaded list.</p>
      )}
      <div>
        {isLoading ? (
          <div className="space-y-2">
            <Skeleton className="h-12 w-full" />
            <Skeleton className="h-12 w-full" />
            <Skeleton className="h-12 w-full" />
          </div>
        ) : failed ? (
          <EmptyState
            icon={AlertTriangle}
            headline="Couldn't load artifacts"
            hint="The artifact list failed to load — this is a backend/permission error, not an empty result."
            action={
              <Button variant="outline" size="sm" onClick={() => void refetch()} disabled={isFetching}>Retry</Button>
            }
          />
        ) : artifacts.length === 0 ? (
          <EmptyState
            icon={FileText}
            headline="No artifacts"
            hint="Outputs uploaded by this task appear here."
          />
        ) : (
          <ul className="divide-y divide-border rounded-lg border">
            {artifacts.map((artifact: ArtifactMetadata) => {
              const size = formatSize(artifact.size)
              return (
                <li
                  key={artifact.filename}
                  className="flex flex-wrap items-center gap-x-3 gap-y-2 px-3 py-2.5"
                >
                  <FileText className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                  <span className="min-w-[min(100%,160px)] flex-1 font-mono text-[13px] [overflow-wrap:anywhere]">
                    {artifact.filename}
                  </span>
                  {size && (
                    <span className="shrink-0 font-mono text-xs text-muted-foreground">{size}</span>
                  )}
                  {artifact.contentType && (
                    <Badge variant="secondary" className="shrink-0">
                      {artifact.contentType}
                    </Badge>
                  )}
                  <Button
                    size="sm"
                    variant="outline"
                    aria-label={`Download ${artifact.filename}`}
                    onClick={() =>
                      downloadTaskArtifact(taskId, artifact.filename, namespace).catch((err: unknown) =>
                        toast.error(actionErrorMessage(`Failed to download ${artifact.filename}`, err)),
                      )
                    }
                  >
                    <Download className="size-4" aria-hidden="true" />
                    Download
                  </Button>
                </li>
              )
            })}
          </ul>
        )}
      </div>
    </section>
  )
}
