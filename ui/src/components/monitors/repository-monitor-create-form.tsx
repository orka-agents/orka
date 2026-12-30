import { useAppNavigate } from '@/hooks/use-app-navigate'
import { useMemo, useState } from 'react'
import { Link } from '@tanstack/react-router'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { SecretNameField } from '@/components/ui/secret-name-field'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { useAgentList } from '@/hooks/use-agents'
import { useCreateRepositoryMonitor } from '@/hooks/use-monitors'
import { everyScheduleError, isCredentialFreeGitHubRepositoryURL, isCronSchedule } from '@/lib/repository-form-validation'
import { useNamespacedState } from '@/hooks/use-namespaced-state'
import { useUIStore } from '@/stores/ui'

const REVIEW_EVENTS = ['COMMENT', 'APPROVE', 'REQUEST_CHANGES'] as const

type ReviewEvent = (typeof REVIEW_EVENTS)[number]

const REVIEWER_RUNTIME_TYPES: ReadonlySet<string> = new Set(['claude', 'codex', 'opencode'])

function splitCommaList(value: string) {
  const seen = new Set<string>()
  const labels: string[] = []

  for (const raw of value.split(',')) {
    const label = raw.trim()
    if (label && !seen.has(label)) {
      seen.add(label)
      labels.push(label)
    }
  }

  return labels
}

function maybeObject<T extends Record<string, unknown>>(value: T) {
  const hasValue = Object.values(value).some((field) => {
    if (Array.isArray(field)) return field.length > 0
    return field !== undefined && field !== ''
  })

  return hasValue ? value : undefined
}

function FormGroup({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex flex-col gap-4">
      <p className="label-mono text-muted-foreground">{label}</p>
      {children}
    </div>
  )
}

