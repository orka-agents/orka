import { useMemo } from 'react'
import { useTaskResult } from '@/hooks/use-tasks'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Skeleton } from '@/components/ui/skeleton'
import { SectionHeader } from '@/components/ui/section-header'
import { GitBranch } from 'lucide-react'
import { DiffViewer } from './diff-viewer'
import { TaskFilesChanged } from './task-files-changed'
import { isForbiddenError, isNotFoundError } from '@/lib/api-client'
import { isTaskTerminal } from '@/lib/task-phase'
import type { TaskPhase } from '@/schemas/task'

interface StructuredResult {
  summary?: string
  diff?: string
  verdict?: string
  feedback?: string
  files?: string[]
  pushBranch?: string
}

const verdictStyles: Record<string, string> = {
  APPROVE: 'bg-status-succeeded text-background',
  REQUEST_CHANGES: 'bg-status-failed text-background',
  COMMENT: 'bg-status-pending text-background',
}

function tryParseStructuredResult(result: string): StructuredResult | null {
  try {
    const parsed: unknown = JSON.parse(result)
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) return null

    const candidate = parsed as Record<string, unknown>
    const stringFields = ['summary', 'diff', 'verdict', 'feedback', 'pushBranch'] as const
    for (const field of stringFields) {
      if (field in candidate && typeof candidate[field] !== 'string') return null
    }
    if (
      'files' in candidate &&
      (!Array.isArray(candidate.files) || !candidate.files.every((file) => typeof file === 'string'))
    ) {
      return null
    }

    const structured = candidate as StructuredResult
    if (stringFields.some((field) => structured[field]) || structured.files?.length) {
      return structured
    }
    return null
  } catch {
    return null
  }
}

const blockClassName = 'whitespace-pre-wrap break-words rounded-lg bg-well p-4 font-mono text-[13px] leading-[1.65]'

function StructuredResultView({ result }: { result: StructuredResult }) {
  return (
    <div className="space-y-5">
      {result.verdict && (
        <div>
          <span
            className={`label-mono inline-block rounded-md px-2.5 py-1 font-semibold ${verdictStyles[result.verdict] ?? 'bg-foreground text-background'}`}
            data-testid="verdict-badge"
          >
            {result.verdict}
          </span>
        </div>
      )}
      {result.summary && (
        <div>
          <h4 className="label-mono mb-2 text-muted-foreground">Summary</h4>
          <pre className={blockClassName}>{result.summary}</pre>
        </div>
      )}
      {result.feedback && (
        <div>
          <h4 className="label-mono mb-2 text-muted-foreground">Feedback</h4>
          <pre className={blockClassName}>{result.feedback}</pre>
        </div>
      )}
      {result.files && result.files.length > 0 && (
        <div className="space-y-3">
          <SectionHeader title="Files Changed" count={result.files.length} />
          <TaskFilesChanged files={result.files} />
        </div>
      )}
      {result.diff && (
        <div className="space-y-3">
          <SectionHeader title="Diff" />
          <DiffViewer diff={result.diff} />
        </div>
      )}
      {result.pushBranch && (
        <div className="flex items-center gap-2 text-sm text-muted-foreground">
          <GitBranch className="size-4" aria-hidden="true" />
          <span>Pushed to branch: <code className="rounded bg-well px-1.5 py-0.5 font-mono">{result.pushBranch}</code></span>
        </div>
      )}
    </div>
  )
}

interface TaskResultViewerProps {
  taskId: string
  taskPhase?: TaskPhase
  taskUid?: string
}

export function TaskResultViewer({ taskId, taskPhase, taskUid }: TaskResultViewerProps) {
  const terminal = isTaskTerminal(taskPhase)
  const { data, isLoading, isFetched, isFetching, error, refetch } = useTaskResult(taskId, terminal, taskUid)

  const resultText = data?.result
  const structured = useMemo(() => {
    if (!resultText) return null
    return tryParseStructuredResult(resultText)
  }, [resultText])

  if (isLoading) {
    return (
      <Card className="border-2 border-foreground">
        <CardHeader><CardTitle>Result</CardTitle></CardHeader>
        <CardContent>
          <div data-testid="result-loading" className="h-32 w-full">
            <Skeleton className="h-32 w-full" />
          </div>
        </CardContent>
      </Card>
    )
  }

  if (error && (isForbiddenError(error) || isNotFoundError(error) || !data)) {
    const unavailable = isNotFoundError(error)
    return (
      <Card className="border-2 border-foreground">
        <CardHeader className="flex flex-row items-center justify-between">
          <CardTitle>Result</CardTitle>
          <Button variant="outline" size="sm" onClick={() => refetch()} disabled={isFetching}>
            {unavailable ? (terminal ? 'Refresh' : 'Load Result') : 'Retry'}
          </Button>
        </CardHeader>
        <CardContent>
          <p className="text-sm text-muted-foreground" data-testid="result-error">
            {unavailable
              ? terminal ? 'No result was recorded for this task.' : 'No result available for this task yet.'
              : error.message}
          </p>
        </CardContent>
      </Card>
    )
  }

  if (!isFetched) {
    return (
      <Card className="border-2 border-foreground">
        <CardHeader className="flex flex-row items-center justify-between">
          <CardTitle>Result</CardTitle>
          <Button variant="outline" size="sm" onClick={() => refetch()}>Load Result</Button>
        </CardHeader>
      </Card>
    )
  }

  return (
    <Card className="border-2 border-foreground">
      <CardHeader className="flex flex-row items-center justify-between">
        <CardTitle>Result</CardTitle>
        <Button variant="outline" size="sm" onClick={() => refetch()} disabled={isFetching}>
          {isFetching ? 'Refreshing…' : 'Refresh'}
        </Button>
      </CardHeader>
      <CardContent className="space-y-3">
        {error && (
          <p role="status" className="text-sm text-status-failed">Couldn't refresh the result ({error.message}). Showing the last loaded one.</p>
        )}
        {structured ? (
          <StructuredResultView result={structured} />
        ) : (
          <pre className="overflow-x-auto whitespace-pre-wrap break-words rounded-lg bg-well p-4 font-mono text-[13px] leading-[1.65]">
            {data?.result ?? 'No result available'}
          </pre>
        )}
      </CardContent>
    </Card>
  )
}
