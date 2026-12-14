import { useAppNavigate } from '@/hooks/use-app-navigate'
import { Link } from '@tanstack/react-router'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { SectionHeader } from '@/components/ui/section-header'
import { DefinitionList } from '@/components/ui/definition-list'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { Activity, ArrowLeft, SearchX, ShieldCheck, Trash2, type LucideIcon } from 'lucide-react'
import { useAgent, useAgentSystemPrompt, useDeleteAgent } from '@/hooks/use-agents'
import { isForbiddenError, isNotFoundError } from '@/lib/api-client'
import { toast } from 'sonner'
import { cn } from '@/lib/utils'
import { agentProviderName, agentReadiness, builtInAgentRuntimeLabel } from '@/lib/agent-runtime'
import type { AgentSpec } from '@/schemas/agent'

const codeClassName = 'max-h-96 overflow-auto rounded-lg bg-code p-5 font-mono text-[13px] leading-[1.65] text-code-foreground whitespace-pre-wrap [overflow-wrap:anywhere]'

function Panel({ title, caption, wide = false, children }: {
  title: string
  caption?: React.ReactNode
  wide?: boolean
  children: React.ReactNode
}) {
  return (
    <section className={cn('flex flex-col gap-3.5', wide ? 'min-w-0 basis-full' : 'min-w-[min(100%,260px)] flex-1')}>
      <SectionHeader title={title} caption={caption} />
      {children}
    </section>
  )
}

function Tag({ children }: { children: React.ReactNode }) {
  return (
    <span className="whitespace-nowrap rounded-sm border border-border px-2 py-0.5 font-mono text-xs font-medium">{children}</span>
  )
}

function TagList({ children }: { children: React.ReactNode }) {
  return <div className="flex flex-wrap gap-1.5">{children}</div>
}

function SystemPromptPanel({ agentName, prompt }: { agentName: string; prompt: NonNullable<AgentSpec['systemPrompt']> }) {
  const ref = prompt.inline ? null : prompt.configMapRef
  const resolved = useAgentSystemPrompt(agentName, ref)
  let body
  if (!ref) {
    body = <pre tabIndex={0} role="region" aria-label="System prompt" className={codeClassName}>{prompt.inline || '-'}</pre>
  } else if (resolved.isPending) {
    body = <Skeleton className="h-24 w-full" />
  } else if (resolved.isError) {
    body = (
      <p className="text-sm text-muted-foreground">
        {isForbiddenError(resolved.error) ? 'You are not allowed to read this ConfigMap.' : `Could not load the prompt: ${resolved.error instanceof Error ? resolved.error.message : String(resolved.error)}`}
      </p>
    )
  } else {
    body = <pre tabIndex={0} role="region" aria-label="System prompt" className={codeClassName}>{resolved.data.content}</pre>
  }
  return (
    <Panel
      title="System prompt"
      wide
      caption={ref && (
        <>From ConfigMap <code className="font-mono">{ref.name}</code>, key <code className="font-mono">{ref.key}</code></>
      )}
    >
      {body}
    </Panel>
  )
}

function AgentUnavailable({ title, icon, headline, hint, alert = false }: {
  title: string
  icon: LucideIcon
  headline: string
  hint: string
  alert?: boolean
}) {
  return (
    <Page>
      <PageHeader title={title} />
      <div role={alert ? 'alert' : undefined}>
        <EmptyState
          icon={icon}
          tone={alert ? 'error' : 'default'}
          headline={headline}
          hint={hint}
          action={
            <Button asChild variant="outline" size="sm">
              <Link to="/agents"><ArrowLeft className="h-4 w-4" /> Back to agents</Link>
            </Button>
          }
        />
      </div>
    </Page>
  )
}