export function RepositoryMonitorCreateForm() {
  const navigate = useAppNavigate()
  const namespace = useUIStore((s) => s.namespace)
  const createMonitor = useCreateRepositoryMonitor()
  const { data: agents, isLoading: agentsLoading } = useAgentList()

  const [name, setName] = useState('')
  const [repoURL, setRepoURL] = useState('')
  const [branch, setBranch] = useState('main')
  const [schedule, setSchedule] = useState('*/30 * * * *')
  const [reviewerAgentName, setReviewerAgentName] = useState('')
  const [gitSecretName, setGitSecretName] = useNamespacedState('')
  const [includeDrafts, setIncludeDrafts] = useState(false)
  const [maxPRsPerRun, setMaxPRsPerRun] = useState('20')
  const [reviewEvent, setReviewEvent] = useState<ReviewEvent>('COMMENT')
  const [staleReviewTTL, setStaleReviewTTL] = useState('')
  const [exactEventEnabled, setExactEventEnabled] = useState(false)
  const [protectedLabels, setProtectedLabels] = useState('')
  const [pauseLabels, setPauseLabels] = useState('')
  const [formError, setFormError] = useState('')

  const reviewerAgents = useMemo(
    () => (agents?.items ?? []).filter((agent) =>
      agent.spec.runtime && 'type' in agent.spec.runtime && REVIEWER_RUNTIME_TYPES.has(agent.spec.runtime.type) && !agent.spec.secretRef),
    [agents?.items],
  )

  const validate = () => {
    const trimmedName = name.trim()
    const trimmedRepoURL = repoURL.trim()
    const trimmedReviewerAgentName = reviewerAgentName.trim()
    const trimmedSchedule = schedule.trim()

    if (!trimmedName) {
      return 'Monitor name is required.'
    }
    if (!/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(trimmedName)) {
      return 'Monitor name must be a Kubernetes DNS label using lowercase letters, numbers, and hyphens.'
    }
    if (!trimmedRepoURL) {
      return 'GitHub repository URL is required.'
    }
    if (!isCredentialFreeGitHubRepositoryURL(trimmedRepoURL)) {
      return 'Repository URL must be a credential-free GitHub repository root, such as https://github.com/org/repo.'
    }
    if (!trimmedReviewerAgentName) {
      return 'Reviewer Agent name is required.'
    }
    if (trimmedSchedule && !isCronSchedule(trimmedSchedule)) {
      return everyScheduleError(trimmedSchedule) ?? 'Schedule must be a five-field cron expression with in-range values, such as */30 * * * *.'
    }
    if (!/^\d+$/.test(maxPRsPerRun)) {
      return 'Max PRs per run must be a whole number from 1 to 100.'
    }

    const maxPerRun = Number(maxPRsPerRun)
    if (maxPerRun < 1 || maxPerRun > 100) {
      return 'Max PRs per run must be between 1 and 100.'
    }

    return ''
  }

  const handleSubmit = async (event: React.SubmitEvent) => {
    event.preventDefault()

    const validationError = validate()
    if (validationError) {
      setFormError(validationError)
      toast.error(validationError)
      return
    }

    const policy = maybeObject({
      protectedLabels: splitCommaList(protectedLabels),
      pauseLabels: splitCommaList(pauseLabels),
    })

    const body = {
      name: name.trim(),
      namespace,
      spec: {
        provider: 'github',
        repoURL: repoURL.trim(),
        branch: branch.trim() || 'main',
        schedule: schedule.trim() || undefined,
        gitSecretRef: gitSecretName.trim() ? { name: gitSecretName.trim() } : undefined,
        targets: {
          pullRequests: {
            enabled: true,
            includeDrafts,
            maxPerRun: Number(maxPRsPerRun),
          },
        },
        agents: {
          reviewer: { name: reviewerAgentName.trim() },
        },
        review: {
          event: reviewEvent,
          staleReviewTTL: staleReviewTTL.trim() || undefined,
          exactEventEnabled,
        },
        policy,
      },
    }

    try {
      const monitor = await createMonitor.mutateAsync(body)
      const monitorName = monitor.metadata.name || body.name
      setFormError('')
      toast.success('Repository monitor created')
      void navigate({ to: '/monitors/$monitorId', params: { monitorId: monitorName } })
    } catch (error) {
      const message = error instanceof Error ? error.message : 'Unknown error'
      setFormError(message)
      toast.error(`Failed to create repository monitor: ${message}`)
    }
  }

  return (
    <Page>
      <div className="mx-auto flex w-full max-w-[720px] min-w-0 flex-col gap-8">
      <PageHeader
        breadcrumb={
          <>
            <Link to="/monitors" className="font-medium hover:text-foreground">Monitors</Link>
            <span aria-hidden="true">/</span>
            <span>New</span>
          </>
        }
        title="New repository monitor"
        description={`Create GitHub pull request review automation in the ${namespace} namespace.`}
      />

      <Card className="gap-0 p-5 min-[700px]:p-7">
          <form className="flex flex-col gap-7" onSubmit={handleSubmit} noValidate>
            <p className="rounded-md bg-well p-3 text-[13px] text-muted-foreground">
              Orka stores Secret names only. Add any GitHub token as a Kubernetes Secret before creating the monitor.
            </p>

            {formError ? (
              <div className="rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-[13px] text-destructive" role="alert">
                {formError}
              </div>
            ) : null}

            <FormGroup label="Repository">
            <div className="grid gap-4 md:grid-cols-2">
              <div className="space-y-2">
                <label htmlFor="monitor-name" className="text-[13px] font-semibold">Monitor name</label>
                <Input
                  id="monitor-name"
                  value={name}
                  onChange={(event) => setName(event.target.value)}
                  placeholder="e.g. checkout-service"
                  aria-invalid={formError.includes('Monitor name')}
                />
                <p className="text-[13px] text-muted-foreground">Lowercase Kubernetes resource name.</p>
              </div>
              <div className="space-y-2">
                <label htmlFor="monitor-branch" className="text-[13px] font-semibold">Branch</label>
                <Input id="monitor-branch" value={branch} onChange={(event) => setBranch(event.target.value)} placeholder="main" />
              </div>
            </div>

            <div className="space-y-2">
              <label htmlFor="monitor-repo-url" className="text-[13px] font-semibold">GitHub repository URL</label>
              <Input
                id="monitor-repo-url"
                value={repoURL}
                onChange={(event) => setRepoURL(event.target.value)}
                placeholder="https://github.com/owner/repo"
                aria-invalid={formError.includes('Repository URL') || formError.includes('GitHub repository URL')}
              />
              <p className="text-[13px] text-muted-foreground">
                Use a repository root URL only. Pull request, issue, branch, file, query, fragment, HTTP, and token-bearing URLs are rejected.
              </p>
            </div>

            <div className="space-y-2">
                <label htmlFor="monitor-git-secret" className="text-[13px] font-semibold">Git Secret name</label>
                <SecretNameField
                  id="monitor-git-secret"
                  value={gitSecretName}
                  onChange={setGitSecretName}
                  placeholder="Optional, for private repos or rate limits"
                />
                <p className="text-[13px] text-muted-foreground">Secret must contain token, password, or GITHUB_TOKEN.</p>
            </div>
            </FormGroup>

            <FormGroup label="Review">
              <div className="space-y-2">
                <label htmlFor="monitor-reviewer-agent" className="text-[13px] font-semibold">Reviewer agent name</label>
                <Input
                  id="monitor-reviewer-agent"
                  list="monitor-reviewer-agent-options"
                  value={reviewerAgentName}
                  onChange={(event) => setReviewerAgentName(event.target.value)}
                  placeholder={agentsLoading ? 'Loading agents...' : 'e.g. code-reviewer'}
                  aria-invalid={formError.includes('Reviewer Agent')}
                />
                <datalist id="monitor-reviewer-agent-options">
                  {reviewerAgents.map((agent) => (
                    <option key={agent.metadata.name} value={agent.metadata.name} />
                  ))}
                </datalist>
                <p className="text-[13px] text-muted-foreground">
                  Must be a claude, codex, or opencode runtime Agent in this namespace, without a secretRef: the controller's runtime proxy supplies provider credentials.
                </p>
              </div>
            <div className="grid gap-4 md:grid-cols-2">
              <div className="space-y-2">
                <label id="monitor-review-event-label" className="text-[13px] font-semibold">Review event</label>
                <Select value={reviewEvent} onValueChange={(value) => setReviewEvent(value as ReviewEvent)}>
                  <SelectTrigger aria-labelledby="monitor-review-event-label">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {REVIEW_EVENTS.map((event) => (
                      <SelectItem key={event} value={event}>{event}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              <div className="space-y-2">
                <label htmlFor="monitor-stale-ttl" className="text-[13px] font-semibold">Stale review TTL</label>
                <Input id="monitor-stale-ttl" value={staleReviewTTL} onChange={(event) => setStaleReviewTTL(event.target.value)} placeholder="Optional, e.g. 24h" />
              </div>
            </div>
            </FormGroup>

            <FormGroup label="Schedule">
            <div className="grid gap-4 md:grid-cols-2">
              <div className="space-y-2">
                <label htmlFor="monitor-schedule" className="text-[13px] font-semibold">Schedule</label>
                <Input
                  id="monitor-schedule"
                  value={schedule}
                  onChange={(event) => setSchedule(event.target.value)}
                  placeholder="*/15 * * * *"
                  aria-invalid={formError.startsWith('Schedule')}
                />
                <p className="text-[13px] text-muted-foreground">Leave empty for manual runs only.</p>
              </div>
              <div className="space-y-2">
                <label htmlFor="monitor-max-prs" className="text-[13px] font-semibold">Max PRs per run</label>
                <Input id="monitor-max-prs" type="number" min="1" max="100" value={maxPRsPerRun} onChange={(event) => setMaxPRsPerRun(event.target.value)} />
              </div>
            </div>

            <div className="grid gap-4 md:grid-cols-2">
              <label className="flex items-center gap-3 rounded-md border border-border p-3 text-sm">
                <input type="checkbox" checked={includeDrafts} onChange={(event) => setIncludeDrafts(event.target.checked)} />
                <span>
                  <span className="font-medium">Include draft pull requests</span>
                  <span className="block text-[13px] text-muted-foreground">Allow draft PRs to be selected for review.</span>
                </span>
              </label>
              <label className="flex items-center gap-3 rounded-md border border-border p-3 text-sm">
                <input type="checkbox" checked={exactEventEnabled} onChange={(event) => setExactEventEnabled(event.target.checked)} />
                <span>
                  <span className="font-medium">Enable exact event runs</span>
                  <span className="block text-[13px] text-muted-foreground">Queue exact-head reviews from GitHub pull request webhook events.</span>
                </span>
              </label>
            </div>

            </FormGroup>

            <FormGroup label="Labels">
            <div className="grid gap-4 md:grid-cols-2">
              <div className="space-y-2">
                <label htmlFor="monitor-protected-labels" className="text-[13px] font-semibold">Protected labels</label>
                <Input id="monitor-protected-labels" value={protectedLabels} onChange={(event) => setProtectedLabels(event.target.value)} placeholder="security-sensitive, customer-data" />
                <p className="text-[13px] text-muted-foreground">Comma-separated labels that block automation according to policy.</p>
              </div>
              <div className="space-y-2">
                <label htmlFor="monitor-pause-labels" className="text-[13px] font-semibold">Pause labels</label>
                <Input id="monitor-pause-labels" value={pauseLabels} onChange={(event) => setPauseLabels(event.target.value)} placeholder="orka:pause" />
                <p className="text-[13px] text-muted-foreground">Comma-separated labels that pause further automation while present.</p>
              </div>
            </div>

            </FormGroup>

            <div className="flex flex-wrap justify-end gap-2">
              <Button type="button" variant="outline" onClick={() => navigate({ to: '/monitors' })}>Cancel</Button>
              <Button type="submit" disabled={createMonitor.isPending}>
                {createMonitor.isPending ? 'Creating...' : 'Create monitor'}
              </Button>
            </div>
          </form>
      </Card>
      </div>
    </Page>
  )
}
