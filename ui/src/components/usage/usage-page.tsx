import { useState, type SubmitEvent, type ReactNode } from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { api, isNotFoundError } from '@/lib/api-client'
import { recordedTokens, usageNumber, type UsageOther, type UsageOtherSummary, type UsagePage as UsagePagination, type UsageReport, type UsageSelection, type UsageSummary, type UsageTask, type UsageTotals, type UsageWork, type UsageWorkSummary } from '@/lib/usage'
import { plural } from '@/lib/utils'
import { useUIStore } from '@/stores/ui'
import { ChevronRight } from 'lucide-react'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { SectionHeader } from '@/components/ui/section-header'
import { Stat, StatStrip } from '@/components/ui/stat-strip'
import { Skeleton } from '@/components/ui/skeleton'
import { Input } from '@/components/ui/input'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import type { Task } from '@/schemas/task'

const fieldLabelClass = 'flex min-w-[min(100%,150px)] flex-[1_1_150px] flex-col gap-1.5'
const fieldTextClass = 'label-mono text-muted-foreground'
const detailsClass = 'rounded-[10px] border border-border bg-background p-4'

function initialFilters() {
  const now = new Date()
  return {
    from: new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), 1)).toISOString().slice(0, 10),
    until: new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() + 1)).toISOString().slice(0, 10),
    teams: '', repository: '', model: '', kind: '',
  }
}

export function UsagePage() {
  const namespace = useUIStore((s) => s.namespace)
  return <UsagePageContent key={namespace} namespace={namespace} />
}

