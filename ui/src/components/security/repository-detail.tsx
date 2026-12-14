import { Link } from '@tanstack/react-router'
import { ArrowLeft } from 'lucide-react'
import { toast } from 'sonner'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { SectionHeader } from '@/components/ui/section-header'
import { Stat, StatStrip } from '@/components/ui/stat-strip'
import { Skeleton } from '@/components/ui/skeleton'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { AccessErrorView, NotFoundView } from '@/components/common/not-found-page'
import { ListAccessError } from '@/components/ui/list-access-error'
import { StatusProblemAlert } from '@/components/common/status-problem-alert'
import { statusProblem } from '@/components/common/status-problem'
import { useAllFindings, useDroppedFindings, useRepositoryScan, useReviewSlices, useRunSecurityScan, useScanRuns } from '@/hooks/use-security'
import { ThreatModelEditor } from './threat-model-editor'
import { RecommendedFindings } from './recommended-findings'
import { FindingTable } from './finding-table'
import { FindingCountBadges, SeverityBar } from './finding-count-badges'
import { isForbiddenError, isNotFoundError } from '@/lib/api-client'
import { repositoryDisplayName } from '@/lib/repository-name'
import { timeAgo } from '@/lib/time'
import { useUIStore } from '@/stores/ui'
import type { RepositoryScan } from '@/schemas/security'

export function RepositoryDetail({ repositoryName }: { repositoryName: string }) {
  const namespace = useUIStore((s) => s.namespace)
  const { data: repo, isLoading, error } = useRepositoryScan(repositoryName)

  if (isLoading) {
    return <Skeleton className="h-96 w-full" />
  }

  const backToSecurity = (
    <Button asChild variant="outline">
      <Link to="/security"><ArrowLeft className="mr-1 h-4 w-4" />Back to Security</Link>
    </Button>
  )

  if (isForbiddenError(error) || (error && !isNotFoundError(error) && !repo)) {
    return <AccessErrorView title="Could not load repository" resource={`repository ${repositoryName}`} error={error} action={backToSecurity} />
  }

  if (isNotFoundError(error) || !repo) {
    return (
      <NotFoundView
        title="Repository not found"
        headline={`No repository named "${repositoryName}" in ${namespace}`}
        hint="It may have been deleted, or it belongs to another namespace."
        action={backToSecurity}
      />
    )
  }

  return <RepositoryDetailContent repositoryName={repositoryName} repo={repo} />
}

