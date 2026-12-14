import { Activity, Boxes, ExternalLink, ShieldCheck } from 'lucide-react'
import { PageHeader } from '@/components/layout/page-header'
import { Badge } from '@/components/ui/badge'
import { Page } from '@/components/layout/page'
import { Stat, StatStrip } from '@/components/ui/stat-strip'
import { cn } from '@/lib/utils'
import type * as React from 'react'
import { EmptyState } from '@/components/ui/empty-state'
import { Skeleton } from '@/components/ui/skeleton'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { ApiError, isForbiddenError } from '@/lib/api-client'
import { useAgentRuntimes, useRuntimePools } from '@/hooks/use-runtimes'
import type { AgentRuntime, RuntimePool } from '@/schemas/runtime'

function stateClass(state?: string) {
  switch (state) {
    case 'Serving':
    case 'Accepting':
    case 'Ready':
      return 'bg-status-succeeded-bg text-status-succeeded'
    case 'Starting':
    case 'Draining':
    case 'Stopping':
    case 'Quiescent':
      return 'bg-status-running-bg text-status-running'
    case 'Degraded':
    case 'Ambiguous':
      return 'bg-status-failed-bg text-status-failed'
    default:
      return 'bg-muted text-muted-foreground'
  }
}

function compactDigest(value?: string) {
  if (!value) return '—'
  if (value.length <= 24) return value
  return `${value.slice(0, 15)}…${value.slice(-8)}`
}

function capacityText(current?: number, maximum?: number) {
  return `${current ?? 0} / ${maximum ?? 0}`
}

function CapacityMeter({ label, current = 0, maximum = 0 }: { label: string; current?: number; maximum?: number }) {
  const pct = maximum > 0 ? Math.min(100, Math.round((current / maximum) * 100)) : 0
  return (
    <div className="min-w-[min(100%,200px)] flex-1 space-y-1.5">
      <div className="flex items-baseline justify-between gap-3">
        <span className="label-mono text-muted-foreground">{label}</span>
        <span className="font-mono text-[13px] font-medium whitespace-nowrap">{capacityText(current, maximum)}</span>
      </div>
      <div className="h-1.5 overflow-hidden rounded-full bg-well" role="img" aria-label={`${label} capacity: ${capacityText(current, maximum)}`}>
        <div className="h-full rounded-full bg-foreground transition-[width]" style={{ width: `${pct}%` }} />
      </div>
    </div>
  )
}

function Fact({ label, mono = true, title, children }: { label: string; mono?: boolean; title?: string; children: React.ReactNode }) {
  return (
    <div className="min-w-0">
      <span className="label-mono text-muted-foreground">{label}</span>
      <div className={cn('mt-0.5 text-[13px] font-medium [overflow-wrap:anywhere]', mono && 'font-mono')} title={title}>{children}</div>
    </div>
  )
}

function PoolPanel({ className, ...props }: React.ComponentProps<'div'>) {
  return <div className={cn('space-y-5 rounded-[10px] border border-border bg-background p-5', className)} {...props} />
}