function UsagePageContent({ namespace }: { namespace: string }) {
  const [filters, setFilters] = useState(initialFilters)
  const [draft, setDraft] = useState(filters)
  const [rangeError, setRangeError] = useState<string | null>(null)
  const [page, setPage] = useState({ offset: 0, asOf: '' })
  const queryClient = useQueryClient()
  const { data, error, isPending, isFetching } = useQuery({
    queryKey: ['usage', namespace, filters, page],
    queryFn: () => api.get<UsageReport>('/usage', { namespace, ...filters, offset: String(page.offset), asOf: page.asOf, limit: '25' }),
    refetchInterval: page.asOf ? false : 60000,
    ...(page.asOf ? {
      staleTime: Infinity,
      initialData: () => {
        const live = queryClient.getQueryData<UsageReport>(['usage', namespace, filters, { offset: page.offset, asOf: '' }])
        return live?.selection.asOf === page.asOf && live.page.offset === page.offset ? live : undefined
      },
    } : {}),
  })
  function apply(event: SubmitEvent) {
    event.preventDefault()
    if (draft.from >= draft.until) {
      setRangeError('The start date must be before the exclusive end date.')
      return
    }
    setRangeError(null)
    setFilters({ ...draft })
    setPage({ offset: 0, asOf: '' })
  }
  function pinReport() {
    if (data) setPage((current) => ({ ...current, asOf: data.selection.asOf }))
  }
  return (
    <Page>
      <PageHeader title="Usage and PR outcomes" description="Follow recorded model usage from the original issue through review and merge." />
      <form onSubmit={apply} className="flex flex-wrap items-end gap-3 rounded-[10px] border border-border bg-bar p-4">
        <label className={fieldLabelClass}><span className={fieldTextClass}>Started from</span>
          <Input aria-label="Started from" type="date" required value={draft.from} aria-invalid={rangeError ? true : undefined} aria-describedby={rangeError ? 'usage-range-error' : undefined} onChange={(e) => { setRangeError(null); setDraft({ ...draft, from: e.target.value }) }} />
        </label>
        <label className={fieldLabelClass}><span className={fieldTextClass}>Before</span>
          <Input aria-label="Before" type="date" required value={draft.until} aria-invalid={rangeError ? true : undefined} aria-describedby={rangeError ? 'usage-range-error' : undefined} onChange={(e) => { setRangeError(null); setDraft({ ...draft, until: e.target.value }) }} />
        </label>
        <label className={fieldLabelClass}><span className={fieldTextClass}>Team namespace</span>
          <Input aria-label="Team namespace" aria-describedby="usage-team-scope" placeholder={namespace || 'Current namespace'} value={draft.teams} onChange={(e) => setDraft({ ...draft, teams: e.target.value })} />
          <span id="usage-team-scope" className="block text-xs text-muted-foreground normal-case">Use this server's team namespace.</span>
        </label>
        <label className={fieldLabelClass}><span className={fieldTextClass}>Repository</span>
          <Input aria-label="Repository" placeholder="Any" value={draft.repository} onChange={(e) => setDraft({ ...draft, repository: e.target.value })} />
        </label>
        <label className={fieldLabelClass}><span className={fieldTextClass}>Model</span>
          <Input aria-label="Model" placeholder="Any" value={draft.model} onChange={(e) => setDraft({ ...draft, model: e.target.value })} />
        </label>
        <label className={fieldLabelClass}><span className={fieldTextClass}>Work type</span>
          <select aria-label="Work type" value={draft.kind} onChange={(e) => setDraft({ ...draft, kind: e.target.value })} className="flex h-9 w-full rounded-md border-[1.5px] border-foreground bg-transparent px-3 text-sm focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring">
            <option value="">All work</option><option value="issue">Issue delivery</option><option value="pull_request">Existing PR review and repair</option>
          </select>
        </label>
        <Button type="submit" disabled={isFetching} >Apply filters</Button>
        {rangeError && <p id="usage-range-error" role="alert" className="w-full text-sm text-destructive">{rangeError}</p>}
      </form>
      {isPending && <><p role="status">Loading usage report...</p><Skeleton className="h-40 w-full" /></>}
      {error && <p role="alert" className="text-destructive">Usage report unavailable. {error.message}</p>}
      {data && !error && <>
        <p className="rounded-[10px] border border-border bg-bar px-4 py-3 text-[13px] leading-normal text-muted-foreground">
          Requests started {new Date(data.selection.from).toLocaleDateString(undefined, { timeZone: 'UTC' })} through {new Date(data.selection.until).toLocaleDateString(undefined, { timeZone: 'UTC' })}, exclusive, UTC.
          {' '}Usage and outcomes recorded through {new Date(data.selection.asOf).toLocaleString()}.
          {' '}All follow-up usage for these requests is included, even after the selected start period.
        </p>
        <OutcomeSummary summary={data.summary} />
        <div className="flex flex-col gap-4">
          <SectionHeader title="Team summary" />
          <Table scrollRegionLabel="Team summary">
            <TableHeader><TableRow>
              <TableHead>Team</TableHead><TableHead>Requests</TableHead><TableHead>Recorded tokens</TableHead>
              <TableHead>PRs opened</TableHead><TableHead>Ready now</TableHead><TableHead>Merged</TableHead><TableHead>Tokens / merged PR</TableHead>
            </TableRow></TableHeader>
            <TableBody>{data.teams.map((team) => <TableRow key={team.namespace}>
              <TableCell className="font-mono font-semibold">{team.namespace}</TableCell>
              <TableCell label="Requests">{team.summary.workRequests}</TableCell>
              <TableCell label="Recorded tokens" className="font-mono tabular-nums">{recordedTokens(team.summary)}</TableCell>
              <TableCell label="PRs opened">{team.summary.prsOpened}</TableCell>
              <TableCell label="Ready now">{team.summary.prsReady}</TableCell>
              <TableCell label="Merged">{team.summary.prsMerged}</TableCell>
              <TableCell label="Tokens / merged PR" className="font-mono tabular-nums">{usageNumber(team.summary.tokensPerPRMerged)}</TableCell>
            </TableRow>)}</TableBody>
          </Table>
        </div>
        <section className="flex flex-col gap-4" aria-label="Work requests">
          <SectionHeader title="Work requests" />
          <p className="text-sm text-muted-foreground">Expand a request to inspect attempts and measurement gaps. Shared review usage appears in each linked request and counts once in team totals.</p>
          {data.works.length === 0 && <p>No issue-delivery requests in this cohort. Change the filters or run an issue-to-PR workflow to begin recording.</p>}
          {data.works.length > 0 && <Table>
            <TableHeader><TableRow>
              <TableHead>Request</TableHead><TableHead>Team</TableHead><TableHead>Recorded tokens</TableHead>
            </TableRow></TableHeader>
            <TableBody>{data.works.map((work) => <WorkRow key={work.id} work={work} selection={data.selection} onPaginate={pinReport} />)}</TableBody>
          </Table>}
          <PageControls label="Work requests" page={data.page} disabled={isFetching} onChange={(offset) => setPage({ offset, asOf: data.selection.asOf })} />
        </section>
        <section className="flex flex-col gap-4" aria-label="Other team usage">
          <SectionHeader title="Other team usage" />
          <p className="text-sm text-muted-foreground">Activity started in the selected period that is excluded from this delivery cohort.</p>
          {data.otherWork.map((group) => <OtherDetails key={`${group.category}/${JSON.stringify(filters)}`} group={group} namespace={namespace} selection={data.selection} onPaginate={pinReport} />)}
        </section>
        {data.retainedSince && <p className="text-[13px] text-muted-foreground">Inactive cohorts may expire before {new Date(data.retainedSince).toLocaleDateString()}. Retained requests keep their earlier attempts.</p>}
      </>}
    </Page>
  )
}

