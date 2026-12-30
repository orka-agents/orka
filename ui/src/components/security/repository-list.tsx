import { Link } from '@tanstack/react-router'
import { Plus, RefreshCcw } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { ListAccessError } from '@/components/ui/list-access-error'
import { Stat, StatStrip } from '@/components/ui/stat-strip'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { useRepositoryScans, useRunSecurityScan } from '@/hooks/use-security'
import type { RepositoryScan } from '@/schemas/security'
import { timeAgo } from '@/lib/time'
import { statusProblem } from '@/components/common/status-problem'
import { FindingCountBadges, SeverityBar } from './finding-count-badges'

export function RepositoryList() {
  const { data, isLoading, error } = useRepositoryScans()
  const repositories = error ? [] : (data?.items ?? [])
  const totals = repositories.reduce(
    (acc, repo) => ({
      total: acc.total + (repo.status?.findingCounts?.total ?? 0),
      critical: acc.critical + (repo.status?.findingCounts?.critical ?? 0),
      high: acc.high + (repo.status?.findingCounts?.high ?? 0),
    }),
    { total: 0, critical: 0, high: 0 },
  )

  return (
    <Page>
      <PageHeader
        title="Security"
        description="Scans, threat models and findings for each repository. Worst first."
        action={
          <Button asChild>
            <Link to="/security/new"><Plus className="mr-2 h-4 w-4" />Add repository</Link>
          </Button>
        }
      />

      {!isLoading && !error && repositories.length > 0 && (
        <StatStrip>
          <Stat value={totals.total} label="Open findings" />
          <Stat value={totals.critical} label="Critical" tone={totals.critical > 0 ? 'failed' : 'default'} />
          <Stat value={totals.high} label="High" tone={totals.high > 0 ? 'pending' : 'default'} />
          <Stat value={repositories.length} label="Repositories" />
        </StatStrip>
      )}

      {error && !isLoading ? (
        <ListAccessError error={error} resource="security repositories" />
      ) : !isLoading && repositories.length === 0 ? (
        <EmptyState headline="No repositories configured for security scanning yet." />
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Repository</TableHead>
              <TableHead>Open</TableHead>
              <TableHead>By severity</TableHead>
              <TableHead>Scan</TableHead>
              <TableHead className="w-12"><span className="sr-only">Actions</span></TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {isLoading
              ? Array.from({ length: 4 }).map((_, index) => (
                  <TableRow key={index}>
                    {Array.from({ length: 5 }).map((_, cell) => (
                      <TableCell key={cell}><Skeleton className="h-4 w-24" /></TableCell>
                    ))}
                  </TableRow>
                ))
              : repositories.map((repo) => <RepositoryRow key={repo.metadata.name} repo={repo} />)}
          </TableBody>
        </Table>
      )}
    </Page>
  )
}

function RepositoryRow({ repo }: { repo: RepositoryScan }) {
  const runScan = useRunSecurityScan(repo.metadata.name)
  const lastScanAt = repo.status?.lastScanAt ?? repo.status?.lastSuccessfulScanAt
  const problem = statusProblem(repo.status)
  const scanNow = () => runScan.mutate(undefined, {
    onSuccess: () => toast.success(`Manual scan of ${repo.metadata.name} started`),
    onError: (error) => toast.error(`Failed to start scan: ${error instanceof Error ? error.message : 'Unknown error'}`),
  })

  return (
    <TableRow>
      <TableCell className="min-w-[220px] whitespace-normal">
        <Link
          to="/security/$repoId"
          params={{ repoId: repo.metadata.name }}
          className="block font-mono text-sm font-semibold [overflow-wrap:anywhere] hover:underline"
        >
          {repo.metadata.name}
        </Link>
        <p className="mt-1 font-mono text-xs text-muted-foreground [overflow-wrap:anywhere]">{repo.spec.repoURL} · {repo.spec.branch || 'main'}</p>
        {problem && <p className="mt-1 text-sm font-medium text-status-failed" title={problem.message}>{problem.reason}</p>}
      </TableCell>
      <TableCell label="Open" className="font-mono text-lg font-semibold">{repo.status?.findingCounts?.total ?? 0}</TableCell>
      <TableCell label="By severity" className="min-w-[200px] whitespace-normal">
        <div className="flex flex-col gap-2">
          <SeverityBar counts={repo.status?.findingCounts} />
          <div className="flex flex-wrap gap-x-3 gap-y-1 text-xs">
            <FindingCountBadges counts={repo.status?.findingCounts} />
          </div>
        </div>
      </TableCell>
      <TableCell label="Scan" className="whitespace-normal">
        <div className="flex flex-col items-start gap-1.5">
          <Badge variant={repo.status?.phase === 'Ready' ? 'default' : 'secondary'}>
            {repo.status?.phase || 'Pending'}
          </Badge>
          <span className="text-[13px] text-muted-foreground">Last scan: <span>{timeAgo(lastScanAt, { empty: 'Never' })}</span></span>
        </div>
      </TableCell>
      <TableCell>
        <div className="flex flex-wrap items-center gap-2">
          <Button asChild variant="outline" size="sm">
            <Link to="/security/$repoId" params={{ repoId: repo.metadata.name }} aria-label={`Open ${repo.metadata.name}`}>Open</Link>
          </Button>
          <Button variant="secondary" size="sm" onClick={scanNow} disabled={runScan.isPending} aria-label={`Scan now ${repo.metadata.name}`}>
            <RefreshCcw className="mr-2 h-4 w-4" />
            Scan now
          </Button>
        </div>
      </TableCell>
    </TableRow>
  )
}
