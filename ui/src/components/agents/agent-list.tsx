import { Link } from '@tanstack/react-router'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { SectionHeader } from '@/components/ui/section-header'
import { Stat, StatStrip } from '@/components/ui/stat-strip'
import { ListAccessError } from '@/components/ui/list-access-error'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { Plus } from 'lucide-react'
import { useAgentList } from '@/hooks/use-agents'
import type { Agent } from '@/schemas/agent'
import { agentProviderName, agentReadiness, builtInAgentRuntimeLabel } from '@/lib/agent-runtime'

const gridClass = 'grid grid-cols-[repeat(auto-fill,minmax(min(100%,280px),1fr))] gap-4 pt-4'

function initials(name: string) {
  const parts = name.split(/[^a-zA-Z0-9]+/).filter(Boolean)
  const letters = parts.length > 1 ? parts[0][0] + parts[1][0] : name.slice(0, 2)
  return letters.toUpperCase()
}

function AgentCard({ agent }: { agent: Agent }) {
  const providerName = agentProviderName(agent)
  const readiness = agentReadiness(agent)
  const toolCount = agent.spec.tools?.length ?? 0
  return (
    <Link
      to="/agents/$agentId"
      params={{ agentId: agent.metadata.name }}
      className="flex min-w-0 flex-col gap-4 rounded-[10px] border border-border bg-background p-5 transition-colors hover:border-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
    >
      <div className="flex items-center gap-3">
        <span
          aria-hidden="true"
          className="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg bg-foreground font-mono text-sm font-bold text-background"
        >
          {initials(agent.metadata.name)}
        </span>
        <div className="min-w-0 flex-1 space-y-1">
          <span className="block truncate font-mono text-[15px] font-semibold" title={agent.metadata.name}>{agent.metadata.name}</span>
          <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
            <p className="min-w-0 truncate text-[13px] text-muted-foreground" title={agent.metadata.namespace}>{agent.metadata.namespace}</p>
            {readiness && (
              <Badge
                variant="secondary"
                className={readiness.ready ? 'text-status-succeeded' : 'text-status-failed'}
                title={readiness.message}
              >
                {readiness.ready ? 'Ready' : 'Not ready'}
              </Badge>
            )}
          </div>
        </div>
      </div>
      <div className="flex flex-wrap gap-2">
        {providerName && <Badge variant="secondary" className="font-mono normal-case! tracking-normal!">{providerName}</Badge>}
        {agent.spec.model?.name && <Badge variant="outline" className="font-mono normal-case! tracking-normal!">{agent.spec.model.name}</Badge>}
        {agent.spec.runtime && (
          <Badge variant="secondary">
            {'type' in agent.spec.runtime ? builtInAgentRuntimeLabel(agent.spec.runtime.type) : `AgentRuntime ${agent.spec.runtime.runtimeRef.name}`}
          </Badge>
        )}
      </div>
      <div className="flex items-center justify-between text-[13px] text-muted-foreground">
        <span>Active: {agent.status?.activeTasks ?? 0}</span>
        {toolCount > 0 && <span>{toolCount} {toolCount === 1 ? 'tool' : 'tools'}</span>}
      </div>
    </Link>
  )
}

function AgentSection({ title, agents }: { title: string; agents: Agent[] }) {
  if (agents.length === 0) return null
  return (
    <section className="flex flex-col">
      <SectionHeader title={title} count={agents.length} />
      <div className={gridClass}>
        {agents.map((agent) => (
          <AgentCard key={agent.metadata.uid || agent.metadata.name} agent={agent} />
        ))}
      </div>
    </section>
  )
}

export function AgentList() {
  const { data, isLoading, error } = useAgentList()
  const agents = error ? [] : (data?.items ?? [])
  const working = agents.filter((agent) => (agent.status?.activeTasks ?? 0) > 0)
  const idle = agents.filter((agent) => (agent.status?.activeTasks ?? 0) === 0)

  return (
    <Page>
      <PageHeader
        title="Agents"
        description="Who can be handed work: the model each one uses, how it runs and what it may touch."
        action={
          <Button asChild>
            <Link to="/agents/new"><Plus className="mr-2 h-4 w-4" />New agent</Link>
          </Button>
        }
      />

      {isLoading ? (
        <div className="flex flex-col">
          <div className="border-b-2 border-foreground pb-2.5"><Skeleton className="h-[22px] w-40" /></div>
          <div className={gridClass}>
            {Array.from({ length: 6 }).map((_, i) => (
              <div key={i} className="flex flex-col gap-3 rounded-[10px] border border-border p-5">
                <Skeleton className="h-5 w-32" />
                <Skeleton className="h-4 w-48" />
              </div>
            ))}
          </div>
        </div>
      ) : error ? (
        <ListAccessError error={error} resource="agents" />
      ) : agents.length === 0 ? (
        <EmptyState headline="No agents registered." />
      ) : (
        <>
          <StatStrip>
            <Stat value={agents.length} label="Agents" />
            <Stat value={working.length} label="Working now" tone={working.length > 0 ? 'running' : 'default'} />
            <Stat value={idle.length} label="Idle" />
          </StatStrip>
          <AgentSection title="Working now" agents={working} />
          <AgentSection title="Idle" agents={idle} />
        </>
      )}
    </Page>
  )
}