function otherTitle(category: string) {
  if (category === 'review_only') return 'Existing PR review and repair'
  if (category === 'other_requests') return 'Other requests'
  return 'Chat and usage without a work reference'
}

function OutcomeSummary({ summary }: { summary: UsageSummary }) {
  return <>
    <div data-slot="usage-headline" className="flex flex-wrap items-end gap-7 rounded-xl border border-border bg-code p-5 text-code-foreground min-[700px]:p-8">
      <div className="flex min-w-[min(100%,260px)] flex-[1_1_380px] flex-col gap-2.5">
        <span className="label-mono text-code-foreground/70">Tokens per merged PR</span>
        <p className="font-mono text-[40px] leading-[0.95] font-extrabold tracking-[-0.04em] [overflow-wrap:anywhere] min-[700px]:text-[56px]">
          {summary.prsMerged === 0 ? 'No PRs merged yet' : summary.tokensPerPRMerged == null ? 'Usage unavailable' : usageNumber(summary.tokensPerPRMerged)}
        </p>
        <p className="text-sm leading-normal text-code-foreground/70">{recordedTokens(summary)}{summary.completeness !== 'unavailable' && ' recorded tokens'} across {plural(summary.workRequests, 'request')}, including unsuccessful work.</p>
        {summary.tokensPerPRMerged != null && <p className="font-mono text-xs text-code-foreground/70">{usageNumber(summary.totalTokens)} tokens / {plural(summary.prsMerged, 'merged PR')}</p>}
      </div>
      <dl className="grid min-w-[min(100%,260px)] flex-[1_1_360px] grid-cols-3">
        <div className="flex flex-col gap-1.5 border-l border-code-foreground/20 px-4"><dt className="label-mono text-code-foreground/70">Opened</dt><dd className="font-mono text-[32px] leading-none font-extrabold">{summary.prsOpened}</dd></div>
        <div className="flex flex-col gap-1.5 border-l border-code-foreground/20 px-4"><dt className="label-mono text-code-foreground/70">Ready now</dt><dd className="font-mono text-[32px] leading-none font-extrabold">{summary.prsReady}</dd></div>
        <div className="flex flex-col gap-1.5 border-l border-code-foreground/20 px-4"><dt className="label-mono text-code-foreground/70">Merged</dt><dd className="font-mono text-[32px] leading-none font-extrabold">{summary.prsMerged}</dd></div>
      </dl>
    </div>
    <p className="-mt-4 text-[13px] leading-normal text-muted-foreground">{plural(summary.unfinishedWork, 'request')} unfinished. {plural(summary.prsClosed, 'PR')} closed without merge. {plural(summary.prsAssisted, 'developer-created PR')} with linked assistance.
      {' '}Opened and merged are historical counts; ready is current. These counts overlap.</p>
    <StatStrip>
      <Stat label="Tokens / opened PR" value={<span className="font-mono text-[28px] [overflow-wrap:anywhere]">{usageNumber(summary.tokensPerPROpened)}</span>} />
      <Stat label="Input / output" value={<span className="font-mono text-[28px] [overflow-wrap:anywhere]">{summary.completeness === 'unavailable' ? 'Unavailable' : `${usageNumber(summary.inputTokens)} / ${usageNumber(summary.outputTokens)}`}</span>} />
      <Stat label="Cached reads / writes" value={<span className="font-mono text-[28px] [overflow-wrap:anywhere]">{usageNumber(summary.cachedUsageReported ? summary.cachedInputTokens : null)} / {usageNumber(summary.cacheWriteUsageReported ? summary.cacheWriteInputTokens : null)}</span>} />
      <Stat label="Model cost" value={<span className="text-[28px]">{summary.modelCost}</span>} />
    </StatStrip>
    <MeasurementCoverage usage={summary} />
    <p className="text-[13px] text-muted-foreground">Cached tokens are already included in input. Model filtering selects whole requests and keeps their full usage. These figures measure observed model usage, without infrastructure cost or human review time.</p>
  </>
}