export function AgentDetail({ agentId }: { agentId: string }) {
  const { data: agent, isLoading, error } = useAgent(agentId)
  const deleteAgent = useDeleteAgent()
  const navigate = useAppNavigate()

  const handleDelete = async () => {
    if (deleteAgent.isPending || !confirm(`Delete agent "${agentId}"?`)) return
    try {
      await deleteAgent.mutateAsync(agentId)
      toast.success('Agent deleted')
      void navigate({ to: '/agents' })
    } catch (err) {
      toast.error(`Failed to delete agent: ${err instanceof Error ? err.message : 'Unknown error'}`)
    }
  }

  if (isLoading) {
    return <Page><Skeleton className="h-8 w-64" /><Skeleton className="h-64 w-full" /></Page>
  }

  const missing = isNotFoundError(error)
  const forbidden = isForbiddenError(error)
  if (forbidden || (error && !missing && !agent)) {
    const message = error instanceof Error ? error.message : ''
    return (
      <AgentUnavailable
        alert
        title="Could not load agent"
        icon={forbidden ? ShieldCheck : Activity}
        headline={forbidden ? 'Not authorized to view agents' : `Agent "${agentId}" failed to load`}
        hint={forbidden
          ? `Your token lacks agents read permission${message ? ` (${message})` : ''}.`
          : message || 'The agent request failed.'}
      />
    )
  }

  if (missing || !agent) {
    return (
      <AgentUnavailable
        title="Agent not found"
        icon={SearchX}
        headline={`No agent named "${agentId}"`}
        hint="It may have been deleted, or it belongs to another namespace."
      />
    )
  }

  const providerName = agentProviderName(agent)
  const readiness = agentReadiness(agent)
  const runtime = agent.spec.runtime
  const coordination = agent.spec.coordination
  const model = agent.spec.model
  const conditions = agent.status?.conditions ?? []
  const tools = agent.spec.tools ?? []

  const modelItems = [
    ...(providerName ? [{
      term: 'Provider',
      mono: true,
      value: (
        <>
          {providerName}
          {agent.spec.providerRef && <span className="text-muted-foreground"> (Provider resource)</span>}
        </>
      ),
    }] : []),
    ...(model?.name ? [{ term: 'Model', value: model.name, mono: true }] : []),
    ...(model?.temperature !== undefined ? [{ term: 'Temperature', value: model.temperature, mono: true }] : []),
    ...(model?.contextWindow !== undefined ? [{ term: 'Context window', value: model.contextWindow, mono: true }] : []),
    ...(model?.maxTokens !== undefined ? [{ term: 'Max tokens', value: model.maxTokens, mono: true }] : []),
  ]

  const runtimeItems = runtime ? [
    ...('type' in runtime ? [
      { term: 'Source', value: 'Orka-managed RuntimePool' },
      { term: 'Profile', value: <Badge variant="secondary">{builtInAgentRuntimeLabel(runtime.type)}</Badge> },
      ...(runtime.contractVersion ? [{ term: 'Contract Version', value: runtime.contractVersion, mono: true }] : []),
    ] : [
      { term: 'Source', value: 'External v2 AgentRuntime' },
      { term: 'Registration', value: <Badge variant="secondary">{runtime.runtimeRef.name}</Badge> },
    ]),
    ...(runtime.defaultMaxTurns !== undefined ? [{ term: 'Default Max Turns', value: runtime.defaultMaxTurns, mono: true }] : []),
    ...(runtime.defaultAllowedTools ? [{
      term: 'Default Allowed Tools',
      value: runtime.defaultAllowedTools.length === 0
        ? 'None'
        : <TagList>{runtime.defaultAllowedTools.map((tool) => <Tag key={tool}>{tool}</Tag>)}</TagList>,
    }] : []),
  ] : []

  const coordinationItems = coordination ? [
    { term: 'Enabled', value: coordination.enabled ? 'Yes' : 'No' },
    ...(coordination.maxConcurrentChildren ? [{ term: 'Max concurrent', value: coordination.maxConcurrentChildren, mono: true }] : []),
    ...(coordination.maxDepth ? [{ term: 'Max depth', value: coordination.maxDepth, mono: true }] : []),
    { term: 'Autonomous', value: coordination.autonomous ? 'Yes' : 'No' },
    ...(coordination.autonomous ? [{
      term: 'Max iterations',
      value: coordination.maxIterations ? coordination.maxIterations : 'Unlimited',
      mono: !!coordination.maxIterations,
    }] : []),
    ...(coordination.allowedAgents?.length ? [{
      term: 'Allowed agents',
      value: <TagList>{coordination.allowedAgents.map((a) => <Tag key={a.name}>{a.name}</Tag>)}</TagList>,
    }] : []),
    ...(coordination.approvalRequiredTools?.length ? [{
      term: 'Approval Required Tools',
      value: <TagList>{coordination.approvalRequiredTools.map((tool) => <Tag key={tool}>{tool}</Tag>)}</TagList>,
    }] : []),
  ] : []

  const statusItems = [
    { term: 'Active tasks', value: agent.status?.activeTasks ?? 0, mono: true },
    ...(agent.status?.lastUsed ? [{ term: 'Last used', value: new Date(agent.status.lastUsed).toLocaleString(), mono: true }] : []),
  ]

  return (
    <Page>
      <PageHeader
        mono
        title={agent.metadata.name}
        breadcrumb={
          <>
            <Link to="/agents" className="font-medium hover:text-foreground">Agents</Link>
            <span aria-hidden="true">/</span>
            <span>Detail</span>
          </>
        }
        meta={
          <>
            {readiness && (
              <Badge variant="secondary" className={readiness.ready ? 'text-status-succeeded' : 'text-status-failed'}>
                {readiness.ready ? 'Ready' : 'Not ready'}
              </Badge>
            )}
            <span>{agent.metadata.namespace}</span>
            <span>Active Tasks: {agent.status?.activeTasks ?? 0}</span>
            {agent.status?.lastUsed && <span>Last Used: {new Date(agent.status.lastUsed).toLocaleString()}</span>}
            {readiness?.message && <span>{readiness.message}</span>}
          </>
        }
        action={
          <Button
            variant="destructive"
            size="sm"
            onClick={handleDelete}
            aria-disabled={deleteAgent.isPending || undefined}
            className="aria-disabled:opacity-50"
          >
            <Trash2 className="mr-2 h-4 w-4" />{deleteAgent.isPending ? 'Deleting...' : 'Delete'}
          </Button>
        }
      />

      <div className="flex flex-wrap items-start gap-x-12 gap-y-9">
        {(model || providerName) && (
          <Panel title="Model configuration"><DefinitionList items={modelItems} /></Panel>
        )}
        {runtime && (
          <Panel title="Agent Runtime"><DefinitionList items={runtimeItems} /></Panel>
        )}
        {coordination && (
          <Panel title="Coordination"><DefinitionList items={coordinationItems} /></Panel>
        )}
        {tools.length > 0 && (
          <Panel title="Tools" caption={tools.length}>
            <TagList>
              {tools.map((t) => (
                <Tag key={t.name}>
                  {t.name} {t.enabled === false && '(disabled)'}
                </Tag>
              ))}
            </TagList>
          </Panel>
        )}
        <Panel title="Status">
          <DefinitionList items={statusItems} />
          {conditions.length > 0 && (
            <div className="flex flex-col gap-2.5">
              <p className="label-mono text-muted-foreground">Conditions</p>
              <DefinitionList
                items={conditions.map((c) => ({
                  term: <Badge variant={c.status === 'True' ? 'default' : 'secondary'}>{c.type}</Badge>,
                  value: (
                    <>
                      <span>{c.status}</span>
                      {c.message && <span className="text-muted-foreground"> — {c.message}</span>}
                    </>
                  ),
                }))}
              />
            </div>
          )}
        </Panel>
        {agent.spec.systemPrompt && <SystemPromptPanel agentName={agent.metadata.name} prompt={agent.spec.systemPrompt} />}
        {agent.spec.soul && (
          <Panel title="Soul" wide>
            <pre tabIndex={0} role="region" aria-label="Soul" className={codeClassName}>
              {agent.spec.soul.inline || `ConfigMap: ${agent.spec.soul.configMapRef?.name}/${agent.spec.soul.configMapRef?.key}`}
            </pre>
            {agent.spec.soul.digest && <p className="break-all text-xs text-muted-foreground">Expected digest: {agent.spec.soul.digest}</p>}
          </Panel>
        )}
      </div>
    </Page>
  )
}