function RuntimePoolCard({ pool }: { pool: RuntimePool }) {
  const status = pool.status
  const capacity = status?.capacity
  const profile = pool.spec.runtime.profile
  return (
    <PoolPanel>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h3 className="flex items-center gap-2 font-mono text-base font-bold [overflow-wrap:anywhere]">
            <Boxes className="size-4 shrink-0" aria-hidden="true" />
            {pool.metadata.name}
          </h3>
          <p className="mt-1 text-xs text-muted-foreground">
            {pool.spec.trustDomain.namespace} · {pool.spec.trustDomain.identity}
          </p>
        </div>
        <div className="flex flex-wrap gap-2">
          <Badge variant="secondary" className={stateClass(status?.lifecycle)}>{status?.lifecycle ?? 'Unknown'}</Badge>
          <Badge variant="secondary" className={stateClass(status?.admissionState)}>{status?.admissionState ?? 'Closed'}</Badge>
        </div>
      </div>
      {status?.message && (
        <p className="rounded-md bg-well px-3 py-2 text-sm text-muted-foreground">{status.message}</p>
      )}
      <div className="flex flex-wrap gap-x-8 gap-y-4">
        <CapacityMeter label="Resident sessions" current={capacity?.residentSessions} maximum={capacity?.maxResidentSessions} />
        <CapacityMeter label="Running prompts" current={capacity?.runningPrompts} maximum={capacity?.maxRunningPrompts} />
      </div>
      <div className="grid grid-cols-[repeat(auto-fit,minmax(110px,1fr))] gap-4">
        <Fact label="Pods">{status?.currentReplicas ?? 0} / {status?.desiredReplicas ?? pool.spec.desiredReplicas ?? 0}</Fact>
        <Fact label="Queued">{capacity?.queuedTasks ?? 0}</Fact>
        <Fact label="Reserved">{capacity?.reservedSessions ?? 0}</Fact>
        <Fact label="Finalizing">{capacity?.finalizingSessions ?? 0}</Fact>
      </div>
      <div className="grid gap-4 rounded-md bg-well p-3.5 sm:grid-cols-2">
        <Fact label="ACP profile">{profile.acpProfile}</Fact>
        <Fact label="Workspace intent" mono={false}><span className="capitalize">{profile.workspaceIntent}</span></Fact>
        <Fact label="Provider / model" mono={false}>{profile.providerKind} · {profile.model}</Fact>
        <Fact label="Profile digest" title={profile.digest}>{compactDigest(profile.digest)}</Fact>
      </div>
      {status?.activeInstance && (
        <div className="space-y-1 border-t border-border pt-3">
          <div className="flex items-center gap-2 text-[13px] font-medium"><Activity className="size-3.5" aria-hidden="true" /> Active runtime instance</div>
          <div className="grid gap-1 font-mono text-[11px] text-muted-foreground md:grid-cols-2 [overflow-wrap:anywhere]">
            <span>{status.activeInstance.podNamespace}/{status.activeInstance.podName}</span>
            <span title={status.activeInstance.runtimeInstanceID}>{compactDigest(status.activeInstance.runtimeInstanceID)}</span>
          </div>
        </div>
      )}
    </PoolPanel>
  )
}

function AgentRuntimeCard({ runtime }: { runtime: AgentRuntime }) {
  const observed = runtime.status?.observedCapabilities

  const configured = runtime.spec.capabilities
  const profile = observed?.runtimeProfileDigest ? {
    digest: observed.runtimeProfileDigest,
    adapter: observed.adapterName,
    provider: observed.providerKind,
    model: observed.model,
  } : {
    digest: configured.profile.digest,
    adapter: configured.profile.adapterName,
    provider: configured.profile.providerKind,
    model: configured.profile.model,
  }
  const governance = observed?.workspaceGovernance ?? configured.workspaceGovernance
  return (
    <PoolPanel className="space-y-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h3 className="flex items-center gap-2 font-mono text-base font-bold [overflow-wrap:anywhere]">
            <ExternalLink className="size-4 shrink-0" aria-hidden="true" />
            {runtime.metadata.name}
          </h3>
          <p className="mt-1 font-mono text-[11px] text-muted-foreground [overflow-wrap:anywhere]">{runtime.spec.deployment.endpoint}</p>
        </div>
        <Badge
          variant="secondary"
          className={runtime.status?.ready ? stateClass('Ready') : stateClass('Degraded')}
        >
          {runtime.status?.ready ? 'Ready' : 'Not ready'}
        </Badge>
      </div>
      {runtime.status?.message && (
        <p className="rounded-md bg-well px-3 py-2 text-sm text-muted-foreground">{runtime.status.message}</p>
      )}
      <div className="grid grid-cols-[repeat(auto-fit,minmax(150px,1fr))] gap-4">
        <Fact label="Contract">{runtime.spec.contractVersion}</Fact>
        <Fact label="ACP profile">{configured.profile.acpProfile}</Fact>
        <Fact label="Adapter" mono={false}>{profile.adapter ?? '—'}</Fact>
        <Fact label="Provider / model" mono={false}>{profile.provider ?? '—'} · {profile.model ?? '—'}</Fact>
      </div>
      <div className="grid gap-4 rounded-md bg-well p-3.5 sm:grid-cols-2">
        <Fact label="Runtime instance" title={observed?.runtimeInstanceID ?? configured.runtimeInstanceID}>{compactDigest(observed?.runtimeInstanceID ?? configured.runtimeInstanceID)}</Fact>
        <Fact label="Profile digest" title={profile.digest}>{compactDigest(profile.digest)}</Fact>
        <Fact label="Capacity" mono={false}>{configured.limits.maxResidentSessions} sessions · {configured.limits.maxConcurrentPrompts} prompts</Fact>
        <Fact label="Workspace intent" mono={false}><span className="capitalize">{configured.profile.workspaceIntent}</span></Fact>
      </div>
      <div className="flex flex-wrap items-center gap-2 text-xs">
        <ShieldCheck className="size-4" aria-hidden="true" />
        <Badge variant="outline">{governance.mode ?? configured.workspaceGovernance.mode}</Badge>
        {configured.supportsDrain && <Badge variant="outline">Drain</Badge>}
        {configured.supportsPublicationFinalization && <Badge variant="outline">Publication finalization</Badge>}
        {governance.exactInstanceFencing && <Badge variant="outline">Exact-instance fencing</Badge>}
        {governance.cancellationSettlement && <Badge variant="outline">Cancellation settlement</Badge>}
        {governance.noDirectSCMPublication && <Badge variant="outline">No direct SCM publication</Badge>}
      </div>
      {runtime.status?.lastValidated && (
        <p className="text-xs text-muted-foreground">Validated {new Date(runtime.status.lastValidated).toLocaleString()}</p>
      )}
    </PoolPanel>
  )
}