function MeasurementCoverage({ usage }: { usage: UsageTotals }) {
  return <p className="rounded-[10px] border-[1.5px] border-foreground px-4 py-3 text-sm leading-normal" role="status">
    Measurement {usage.completeness}. {usage.reportedMeasurements} of {plural(usage.measurements, 'measurement')} {usage.reportedMeasurements === 1 ? 'contains' : 'contain'} usage.
    {' '}{plural(usage.calls, 'model call')} and {plural(usage.attempts, 'agent attempt')}; attempt reports do not establish call counts.
    {' '}{usage.missingMeasurements} missing, {usage.partialMeasurements} partial. Missing usage is excluded from recorded totals and may increase the ratios.
    {usage.estimatedTokens > 0 && ` ${usageNumber(usage.estimatedTokens)} tokens are estimates.`}
  </p>
}

function selectionParams(selection: UsageSelection): Record<string, string> {
  return { from: selection.from, until: selection.until, asOf: selection.asOf,
    repository: selection.repository || '', model: selection.model || '', kind: selection.kind || '' }
}

function PageControls({ label, page, onChange, disabled = false }: { label: string; page: UsagePagination; onChange: (offset: number) => void; disabled?: boolean }) {
  if (page.total <= page.limit) return null
  return <nav aria-label={`${label} pages`} className="flex flex-wrap items-center gap-3 text-sm">
    <Button variant="outline" size="sm" aria-label={`Previous ${label}`} disabled={disabled || page.offset === 0} onClick={() => onChange(Math.max(0, page.offset - page.limit))}>Previous</Button>
    <span>{Math.min(page.offset + 1, page.total)} to {Math.min(page.offset + page.limit, page.total)} of {page.total}</span>
    <Button variant="outline" size="sm" aria-label={`Next ${label}`} disabled={disabled || page.offset + page.limit >= page.total} onClick={() => onChange(page.offset + page.limit)}>Next</Button>
  </nav>
}

function PagedItems<T>({ label, items, renderItem, onPaginate }: { label: string; items: T[]; renderItem: (item: T) => ReactNode; onPaginate: () => void }) {
  const [offset, setOffset] = useState(0)
  const start = Math.min(offset, Math.max(0, Math.ceil(items.length / 25) - 1) * 25)
  return <>
    {items.slice(start, start + 25).map(renderItem)}
    <PageControls label={label} page={{ offset: start, limit: 25, total: items.length }} onChange={(nextOffset) => { onPaginate(); setOffset(nextOffset) }} />
  </>
}

