import { Link } from '@tanstack/react-router'
import { ArrowLeft, Play } from 'lucide-react'
import { toast } from 'sonner'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { SectionHeader } from '@/components/ui/section-header'
import { DefinitionList } from '@/components/ui/definition-list'
import { Stat, StatStrip } from '@/components/ui/stat-strip'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { AccessErrorView, NotFoundView } from '@/components/common/not-found-page'
import { ListAccessError } from '@/components/ui/list-access-error'
import { StatusProblemAlert } from '@/components/common/status-problem-alert'
import { statusProblem } from '@/components/common/status-problem'
import { useCreateRepositoryMonitorCommand, useRepositoryMonitor, useRepositoryMonitorActions, useRepositoryMonitorCommands, useRepositoryMonitorImplementationJobs, useRepositoryMonitorItems, useRepositoryMonitorMutations, useRepositoryMonitorRuns, useRepositoryMonitorWorkActions, useRunRepositoryMonitor } from '@/hooks/use-monitors'
import { repositoryMonitorDisplayName } from './repository-monitor-display'
import { isForbiddenError, isNotFoundError } from '@/lib/api-client'
import { formatTimestamp } from '@/lib/time'
import { useUIStore } from '@/stores/ui'
import type { RepositoryMonitor } from '@/schemas/monitor'

function shortSHA(value?: string) {
  if (!value) return '-'
  return value.slice(0, 8)
}

function publishBadgeVariant(phase?: string): 'default' | 'destructive' | 'outline' | 'secondary' {
  if (phase === 'succeeded') return 'default'
  if (phase === 'failed') return 'destructive'
  if (phase === 'skipped') return 'outline'
  return 'secondary'
}

function publishLabel(phase?: string, reason?: string) {
  if (!phase) return 'not attempted'
  if (phase === 'succeeded') return 'posted'
  if (reason) return `${phase}: ${reason}`
  return phase
}

function Section({ title, count, children }: { title: string; count?: number; children: React.ReactNode }) {
  return (
    <section className="flex min-w-0 flex-col gap-3.5">
      <SectionHeader title={title} count={count} />
      {children}
    </section>
  )
}

function EmptyText({ children }: { children: React.ReactNode }) {
  return <div className="py-8 text-center text-sm text-muted-foreground">{children}</div>
}

function RowList({ children }: { children: React.ReactNode }) {
  return <div className="flex flex-col">{children}</div>
}

function Row({ id, badge, meta, children }: { id: string; badge: React.ReactNode; meta: React.ReactNode; children?: React.ReactNode }) {
  return (
    <div className="flex min-w-0 flex-col gap-1 border-b border-border py-3 last:border-b-0">
      <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1">
        <span className="font-mono text-[13px] font-semibold [overflow-wrap:anywhere]">{id}</span>
        {badge}
      </div>
      <div className="text-[13px] text-muted-foreground [overflow-wrap:anywhere]">{meta}</div>
      {children}
    </div>
  )
}

function CommandButtons({ children }: { children: React.ReactNode }) {
  return <div className="flex flex-wrap gap-1.5">{children}</div>
}

export function RepositoryMonitorDetail({ monitorName }: { monitorName: string }) {
  const namespace = useUIStore((s) => s.namespace)
  const { data: monitor, isLoading, error } = useRepositoryMonitor(monitorName)

  if (isLoading) {
    return (
      <Page>
        <Skeleton className="h-10 w-80" />
        <Skeleton className="h-32 w-full" />
      </Page>
    )
  }

  const backToMonitors = (
    <Button asChild variant="outline">
      <Link to="/monitors"><ArrowLeft className="mr-1 h-4 w-4" />Back to Monitors</Link>
    </Button>
  )

  if (isForbiddenError(error) || (error && !isNotFoundError(error) && !monitor)) {
    return <AccessErrorView title="Could not load repository monitor" resource={`repository monitor ${monitorName}`} error={error} action={backToMonitors} />
  }

  if (isNotFoundError(error) || !monitor) {
    return (
      <NotFoundView
        title="Repository monitor not found"
        headline={`No repository monitor named "${monitorName}" in ${namespace}`}
        hint="It may have been deleted, or it belongs to another namespace."
        action={backToMonitors}
      />
    )
  }

  return <RepositoryMonitorDetailContent monitorName={monitorName} monitor={monitor} />
}

