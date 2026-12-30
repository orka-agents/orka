import { useState } from 'react'
import { toast } from 'sonner'
import { SectionHeader } from '@/components/ui/section-header'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { ListAccessError } from '@/components/ui/list-access-error'
import { useThreatModel, useUpdateThreatModel } from '@/hooks/use-security'
import { isConflictError, isNotFoundError } from '@/lib/api-client'
import { useUIStore } from '@/stores/ui'

export function ThreatModelEditor({ repositoryName }: { repositoryName: string }) {
  const namespace = useUIStore((s) => s.namespace)
  return <ThreatModelEditorContent key={`${namespace}/${repositoryName}`} repositoryName={repositoryName} />
}

function ThreatModelEditorContent({ repositoryName }: { repositoryName: string }) {
  const { data, isLoading, error, refetch } = useThreatModel(repositoryName)
  const updateThreatModel = useUpdateThreatModel(repositoryName)
  const [content, setContent] = useState('')
  const [initialized, setInitialized] = useState(false)
  const [baseVersion, setBaseVersion] = useState(0)
  const [conflict, setConflict] = useState(false)
  const [reloading, setReloading] = useState(false)

  if (data !== undefined && !initialized) {
    setContent(data.content)
    setBaseVersion(data.version)
    setInitialized(true)
  }

  const notFound = isNotFoundError(error)
  const baseKnown = data !== undefined || notFound || initialized
  const loadFailed = !baseKnown && error != null

  const save = async () => {
    try {
      const saved = await updateThreatModel.mutateAsync({ content, source: 'edited', expectedVersion: baseVersion })
      if (saved) setBaseVersion(saved.version)
      setConflict(false)
      toast.success('Threat model saved')
    } catch (saveError) {
      if (isConflictError(saveError)) {
        setConflict(true)
        void refetch()
        return
      }
      toast.error(`Failed to save threat model: ${saveError instanceof Error ? saveError.message : 'Unknown error'}`)
    }
  }

  const reloadLatest = async () => {
    setReloading(true)
    const result = await refetch()
    setReloading(false)
    if (result.data) {
      setContent(result.data.content)
      setBaseVersion(result.data.version)
      setConflict(false)
    } else {
      toast.error(`Failed to reload threat model: ${result.error instanceof Error ? result.error.message : 'Unknown error'}`)
    }
  }

  return (
    <section className="flex min-w-0 flex-col gap-3.5">
      <SectionHeader title="Threat Model" />
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="min-w-0 flex-1 basis-64 text-sm text-muted-foreground">
          Edit the generated threat model to guide future scans and patch prioritization.
        </p>
        <Button onClick={save} disabled={updateThreatModel.isPending || !baseKnown}>Save</Button>
      </div>
      {isLoading && !initialized ? (
        <Skeleton className="h-72 w-full" />
      ) : (
        <div className="flex flex-col gap-2">
          {loadFailed && (
            <ListAccessError
              error={error}
              resource="the threat model"
              action={<Button type="button" variant="outline" size="sm" onClick={() => void refetch()}>Retry</Button>}
            />
          )}
          {notFound && (
            <div className="rounded-[10px] border border-dashed border-border bg-well p-3 text-sm text-muted-foreground">
              No threat model has been generated yet. You can save your own notes now or wait for the first scan to produce one.
            </div>
          )}
          {conflict && (
            <div role="alert" className="flex flex-col gap-3 rounded-[10px] border border-destructive/40 bg-destructive/10 p-3 text-sm sm:flex-row sm:items-center sm:justify-between">
              <p>
                The threat model changed since you loaded it, so your edits were not saved. They are still in the editor:
                copy anything you want to keep, then reload the latest version and apply it again.
              </p>
              <Button type="button" variant="outline" size="sm" onClick={reloadLatest} disabled={reloading}>
                Reload latest
              </Button>
            </div>
          )}
          <textarea
            aria-label="Threat model"
            value={content}
            disabled={!baseKnown}
            onChange={(event) => {
              setContent(event.target.value)
              setInitialized(true)
            }}
            className="min-h-72 w-full rounded-lg bg-code p-5 font-mono text-[13px] leading-[1.65] text-code-foreground outline-none placeholder:text-code-foreground/60 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring disabled:cursor-not-allowed disabled:opacity-50"
            placeholder="Document trust boundaries, auth assumptions, key assets, external integrations, and the attack surfaces worth prioritizing."
          />
        </div>
      )}
    </section>
  )
}