function WorkRow({ work, selection, onPaginate }: { work: UsageWorkSummary; selection: UsageSelection; onPaginate: () => void }) {
  const [open, setOpen] = useState(false)
  return <>
    <TableRow>
      <TableCell className="w-full max-w-0 whitespace-normal">
        <button type="button" aria-expanded={open} onClick={() => setOpen((current) => !current)}
          className="flex items-center gap-2 text-left font-mono text-sm font-semibold hover:underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring">
          <ChevronRight aria-hidden="true" className={open ? 'size-4 shrink-0 rotate-90' : 'size-4 shrink-0'} />
          <span className="[overflow-wrap:anywhere]">{work.repository} #{work.number}</span>
        </button>
      </TableCell>
      <TableCell label="Team" className="font-mono text-[13px] text-muted-foreground">{work.namespace}</TableCell>
      <TableCell label="Recorded tokens" className="font-mono tabular-nums">{recordedTokens(work.summary)}</TableCell>
    </TableRow>
    {open && <TableRow>
      <TableCell colSpan={3} className="whitespace-normal">
        <WorkContent work={work} selection={selection} onPaginate={onPaginate} />
      </TableCell>
    </TableRow>}
  </>
}

function WorkContent({ work: summary, selection, onPaginate }: { work: UsageWorkSummary; selection: UsageSelection; onPaginate: () => void }) {
  const params = { namespace: summary.namespace, ...selectionParams(selection) }
  const { data, error, isPending } = useQuery({
    queryKey: ['usage-work', summary.id, params],
    queryFn: () => api.get<{ work: UsageWork }>(`/usage/work/${encodeURIComponent(summary.id)}`, params),
    staleTime: Infinity,
  })
  if (error) return <p role="alert" className="mt-3 text-destructive">Work details unavailable. {error.message}</p>
  if (isPending) return <p role="status" className="mt-3">Loading work details...</p>
  const work = data.work
  return <div className="mt-4 space-y-4">
      <div className="flex flex-wrap gap-3 text-sm">
        <a className="text-primary underline" href={`https://github.com/${work.repository}/issues/${work.number}`} target="_blank" rel="noreferrer">Open issue #{work.number}</a>
        <span>Started {new Date(work.startedAt).toLocaleString()}</span>
        <span>Models: {work.models?.join(', ') || 'Unavailable'}</span>
      </div>
      <MeasurementCoverage usage={work.summary} />
      <PagedItems label="Pull requests" items={work.pullRequests || []} onPaginate={onPaginate} renderItem={(pr) => <div key={`${pr.repository}#${pr.number}`} className="space-y-1 border-l-2 border-primary/40 pl-3 text-sm">
        <a href={pr.url} target="_blank" rel="noreferrer" className="text-primary underline">PR #{pr.number}</a>
        <span className="ml-2">{pr.origin === 'created' ? 'Created through Orka' : pr.origin === 'assisted' ? 'Linked assistance' : 'Review only'}</span>
        <Badge variant="outline" className="ml-2">{pr.ready ? 'Ready for merge' : pr.state}</Badge>
        {pr.headSHA && <p className="font-mono text-xs">Head {pr.headSHA}</p>}
        {pr.readinessReason && <p className="text-muted-foreground">{pr.readinessReason}</p>}
        {pr.observedAt && !pr.observedAt.startsWith('0001') && <p className="text-xs text-muted-foreground">Checked {new Date(pr.observedAt).toLocaleString()}</p>}
      </div>} />
      <PagedItems label="Tasks" items={work.tasks || []} onPaginate={onPaginate} renderItem={(task) => <TaskDetails key={`${task.namespace}/${task.taskUID}`} task={task} onPaginate={onPaginate} />} />
    </div>
}

function OtherDetails({ group, namespace, selection, onPaginate }: { group: UsageOtherSummary; namespace: string; selection: UsageSelection; onPaginate: () => void }) {
  const [open, setOpen] = useState(false)
  return <details className={detailsClass} onToggle={(event) => setOpen(event.currentTarget.open)}>
    <summary className="cursor-pointer text-sm font-medium">{otherTitle(group.category)} <span className="ml-2 font-mono text-muted-foreground">{group.taskCount ? recordedTokens(group.usage) : 'No recorded activity'}</span></summary>
    {open && <div className="mt-3 space-y-3">
      <p className="text-sm text-muted-foreground">{group.explanation}</p>
      {group.taskCount > 0 && <OtherContent group={group} namespace={namespace} selection={selection} onPaginate={onPaginate} />}
    </div>}
  </details>
}