function RepositoryDetailContent({ repositoryName, repo }: { repositoryName: string; repo: RepositoryScan }) {
  const findings = useAllFindings(repositoryName)
  const scanRuns = useScanRuns(repositoryName)
  const reviewSlices = useReviewSlices(repositoryName)
  const droppedFindings = useDroppedFindings(repositoryName, repo.status?.lastScanID)
  const runScan = useRunSecurityScan(repositoryName)
  const latestDropped = droppedFindings.data?.items ?? []
  const droppedByLayer = latestDropped.reduce<Record<string, number>>((acc, item) => {
    const layer = item.layer || 'unknown'
    acc[layer] = (acc[layer] ?? 0) + 1
    return acc
  }, {})
  const topDroppedReasons = Object.entries(latestDropped.reduce<Record<string, number>>((acc, item) => {
    acc[item.reason] = (acc[item.reason] ?? 0) + 1
    return acc
  }, {})).sort((a, b) => b[1] - a[1]).slice(0, 3)

  const problem = statusProblem(repo.status)

  const sliceCount = reviewSlices.error && !reviewSlices.data ? '—' : reviewSlices.data?.items?.length ?? 0
  const acceptedCount = scanRuns.error && !scanRuns.data ? '—' : scanRuns.data?.items?.[0]?.acceptedFindings ?? 0
  const droppedCount = droppedFindings.error && !droppedFindings.data && !scanRuns.data ? '—' : droppedFindings.data?.items?.length ?? scanRuns.data?.items?.[0]?.droppedFindings ?? 0
  const tile = 'flex-[1_1_90px] px-4'

  return (
    <Page>
      <PageHeader
        mono
        title={repo.metadata.name}
        breadcrumb={
          <>
            <Link to="/security" className="font-medium hover:text-foreground">Security</Link>
            <span aria-hidden="true">/</span>
            <span>Detail</span>
          </>
        }
        meta={
          <>
            <Badge variant={repo.status?.phase === 'Ready' ? 'default' : 'secondary'}>{repo.status?.phase || 'Pending'}</Badge>
            <span className="font-mono">{repositoryDisplayName(repo.spec, repo.spec.repoURL)}</span>
            <span>Branch: {repo.spec.branch || 'main'}</span>
            <span>Last Successful Scan: {timeAgo(repo.status?.lastSuccessfulScanAt, { empty: 'Never' })}</span>
          </>
        }
        action={
          <Button
            onClick={async () => {
              try {
                await runScan.mutateAsync()
                toast.success('Manual scan started')
              } catch (error) {
                toast.error(`Failed to start scan: ${error instanceof Error ? error.message : 'Unknown error'}`)
              }
            }}
            disabled={runScan.isPending}
          >
            Scan Now
          </Button>
        }
      />

      {problem && <StatusProblemAlert problem={problem} />}

      <StatStrip>
        <Stat
          className={tile}
          value={repo.status?.findingCounts?.total ?? 0}
          label="Open Findings"
          note={
            <span className="flex flex-col gap-2">
              <SeverityBar counts={repo.status?.findingCounts} />
              <span className="flex flex-wrap gap-1 text-xs">
                <FindingCountBadges counts={repo.status?.findingCounts} />
              </span>
            </span>
          }
        />
        <Stat className={tile} value={repo.status?.threatModelVersion ?? 0} label="Threat Model Version" />
        <Stat className={tile} value={sliceCount} label="Review Slices" note="Deterministic repository review units" />
        <Stat className={tile} value={acceptedCount} label="Accepted Output" note="Latest scan v2 findings accepted" />
        <Stat
          className={tile}
          value={droppedCount}
          label="Dropped Output"
          note={
            <>
              Rejected model findings with diagnostics
              <span className="mt-2 flex flex-wrap gap-1 text-xs">
                {Object.entries(droppedByLayer).map(([layer, count]) => (
                  <Badge key={layer} variant="outline">{count} {layer}</Badge>
                ))}
              </span>
            </>
          }
        />
      </StatStrip>

      {latestDropped.length > 0 && (
        <section className="flex min-w-0 flex-col gap-3.5">
          <SectionHeader title="Scan Quality Diagnostics" />
          <p className="text-sm text-muted-foreground">Latest scan dropped findings by validation, filter, or cap layer. Samples are sanitized server-side.</p>
          <div className="grid gap-3 md:grid-cols-3">
            {latestDropped.slice(0, 6).map((item) => (
              <div key={item.id} className="rounded-[10px] border border-border p-3">
                <div className="flex items-center justify-between gap-2">
                  <Badge variant="secondary">{item.layer || 'unknown'}</Badge>
                  <span className="text-xs text-muted-foreground">{timeAgo(item.createdAt, { empty: 'Never' })}</span>
                </div>
                <div className="mt-2 text-[13px] text-muted-foreground [overflow-wrap:anywhere]">{item.reason}</div>
              </div>
            ))}
          </div>
          {topDroppedReasons.length > 0 && (
            <div className="flex flex-wrap gap-2 text-xs">
              {topDroppedReasons.map(([reason, count]) => (
                <Badge key={reason} variant="outline">{count}× {reason}</Badge>
              ))}
            </div>
          )}
        </section>
      )}

      <RecommendedFindings repositoryName={repositoryName} />
      <ThreatModelEditor repositoryName={repositoryName} />

      <section className="flex min-w-0 flex-col gap-3.5">
        <SectionHeader title="All Findings" />
        {findings.error && (isForbiddenError(findings.error) || !findings.data) ? (
          <ListAccessError error={findings.error} resource="findings" />
        ) : findings.isLoading ? (
          <Skeleton className="h-32 w-full" />
        ) : (
          <FindingTable findings={findings.data?.items ?? []} />
        )}
      </section>

      <section className="flex min-w-0 flex-col gap-3.5">
        <SectionHeader title="Recent Scan Runs" />
        {scanRuns.error && (isForbiddenError(scanRuns.error) || !scanRuns.data) ? (
          <ListAccessError error={scanRuns.error} resource="scan runs" />
        ) : scanRuns.isLoading ? (
          <Skeleton className="h-24 w-full" />
        ) : (scanRuns.data?.items ?? []).length === 0 ? (
          <div className="text-sm text-muted-foreground">No scan runs yet.</div>
        ) : (
          <div className="flex flex-col gap-3">
            {(scanRuns.data?.items ?? []).map((run) => (
              <div key={run.id} className="rounded-[10px] border border-border p-4 text-sm">
                <div className="flex items-center justify-between gap-3">
                  <div className="font-mono font-semibold">{run.mode}</div>
                  <Badge variant={run.phase === 'succeeded' ? 'default' : 'secondary'}>{run.phase}</Badge>
                </div>
                <div className="mt-1 text-muted-foreground [overflow-wrap:anywhere]">{run.summary || run.taskName}</div>
                <div className="mt-2 text-xs text-muted-foreground">
                  Started {timeAgo(run.startedAt, { empty: 'Never' })} · Commits {run.commitCount ?? 0} · Slices {run.sliceCount ?? 0} · Accepted {run.acceptedFindings ?? 0} · Dropped {run.droppedFindings ?? 0} · Policy {run.scannerPolicyVersion || 'default'}
                </div>
              </div>
            ))}
          </div>
        )}
      </section>
    </Page>
  )
}