function RuntimeAPIError({ error, resource }: { error: unknown; resource: string }) {
  const unavailable = error instanceof ApiError && (error.status === 404 || error.status === 501)
  const forbidden = isForbiddenError(error)
  return (
    <div className="rounded-[10px] border border-border bg-background">
      <EmptyState
          icon={forbidden ? ShieldCheck : Activity}
          headline={forbidden
            ? `Not authorized to view ${resource} resources`
            : unavailable ? `${resource} API unavailable` : `Could not load ${resource.toLowerCase()}`}
          hint={forbidden
            ? `Your token lacks read permission for ${resource} resources (${error.message}).`
            : unavailable
              ? 'This controller build does not expose the ACP runtime registry REST endpoints yet.'
              : error instanceof Error ? error.message : 'The runtime registry request failed.'}
      />
    </div>
  )
}

export function RuntimeRegistry() {
  const pools = useRuntimePools()
  const runtimes = useAgentRuntimes()
  const poolItems = pools.data?.items ?? []
  const runtimeItems = runtimes.data?.items ?? []
  const sum = (pick: (pool: RuntimePool) => number | undefined) => poolItems.reduce((total, pool) => total + (pick(pool) ?? 0), 0)

  return (
    <Page>
      <PageHeader
        title="Runtimes"
        description="The pools that host agent sessions: how full each one is, whether it is taking new work, and which exact instance is serving."
      />
      <Tabs defaultValue="pools" className="gap-6">
        <TabsList>
          <TabsTrigger value="pools">Runtime pools</TabsTrigger>
          <TabsTrigger value="external">External runtimes</TabsTrigger>
        </TabsList>
        <TabsContent value="pools" className="space-y-4">
          {!pools.isLoading && !pools.error && poolItems.length > 0 && (
            <StatStrip>
              <Stat value={poolItems.length} label="Runtime pools" />
              <Stat value={sum((pool) => pool.status?.capacity?.residentSessions)} label="Resident sessions" />
              <Stat value={sum((pool) => pool.status?.capacity?.runningPrompts)} label="Running prompts" />
              <Stat value={sum((pool) => pool.status?.capacity?.queuedTasks)} label="Queued" />
            </StatStrip>
          )}
          {pools.isLoading && <><Skeleton className="h-56 w-full" /><Skeleton className="h-56 w-full" /></>}
          {pools.error && <RuntimeAPIError error={pools.error} resource="RuntimePool" />}
          {!pools.isLoading && !pools.error && poolItems.length === 0 && (
            <EmptyState icon={Boxes} headline="No runtime pools" hint="No ACP RuntimePool is registered in this namespace." />
          )}
          {poolItems.map((pool) => <RuntimePoolCard key={pool.metadata.uid ?? pool.metadata.name} pool={pool} />)}
        </TabsContent>
        <TabsContent value="external" className="space-y-4">
          {!runtimes.isLoading && !runtimes.error && runtimeItems.length > 0 && (
            <StatStrip>
              <Stat value={runtimeItems.length} label="External runtimes" />
              <Stat value={runtimeItems.filter((runtime) => runtime.status?.ready).length} label="Ready" tone="succeeded" />
            </StatStrip>
          )}
          {runtimes.isLoading && <><Skeleton className="h-56 w-full" /><Skeleton className="h-56 w-full" /></>}
          {runtimes.error && <RuntimeAPIError error={runtimes.error} resource="AgentRuntime" />}
          {!runtimes.isLoading && !runtimes.error && runtimeItems.length === 0 && (
            <EmptyState icon={ExternalLink} headline="No external runtimes" hint="No AgentRuntime is registered in this namespace." />
          )}
          {runtimeItems.map((runtime) => <AgentRuntimeCard key={runtime.metadata.uid ?? runtime.metadata.name} runtime={runtime} />)}
        </TabsContent>
      </Tabs>
    </Page>
  )
}