function OtherContent({ group, namespace, selection, onPaginate }: { group: UsageOtherSummary; namespace: string; selection: UsageSelection; onPaginate: () => void }) {
  const [offset, setOffset] = useState(0)
  const params = { namespace, ...selectionParams(selection), teams: selection.teams.join(','), offset: String(offset), limit: '25' }
  const { data, error, isPending, isFetching } = useQuery({
    queryKey: ['usage-other', group.category, params],
    queryFn: () => api.get<{ otherWork: UsageOther }>(`/usage/other/${encodeURIComponent(group.category)}`, params),
    staleTime: Infinity,
  })
  if (error) return <p role="alert" className="text-destructive">Usage details unavailable. {error.message}</p>
  if (isPending) return <p role="status">Loading usage details...</p>
  return <>
    {data.otherWork.tasks?.map((task) => <TaskDetails key={`${task.namespace}/${task.taskUID}`} task={task} onPaginate={onPaginate} />)}
    <PageControls label={`${otherTitle(group.category)} Tasks`} page={data.otherWork.page} disabled={isFetching} onChange={(nextOffset) => { onPaginate(); setOffset(nextOffset) }} />
  </>
}

function TaskRecordLink({ task, taskName }: { task: UsageTask; taskName: string }) {
  const setNamespace = useUIStore((s) => s.setNamespace)
  const { data, error, isPending } = useQuery({
    queryKey: ['usage-task-identity', task.namespace, taskName],
    queryFn: () => api.get<Task>(`/tasks/${encodeURIComponent(taskName)}`, { namespace: task.namespace }),
    retry: false,
    staleTime: 30_000,
  })
  if (isPending) return <span className="text-muted-foreground">Checking Task {taskName}…</span>
  if (isNotFoundError(error)) return <span className="text-muted-foreground">Task {taskName} no longer exists</span>
  if (data?.metadata.uid && task.taskUID && data.metadata.uid !== task.taskUID) {
    return <span className="text-muted-foreground">Previous run of {taskName}; a newer Task now uses this name</span>
  }
  return <Link to="/tasks/$taskId" params={{ taskId: taskName }} onClick={() => setNamespace(task.namespace)} className="text-primary underline">Open Task {taskName}</Link>
}

function TaskDetails({ task, onPaginate }: { task: UsageTask; onPaginate: () => void }) {
  const [open, setOpen] = useState(false)
  const setNamespace = useUIStore((s) => s.setNamespace)
  return <details className="rounded-md border border-border p-3 text-sm" onToggle={(event) => setOpen(event.currentTarget.open)}>
    <summary className="cursor-pointer">{task.taskName || 'Model call'} <span className="text-muted-foreground">{task.role} · {task.phase}</span>
      <span className="ml-3 font-mono">{recordedTokens(task.usage)}</span>{task.shared && <Badge variant="outline" className="ml-2">Shared work</Badge>}
    </summary>
    {open && <div className="mt-3 space-y-3">
      {task.taskName && <TaskRecordLink task={task} taskName={task.taskName} />}
      {task.sessionName && <Link to="/sessions/$sessionId" params={{ sessionId: task.sessionName }} onClick={() => setNamespace(task.namespace)} className="ml-3 text-primary underline">Session {task.sessionName}</Link>}
      <PagedItems label="Measurements" items={task.measurements} onPaginate={onPaginate} renderItem={(m) => <div key={m.id} className="space-y-1 border-t pt-3">
        <p>{m.provider || 'Provider unavailable'} / {m.model || 'Model unavailable'} · {m.source} · {m.scope} · {m.status}</p>
        <p className="break-all font-mono text-xs">Attempt {m.attemptID || m.id}</p>
        <p>Input {usageNumber(m.inputTokens)} · Output {usageNumber(m.outputTokens)} · Cached reads {usageNumber(m.cachedInputTokens)} · Cached writes {usageNumber(m.cacheWriteInputTokens)}</p>
        <p>Measurement {m.completeness}. {m.gap}</p>
        <p className="text-xs text-muted-foreground">Recorded {new Date(m.observedAt).toLocaleString()}</p>
      </div>} />
    </div>}
  </details>
}