function RepositoryMonitorDetailContent({ monitorName, monitor }: { monitorName: string; monitor: RepositoryMonitor }) {
  const runs = useRepositoryMonitorRuns(monitorName)
  const items = useRepositoryMonitorItems(monitorName)
  const issueItems = useRepositoryMonitorItems(monitorName, 'issue')
  const actions = useRepositoryMonitorActions(monitorName)
  const commands = useRepositoryMonitorCommands(monitorName)
  const workActions = useRepositoryMonitorWorkActions(monitorName)
  const implementationJobs = useRepositoryMonitorImplementationJobs(monitorName)
  const mutations = useRepositoryMonitorMutations(monitorName)
  const runMonitor = useRunRepositoryMonitor(monitorName)
  const createCommand = useCreateRepositoryMonitorCommand(monitorName)
  const sendCommand = (command: Parameters<typeof createCommand.mutate>[0]) =>
    createCommand.mutate(command, {
      onSuccess: () => toast.success(`Queued ${command.intent.replace(/_/g, ' ')} for #${command.number}`),
      onError: (error) => toast.error(`Failed to queue ${command.intent.replace(/_/g, ' ')}: ${error instanceof Error ? error.message : 'Unknown error'}`),
    })

  const status = monitor.status
  const displayName = repositoryMonitorDisplayName(monitor)
  const problem = statusProblem(status)

  const prItems = items.data?.items ?? []
  const issues = issueItems.data?.items ?? []
  const actionRows = actions.data?.items ?? []
  const commandRows = commands.data?.items ?? []
  const workRows = workActions.data?.items ?? []
  const jobRows = implementationJobs.data?.items ?? []
  const mutationRows = mutations.data?.items ?? []
  const runRows = runs.data?.items ?? []
  const publish = monitor.spec.review?.publish

  return (
    <Page>
      <PageHeader
        mono
        title={monitor.metadata.name}
        breadcrumb={
          <>
            <Link to="/monitors" className="font-medium hover:text-foreground">Monitors</Link>
            <span aria-hidden="true">/</span>
            <span>Detail</span>
          </>
        }
        meta={
          <>
            <Badge variant={status?.phase === 'Ready' ? 'default' : 'secondary'}>{status?.phase || 'Pending'}</Badge>
            <span>{displayName}</span>
          </>
        }
        action={
          <Button
            variant="secondary"
            onClick={async () => {
              try {
                await runMonitor.mutateAsync()
                toast.success('Monitor run started')
              } catch (error) {
                toast.error(`Failed to start monitor run: ${error instanceof Error ? error.message : 'Unknown error'}`)
              }
            }}
            disabled={runMonitor.isPending}
          >
            <Play className="mr-2 h-4 w-4" />
            Run
          </Button>
        }
      />

      {problem && <StatusProblemAlert problem={problem} />}

      <StatStrip>
        <Stat value={status?.openPullRequests ?? 0} label="Open PRs" />
        <Stat value={status?.openIssues ?? 0} label="Open issues" />
        <Stat value={status?.pendingReviews ?? 0} label="Pending reviews" />
        <Stat value={status?.pendingIssueActions ?? 0} label="Issue actions pending" />
        <Stat value={(status?.blockedItems ?? 0) + (status?.blockedIssues ?? 0)} label="Blocked" />
        <Stat value={status?.mergeReadyItems ?? 0} label="Merge ready" />
      </StatStrip>

      <Section title="PR queue" count={items.data ? prItems.length : undefined}>
        {items.error && (isForbiddenError(items.error) || !items.data) ? (
          <ListAccessError error={items.error} resource="pull requests" />
        ) : items.isLoading ? (
          <Skeleton className="h-24 w-full" />
        ) : prItems.length === 0 ? (
          <EmptyText>No pull requests recorded yet.</EmptyText>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>PR</TableHead>
                <TableHead>Title</TableHead>
                <TableHead>Head</TableHead>
                <TableHead>CI</TableHead>
                <TableHead>Review</TableHead>
                <TableHead>Publish</TableHead>
                <TableHead>Repair</TableHead>
                <TableHead>Commands</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {prItems.map((item) => {
                const queue = (intent: 'review' | 'fix' | 'fix_ci' | 'update_branch') =>
                  sendCommand({ kind: 'pull_request', number: item.number ?? 0, intent, targetSHA: item.headSHA ?? '' })
                const disabled = createCommand.isPending || !item.number || !item.headSHA
                const target = `pull request #${item.number ?? item.itemKey}`
                const publishBadge = (
                  <Badge variant={publishBadgeVariant(item.lastPublishPhase)}>{publishLabel(item.lastPublishPhase, item.lastPublishReason)}</Badge>
                )
                return (
                  <TableRow key={item.itemKey}>
                    <TableCell className="font-mono font-semibold">#{item.number ?? item.itemKey}</TableCell>
                    <TableCell label="Title" className="whitespace-normal [overflow-wrap:anywhere] min-[700px]:min-w-[16rem]">{item.title || '-'}</TableCell>
                    <TableCell label="Head" className="font-mono text-xs">{shortSHA(item.headSHA ?? item.sha)}</TableCell>
                    <TableCell label="CI"><Badge variant="outline">{item.ciState || 'unknown'}</Badge></TableCell>
                    <TableCell label="Review"><Badge variant="secondary">{item.lastVerdict || 'unseen'}</Badge></TableCell>
                    <TableCell label="Publish">
                      {item.lastPublishURL ? (
                        <a href={item.lastPublishURL} target="_blank" rel="noreferrer">{publishBadge}</a>
                      ) : publishBadge}
                    </TableCell>
                    <TableCell label="Repair"><Badge variant="outline">{item.repairState || 'none'}</Badge></TableCell>
                    <TableCell label="Commands">
                      <CommandButtons>
                        <Button size="sm" variant="outline" onClick={() => queue('review')} disabled={disabled} aria-label={`Review ${target}`}>Review</Button>
                        <Button size="sm" variant="outline" onClick={() => queue('fix')} disabled={disabled} aria-label={`Fix ${target}`}>Fix</Button>
                        <Button size="sm" variant="outline" onClick={() => queue('fix_ci')} disabled={disabled} aria-label={`Fix CI ${target}`}>Fix CI</Button>
                        <Button size="sm" variant="outline" onClick={() => queue('update_branch')} disabled={disabled} aria-label={`Update branch ${target}`}>Update branch</Button>
                      </CommandButtons>
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        )}
      </Section>

      <Section title="Issue inventory" count={issueItems.data ? issues.length : undefined}>
        {issueItems.error && (isForbiddenError(issueItems.error) || !issueItems.data) ? (
          <ListAccessError error={issueItems.error} resource="issues" />
        ) : issueItems.isLoading ? (
          <Skeleton className="h-24 w-full" />
        ) : issues.length === 0 ? (
          <EmptyText>No issues recorded yet.</EmptyText>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Issue</TableHead>
                <TableHead>Title</TableHead>
                <TableHead>Phase</TableHead>
                <TableHead>Command</TableHead>
                <TableHead>Skip reason</TableHead>
                <TableHead>Commands</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {issues.map((item) => {
                const queue = (intent: 'triage' | 'research' | 'plan' | 'implement' | 'decompose' | 'stop' | 'resume') =>
                  sendCommand({ kind: 'issue', number: item.number ?? 0, intent })
                const disabled = createCommand.isPending || !item.number
                const target = `issue #${item.number ?? item.itemKey}`
                return (
                  <TableRow key={item.itemKey}>
                    <TableCell className="font-mono font-semibold">#{item.number ?? item.itemKey}</TableCell>
                    <TableCell label="Title" className="whitespace-normal [overflow-wrap:anywhere] min-[700px]:min-w-[16rem]">{item.title || '-'}</TableCell>
                    <TableCell label="Phase"><Badge variant="secondary">{item.workflowPhase || 'discovered'}</Badge></TableCell>
                    <TableCell label="Command"><Badge variant="outline">{item.lastActionKind || item.lastCommandIntent || 'none'}</Badge></TableCell>
                    <TableCell label="Skip reason" className="whitespace-normal">{item.skipReason || '-'}</TableCell>
                    <TableCell label="Commands">
                      <CommandButtons>
                        <Button size="sm" variant="outline" onClick={() => queue('triage')} disabled={disabled} aria-label={`Triage ${target}`}>Triage</Button>
                        <Button size="sm" variant="outline" onClick={() => queue('research')} disabled={disabled} aria-label={`Research ${target}`}>Research</Button>
                        <Button size="sm" variant="outline" onClick={() => queue('plan')} disabled={disabled} aria-label={`Plan ${target}`}>Plan</Button>
                        <Button size="sm" variant="outline" onClick={() => queue('implement')} disabled={disabled} aria-label={`Implement ${target}`}>Implement</Button>
                        <Button size="sm" variant="outline" onClick={() => queue('decompose')} disabled={disabled} aria-label={`Decompose ${target}`}>Decompose</Button>
                        <Button size="sm" variant="outline" onClick={() => queue('stop')} disabled={disabled} aria-label={`Stop ${target}`}>Stop</Button>
                        <Button size="sm" variant="outline" onClick={() => queue('resume')} disabled={disabled} aria-label={`Resume ${target}`}>Resume</Button>
                      </CommandButtons>
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        )}
      </Section>

      <Section title="GitHub publishing">
        <DefinitionList
          items={[
            { term: 'Status', value: <Badge variant={publish?.enabled ? 'default' : 'outline'}>{publish?.enabled ? 'enabled' : 'disabled'}</Badge> },
            { term: 'Mode', value: publish?.mode || 'summary_only', mono: true },
            { term: 'Event', value: publish?.event || 'COMMENT', mono: true },
          ]}
        />
        <p className="text-[13px] text-muted-foreground">V1 publishes neutral COMMENT reviews only. APPROVE and REQUEST_CHANGES are not exposed.</p>
      </Section>

      <Section title="Actions" count={actions.data ? actionRows.length : undefined}>
        {actions.error && (isForbiddenError(actions.error) || !actions.data) ? (
          <ListAccessError error={actions.error} resource="monitor actions" />
        ) : actions.isLoading ? (
          <Skeleton className="h-24 w-full" />
        ) : actionRows.length === 0 ? (
          <EmptyText>No actions recorded yet.</EmptyText>
        ) : (
          <RowList>
            {actionRows.slice(0, 8).map((action) => (
              <Row
                key={action.id}
                id={action.id}
                badge={<Badge variant={action.verdict === 'failed' ? 'destructive' : 'secondary'}>{action.actionKind}</Badge>}
                meta={`${action.kind} #${action.number} · ${action.verdict || 'recorded'} · ${formatTimestamp(action.createdAt)}`}
              >
                {action.summary ? <div className="text-sm">{action.summary}</div> : null}
              </Row>
            ))}
          </RowList>
        )}
      </Section>

      <Section title="Commands" count={commands.data ? commandRows.length : undefined}>
        {commands.error && (isForbiddenError(commands.error) || !commands.data) ? (
          <ListAccessError error={commands.error} resource="monitor commands" />
        ) : commands.isLoading ? (
          <Skeleton className="h-24 w-full" />
        ) : commandRows.length === 0 ? (
          <EmptyText>No commands recorded yet.</EmptyText>
        ) : (
          <RowList>
            {commandRows.slice(0, 8).map((command) => (
              <Row
                key={command.id}
                id={command.id}
                badge={<Badge variant={command.status === 'accepted' ? 'default' : command.status === 'rejected' ? 'destructive' : 'secondary'}>{command.status || 'unknown'}</Badge>}
                meta={`${command.kind} #${command.number} · ${command.intent || command.label} · ${formatTimestamp(command.createdAt)}`}
              >
                {command.error ? <div className="text-sm text-destructive">{command.error}</div> : null}
              </Row>
            ))}
          </RowList>
        )}
      </Section>

      <Section title="Workflow timeline" count={workActions.data ? workRows.length : undefined}>
        {workActions.error && (isForbiddenError(workActions.error) || !workActions.data) ? (
          <ListAccessError error={workActions.error} resource="work actions" />
        ) : workActions.isLoading ? (
          <Skeleton className="h-24 w-full" />
        ) : workRows.length === 0 ? (
          <EmptyText>No workflow actions queued yet.</EmptyText>
        ) : (
          <RowList>
            {workRows.slice(0, 10).map((action) => (
              <Row
                key={action.id}
                id={action.id}
                badge={<Badge variant={action.status === 'blocked' || action.status === 'failed' || action.status === 'cancelled' ? 'destructive' : action.status === 'succeeded' ? 'default' : 'secondary'}>{action.status}</Badge>}
                meta={`${action.targetKind} #${action.targetNumber} · ${action.desiredAction || action.intent} · ${action.phase || 'queued'} · ${formatTimestamp(action.updatedAt)}`}
              >
                {action.taskName ? <div className="font-mono text-[13px]">Task: {action.taskName}</div> : null}
                {action.blockedReason || action.error ? (
                  <div className="rounded-md bg-destructive/10 px-2 py-1 text-sm text-destructive">Why blocked: {action.blockedReason || action.error}</div>
                ) : null}
              </Row>
            ))}
          </RowList>
        )}
      </Section>

      <Section title="Implementation jobs" count={implementationJobs.data ? jobRows.length : undefined}>
        {implementationJobs.error && (isForbiddenError(implementationJobs.error) || !implementationJobs.data) ? (
          <ListAccessError error={implementationJobs.error} resource="implementation jobs" />
        ) : implementationJobs.isLoading ? (
          <Skeleton className="h-24 w-full" />
        ) : jobRows.length === 0 ? (
          <EmptyText>No implementation jobs yet.</EmptyText>
        ) : (
          <RowList>
            {jobRows.slice(0, 8).map((job) => (
              <Row
                key={job.id}
                id={job.id}
                badge={<Badge variant={job.phase === 'blocked' || job.error ? 'destructive' : job.phase === 'pr_opened' ? 'default' : 'secondary'}>{job.phase || 'unknown'}</Badge>}
                meta={`Issue #${job.issueNumber} · attempt ${job.attempt ?? 0} · validation ${job.validationState || 'pending'}`}
              >
                {job.branch ? <div className="font-mono text-[13px] [overflow-wrap:anywhere]">Branch: {job.branch}</div> : null}
                {job.patchArtifactID ? <div className="font-mono text-[13px] [overflow-wrap:anywhere]">Patch: {job.patchArtifactID}</div> : null}
                {job.prNumber ? <div className="text-sm">Linked PR #{job.prNumber}</div> : null}
                {job.error ? <div className="text-sm text-destructive">{job.error}</div> : null}
              </Row>
            ))}
          </RowList>
        )}
      </Section>

      <Section title="GitHub mutations" count={mutations.data ? mutationRows.length : undefined}>
        {mutations.error && (isForbiddenError(mutations.error) || !mutations.data) ? (
          <ListAccessError error={mutations.error} resource="mutations" />
        ) : mutations.isLoading ? (
          <Skeleton className="h-24 w-full" />
        ) : mutationRows.length === 0 ? (
          <EmptyText>No GitHub mutations recorded yet.</EmptyText>
        ) : (
          <RowList>
            {mutationRows.slice(0, 8).map((mutation) => (
              <Row
                key={mutation.id}
                id={mutation.operation}
                badge={<Badge variant={mutation.status === 'failed' ? 'destructive' : mutation.status === 'succeeded' ? 'default' : 'secondary'}>{mutation.status || 'recorded'}</Badge>}
                meta={`${mutation.targetKind} #${mutation.targetNumber} · ${mutation.reason || 'mutation'} · ${formatTimestamp(mutation.createdAt)}`}
              >
                {mutation.githubURL ? <div className="text-sm [overflow-wrap:anywhere]">{mutation.githubURL}</div> : null}
                {mutation.error ? <div className="text-sm text-destructive">{mutation.error}</div> : null}
              </Row>
            ))}
          </RowList>
        )}
      </Section>

      <Section title="Recent runs" count={runs.data ? runRows.length : undefined}>
        {runs.error && (isForbiddenError(runs.error) || !runs.data) ? (
          <ListAccessError error={runs.error} resource="monitor runs" />
        ) : runs.isLoading ? (
          <Skeleton className="h-24 w-full" />
        ) : runRows.length === 0 ? (
          <EmptyText>No runs recorded yet.</EmptyText>
        ) : (
          <RowList>
            {runRows.slice(0, 8).map((run) => (
              <Row
                key={run.id}
                id={run.id}
                badge={<Badge variant={run.phase === 'succeeded' ? 'default' : 'secondary'}>{run.phase}</Badge>}
                meta={`${run.trigger} · ${formatTimestamp(run.startedAt)}`}
              />
            ))}
          </RowList>
        )}
      </Section>
    </Page>
  )
}
