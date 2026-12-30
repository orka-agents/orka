import { Link } from '@tanstack/react-router'
import { Play, Plus } from 'lucide-react'
import { toast } from 'sonner'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { ListAccessError } from '@/components/ui/list-access-error'
import { Stat, StatStrip } from '@/components/ui/stat-strip'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { useRepositoryMonitors, useRunRepositoryMonitor } from '@/hooks/use-monitors'
import type { RepositoryMonitor } from '@/schemas/monitor'
import { statusProblem } from '@/components/common/status-problem'
import { repositoryMonitorDisplayName } from './repository-monitor-display'
import { timeAgo } from '@/lib/time'

const columnCount = 8

export function RepositoryMonitorList() {
  const { data, isLoading, error } = useRepositoryMonitors()
  const monitors = error ? [] : (data?.items ?? [])
  const total = (pick: (monitor: RepositoryMonitor) => number | undefined) =>
    monitors.reduce((sum, monitor) => sum + (pick(monitor) ?? 0), 0)
  const ready = monitors.filter((monitor) => monitor.status?.phase === 'Ready').length

  return (
    <Page>
      <PageHeader
        title="Monitors"
        description="Orka watches these repositories on a schedule, reviews new pull requests and repairs the ones that break."
        action={
          <Button asChild>
            <Link to="/monitors/create/new">
              <Plus className="mr-2 h-4 w-4" />
              New monitor
            </Link>
          </Button>
        }
      />

      {!isLoading && !error && monitors.length > 0 && (
        <StatStrip>
          <Stat value={total((m) => m.status?.pendingReviews)} label="Reviews pending" />
          <Stat value={total((m) => m.status?.activeRepairs)} label="Active repairs" />
          <Stat value={total((m) => m.status?.openPullRequests)} label="Open pull requests" />
          <Stat value={`${ready} / ${monitors.length}`} label="Monitors ready" />
        </StatStrip>
      )}

      {error && !isLoading ? (
        <ListAccessError error={error} resource="repository monitors" />
      ) : !isLoading && monitors.length === 0 ? (
        <EmptyState
          headline="No repository monitors configured."
          hint="Create a monitor to review GitHub pull requests from the dashboard."
          action={
            <Button asChild>
              <Link to="/monitors/create/new">
                <Plus className="mr-2 h-4 w-4" />
                Create repository monitor
              </Link>
            </Button>
          }
        />
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Repository</TableHead>
              <TableHead>Checks</TableHead>
              <TableHead>Reviews</TableHead>
              <TableHead>Repairs</TableHead>
              <TableHead>Open PRs</TableHead>
              <TableHead>Last run</TableHead>
              <TableHead>Status</TableHead>
              <TableHead><span className="sr-only">Actions</span></TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {isLoading
              ? Array.from({ length: 4 }).map((_, i) => (
                  <TableRow key={i}>
                    {Array.from({ length: columnCount }).map((_, j) => (
                      <TableCell key={j}><Skeleton className="h-4 w-20" /></TableCell>
                    ))}
                  </TableRow>
                ))
              : monitors.map((monitor) => (
                  <RepositoryMonitorRow key={monitor.metadata.name} monitor={monitor} />
                ))}
          </TableBody>
        </Table>
      )}
    </Page>
  )
}

function RepositoryMonitorRow({ monitor }: { monitor: RepositoryMonitor }) {
  const runMonitor = useRunRepositoryMonitor(monitor.metadata.name)
  const status = monitor.status
  const displayName = repositoryMonitorDisplayName(monitor)
  const problem = statusProblem(status)
  const run = () => runMonitor.mutate(undefined, {
    onSuccess: () => toast.success(`Run of ${monitor.metadata.name} started`),
    onError: (error) => toast.error(`Failed to start monitor run: ${error instanceof Error ? error.message : 'Unknown error'}`),
  })

  return (
    <TableRow>
      <TableCell className="whitespace-normal">
        <div className="flex min-w-0 flex-col gap-0.5">
          <Link
            to="/monitors/$monitorId"
            params={{ monitorId: monitor.metadata.name }}
            className="font-mono text-sm font-semibold [overflow-wrap:anywhere] hover:underline"
          >
            {monitor.metadata.name}
          </Link>
          <span className="text-[13px] text-muted-foreground [overflow-wrap:anywhere]">{displayName} · {monitor.spec.branch || 'main'}</span>
          {problem && <span className="text-[13px] font-medium text-status-failed" title={problem.message}>{problem.reason}</span>}
        </div>
      </TableCell>
      <TableCell label="Checks" className="font-mono text-[13px] text-muted-foreground">{monitor.spec.schedule || 'manual'}</TableCell>
      <TableCell label="Reviews" className="font-mono">{status?.pendingReviews ?? 0}</TableCell>
      <TableCell label="Repairs" className="font-mono">{status?.activeRepairs ?? 0}</TableCell>
      <TableCell label="Open PRs" className="font-mono">{status?.openPullRequests ?? 0}</TableCell>
      <TableCell label="Last run" className="font-mono text-[13px] text-muted-foreground">
        {timeAgo(status?.lastRunTime ?? status?.lastSuccessfulRunTime, { empty: 'Never' })}
      </TableCell>
      <TableCell label="Status">
        <Badge variant={status?.phase === 'Ready' ? 'default' : 'secondary'}>
          {status?.phase || 'Pending'}
        </Badge>
      </TableCell>
      <TableCell>
        <div className="flex flex-wrap items-center gap-2">
          <Button asChild variant="outline" size="sm">
            <Link to="/monitors/$monitorId" params={{ monitorId: monitor.metadata.name }} aria-label={`Open ${monitor.metadata.name}`}>Open</Link>
          </Button>
          <Button variant="secondary" size="sm" onClick={run} disabled={runMonitor.isPending} aria-label={`Run ${monitor.metadata.name}`}>
            <Play className="mr-2 h-4 w-4" />
            Run
          </Button>
        </div>
      </TableCell>
    </TableRow>
  )
}
